// Package alac implements minimal verbatim (uncompressed) ALAC packet framing
// and RAOP AES-128-CBC encryption for AirPort Express (AirPlay 1 / RAOP).
package alac

import (
	"crypto/aes"
	"crypto/cipher"
	"fmt"
)

const (
	SampleRate      = 44100
	Channels        = 2
	FramesPerPacket = 352
	BytesPerSample  = 2
	PCMPacketBytes  = FramesPerPacket * Channels * BytesPerSample // 1408 bytes
	ALACPacketBytes = 1412                                        // (23 + 352*2*16 + 3 + 6 pad) / 8
)

// 23-bit verbatim ALAC CPE header:
//
//	ID_CPE (3 bits)         = 001
//	element_instance (4 b)  = 0000
//	unused (12 bits)        = 000000000000
//	has_size (1 bit)        = 0
//	unused_bits (2 bits)    = 00
//	escape/uncompressed (1) = 1
const (
	headerBits   uint64 = 0b001_0000_000000000000_0_00_1
	headerBitLen        = 23
)

// EncodeVerbatim wraps little-endian 16-bit signed stereo PCM bytes into a
// verbatim ALAC frame (1412 bytes for 352 frames).
func EncodeVerbatim(pcmLE []byte, frames int) ([]byte, error) {
	expected := frames * Channels * BytesPerSample
	if len(pcmLE) != expected {
		return nil, fmt.Errorf("expected %d PCM bytes for %d frames, got %d", expected, frames, len(pcmLE))
	}

	out := make([]byte, 0, ((headerBitLen+frames*Channels*16+3)+7)/8)
	bitbuf := headerBits
	nbits := headerBitLen

	// Byte-swap each little-endian int16 sample into big-endian stream.
	for i := 0; i < len(pcmLE); i += 2 {
		hi := pcmLE[i+1]
		lo := pcmLE[i]

		bitbuf = (bitbuf << 8) | uint64(hi)
		nbits += 8
		out = append(out, byte(bitbuf>>(nbits-8)))
		nbits -= 8
		bitbuf &= (uint64(1) << nbits) - 1

		bitbuf = (bitbuf << 8) | uint64(lo)
		nbits += 8
		out = append(out, byte(bitbuf>>(nbits-8)))
		nbits -= 8
		bitbuf &= (uint64(1) << nbits) - 1
	}

	// Append ID_END (0b111) and zero-pad to full byte boundary.
	bitbuf = (bitbuf << 3) | 0b111
	nbits += 3
	for nbits >= 8 {
		out = append(out, byte(bitbuf>>(nbits-8)))
		nbits -= 8
		bitbuf &= (uint64(1) << nbits) - 1
	}
	if nbits > 0 {
		out = append(out, byte(bitbuf<<(8-nbits)))
	}

	return out, nil
}

// EncryptRAOP encrypts only complete 16-byte blocks with AES-128-CBC, leaving
// trailing remainder bytes (< 16) in plaintext per the RAOP specification.
func EncryptRAOP(payload, key, iv []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	fullLen := (len(payload) / aes.BlockSize) * aes.BlockSize
	out := make([]byte, len(payload))
	copy(out, payload)
	if fullLen > 0 {
		mode := cipher.NewCBCEncrypter(block, iv)
		mode.CryptBlocks(out[:fullLen], payload[:fullLen])
	}
	return out, nil
}
