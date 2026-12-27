package raop

import (
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

// RFC 5054 3072-bit SRP-6a safe prime N and generator g = 5 (used by Apple HAP).
const srpNHex = "" +
	"FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E08" +
	"8A67CC74020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B" +
	"302B0A6DF25F14374FE1356D6D51C245E485B576625E7EC6F44C42E9" +
	"A637ED6B0BFF5CB6F406B7EDEE386BFB5A899FA5AE9F24117C4B1FE6" +
	"49286651ECE45B3DC2007CB8A163BF0598DA48361C55D39A69163FA8" +
	"FD24CF5F83655D23DCA3AD961C62F356208552BB9ED529077096966D" +
	"670C354E4ABC9804F1746C08CA18217C32905E462E36CE3BE39E772C" +
	"180E86039B2783A2EC07A28FB5C55DF06F4C52C9DE2BCBF695581718" +
	"3995497CEA956AE515D2261898FA051015728E5A8AAAC42DAD33170D" +
	"04507A33A85521ABDF1CBA64ECFB850458DBEF0A8AEA71575D060C7D" +
	"B3970F85A6E1E4C7ABF5AE8CDB0933D71E8C94E04A25619DCEE3D226" +
	"1AD2EE6BF12FFA06D98A0864D87602733EC86A64521F2B18177B200C" +
	"BBE117577A615D6C770988C0BAD946E208E24FA074E5AB3143DB5BFC" +
	"E0FD108E4B82D120A93AD2CAFFFFFFFFFFFFFFFF"

const srpNLen = 384

type tlvItem struct {
	Tag byte
	Val []byte
}

func tlvEncode(items []tlvItem) []byte {
	var out []byte
	for _, it := range items {
		if len(it.Val) == 0 {
			out = append(out, it.Tag, 0)
			continue
		}
		for pos := 0; pos < len(it.Val); pos += 255 {
			end := pos + 255
			if end > len(it.Val) {
				end = len(it.Val)
			}
			chunk := it.Val[pos:end]
			out = append(out, it.Tag, byte(len(chunk)))
			out = append(out, chunk...)
		}
	}
	return out
}

func tlvDecode(data []byte) map[byte][]byte {
	res := make(map[byte][]byte)
	for i := 0; i+2 <= len(data); {
		tag := data[i]
		ln := int(data[i+1])
		if i+2+ln > len(data) {
			break
		}
		res[tag] = append(res[tag], data[i+2:i+2+ln]...)
		i += 2 + ln
	}
	return res
}

func sha512Sum(parts ...[]byte) []byte {
	h := sha512.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func padBigInt(v *big.Int, size int) []byte {
	out := make([]byte, size)
	v.FillBytes(out)
	return out
}

// srpClientProof computes SRP-6a client public key A, proof M1, and 64-byte
// shared session key K for Apple HAP transient pair-setup (PIN "3939").
func srpClientProof(username, password string, salt, serverPubB []byte) (pubA, proofM1, sessionK []byte, err error) {
	N, ok := new(big.Int).SetString(srpNHex, 16)
	if !ok {
		return nil, nil, nil, errors.New("invalid SRP prime")
	}
	g := big.NewInt(5)
	B := new(big.Int).SetBytes(serverPubB)
	if new(big.Int).Mod(B, N).Sign() == 0 {
		return nil, nil, nil, errors.New("invalid server SRP public key B")
	}

	aBytes := make([]byte, 32)
	if _, err := rand.Read(aBytes); err != nil {
		return nil, nil, nil, err
	}
	a := new(big.Int).SetBytes(aBytes)
	A := new(big.Int).Exp(g, a, N)

	aPad := padBigInt(A, srpNLen)
	bPad := padBigInt(B, srpNLen)
	nPad := padBigInt(N, srpNLen)
	gPad := padBigInt(g, srpNLen)

	k := new(big.Int).SetBytes(sha512Sum(nPad, gPad))
	u := new(big.Int).SetBytes(sha512Sum(aPad, bPad))
	inner := sha512Sum([]byte(username + ":" + password))
	x := new(big.Int).SetBytes(sha512Sum(salt, inner))

	// S = (B - k * g^x mod N)^(a + u*x) mod N
	gx := new(big.Int).Exp(g, x, N)
	kgx := new(big.Int).Mul(k, gx)
	kgx.Mod(kgx, N)
	base := new(big.Int).Sub(B, kgx)
	base.Mod(base, N)
	if base.Sign() < 0 {
		base.Add(base, N)
	}
	exp := new(big.Int).Mul(u, x)
	exp.Add(exp, a)
	S := new(big.Int).Exp(base, exp, N)

	K := sha512Sum(padBigInt(S, srpNLen))

	hN := sha512Sum(nPad)
	hG := sha512Sum([]byte{5})
	hXor := make([]byte, len(hN))
	for i := range hN {
		hXor[i] = hN[i] ^ hG[i]
	}
	M1 := sha512Sum(hXor, sha512Sum([]byte(username)), salt, aPad, serverPubB, K)
	return aPad, M1, K, nil
}

func deriveHAPKey(sharedSecret []byte, salt, info string) ([]byte, error) {
	r := hkdf.New(sha512.New, sharedSecret, []byte(salt), []byte(info))
	key := make([]byte, 32)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, err
	}
	return key, nil
}

// hapConn wraps a TCP net.Conn with Apple HAP ChaCha20-Poly1305 framing
// (max 1024-byte blocks, 2-byte LE length AAD, 12-byte counter nonce).
type hapConn struct {
	net.Conn
	wAEAD   cipher.AEAD
	rAEAD   cipher.AEAD
	wCount  uint64
	rCount  uint64
	readBuf []byte
}

func newHAPConn(base net.Conn, sharedSecret []byte) (*hapConn, error) {
	wKey, err := deriveHAPKey(sharedSecret, "Control-Salt", "Control-Write-Encryption-Key")
	if err != nil {
		return nil, err
	}
	rKey, err := deriveHAPKey(sharedSecret, "Control-Salt", "Control-Read-Encryption-Key")
	if err != nil {
		return nil, err
	}
	wAEAD, err := chacha20poly1305.New(wKey)
	if err != nil {
		return nil, err
	}
	rAEAD, err := chacha20poly1305.New(rKey)
	if err != nil {
		return nil, err
	}
	return &hapConn{
		Conn:  base,
		wAEAD: wAEAD,
		rAEAD: rAEAD,
	}, nil
}

func (h *hapConn) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		chunkLen := len(p)
		if chunkLen > 1024 {
			chunkLen = 1024
		}
		chunk := p[:chunkLen]
		p = p[chunkLen:]

		var aad [2]byte
		binary.LittleEndian.PutUint16(aad[:], uint16(chunkLen))

		var nonce [12]byte
		binary.LittleEndian.PutUint64(nonce[4:], h.wCount)
		h.wCount++

		ct := h.wAEAD.Seal(nil, nonce[:], chunk, aad[:])
		frame := make([]byte, 2+len(ct))
		copy(frame[:2], aad[:])
		copy(frame[2:], ct)

		if _, err := h.Conn.Write(frame); err != nil {
			return total, err
		}
		total += chunkLen
	}
	return total, nil
}

func (h *hapConn) Read(p []byte) (int, error) {
	if len(h.readBuf) > 0 {
		n := copy(p, h.readBuf)
		h.readBuf = h.readBuf[n:]
		return n, nil
	}

	var aad [2]byte
	if _, err := io.ReadFull(h.Conn, aad[:]); err != nil {
		return 0, err
	}
	plainLen := int(binary.LittleEndian.Uint16(aad[:]))
	ct := make([]byte, plainLen+h.rAEAD.Overhead())
	if _, err := io.ReadFull(h.Conn, ct); err != nil {
		return 0, err
	}

	var nonce [12]byte
	binary.LittleEndian.PutUint64(nonce[4:], h.rCount)
	h.rCount++

	plain, err := h.rAEAD.Open(nil, nonce[:], ct, aad[:])
	if err != nil {
		return 0, fmt.Errorf("HAP-Entschlüsselung fehlgeschlagen: %w", err)
	}
	n := copy(p, plain)
	if n < len(plain) {
		h.readBuf = append(h.readBuf[:0], plain[n:]...)
	}
	return n, nil
}
