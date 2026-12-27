package alac

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"testing"
)

func TestEncodeVerbatimHeaderAndSamples(t *testing.T) {
	pcm := make([]byte, PCMPacketBytes)
	for i := 0; i < FramesPerPacket; i++ {
		binary.LittleEndian.PutUint16(pcm[i*4:], 0x1234)
		binary.LittleEndian.PutUint16(pcm[i*4+2:], 0xFEFE)
	}

	frame, err := EncodeVerbatim(pcm, FramesPerPacket)
	if err != nil {
		t.Fatalf("EncodeVerbatim failed: %v", err)
	}
	if len(frame) != ALACPacketBytes {
		t.Fatalf("expected %d bytes, got %d", ALACPacketBytes, len(frame))
	}
	// First 3 bytes should contain 001_0000_000000000000_0_00_1 followed by MSB of 0x12
	if frame[0] != 0x20 || frame[1] != 0x00 || frame[2] != 0x02 {
		t.Fatalf("unexpected header bytes: %02X %02X %02X", frame[0], frame[1], frame[2])
	}
	// Trailing byte should end with ID_END (111) + 6 zero pad bits across last 2 bytes.
	lastTwo := (uint16(frame[len(frame)-2]) << 8) | uint16(frame[len(frame)-1])
	if (lastTwo>>6)&0x7 != 0x7 || (lastTwo&0x3F) != 0 {
		t.Fatalf("unexpected trailing ID_END/pad: %016b", lastTwo)
	}
}

func TestEncryptRAOPRoundTrip(t *testing.T) {
	key := make([]byte, 16)
	iv := make([]byte, 16)
	plain := make([]byte, ALACPacketBytes)
	_, _ = rand.Read(key)
	_, _ = rand.Read(iv)
	_, _ = rand.Read(plain)

	enc, err := EncryptRAOP(plain, key, iv)
	if err != nil {
		t.Fatalf("EncryptRAOP failed: %v", err)
	}
	if !bytes.Equal(enc[len(enc)-4:], plain[len(plain)-4:]) {
		t.Fatal("trailing 4 bytes must remain unencrypted")
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	dec := make([]byte, len(enc))
	copy(dec, enc)
	fullLen := (len(enc) / aes.BlockSize) * aes.BlockSize
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(dec[:fullLen], enc[:fullLen])

	if !bytes.Equal(dec, plain) {
		t.Fatal("AES-128-CBC round-trip mismatch")
	}
}
