package capture

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestResamplerExactRateAcrossUnevenChunks(t *testing.T) {
	// Feed 1 second of 48000 Hz stereo float32 audio in awkward 448-frame chunks.
	const srcRate = 48000
	const totalInFrames = srcRate
	const chunkFrames = 448

	rs := NewResampler(srcRate)
	totalOutBytes := 0

	for produced := 0; produced < totalInFrames; {
		n := chunkFrames
		if produced+n > totalInFrames {
			n = totalInFrames - produced
		}
		buf := make([]byte, n*2*4)
		for i := 0; i < n; i++ {
			v := float32(math.Sin(2 * math.Pi * 440.0 * float64(produced+i) / float64(srcRate)))
			bits := math.Float32bits(v)
			binary.LittleEndian.PutUint32(buf[i*8:], bits)
			binary.LittleEndian.PutUint32(buf[i*8+4:], bits)
		}
		out := rs.Process(buf, 2, 32, true)
		totalOutBytes += len(out)
		produced += n
	}

	outFrames := totalOutBytes / 4
	// Expect 44100 +/- 1 frames (exact rate, zero drift).
	if outFrames < 44099 || outFrames > 44101 {
		t.Fatalf("expected ~44100 output frames, got %d", outFrames)
	}
}
