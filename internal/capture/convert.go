package capture

import (
	"encoding/binary"
	"math"

	"winairplay/internal/alac"
)

// Resampler converts arbitrary-sized input audio buffers to 44100 Hz stereo
// signed 16-bit LE PCM while maintaining continuous fractional phase across
// chunk boundaries (zero clicks, zero sample-rate rounding drift).
type Resampler struct {
	srcRate int
	step    float64 // input frames per output frame (srcRate / 44100)
	phase   float64 // fractional position within [prev, cur[0], cur[1], ...]
	hasPrev bool
	prevL   float32
	prevR   float32
}

// NewResampler initializes a continuous-phase resampler for srcRate -> 44100 Hz.
func NewResampler(srcRate int) *Resampler {
	if srcRate <= 0 {
		srcRate = alac.SampleRate
	}
	return &Resampler{
		srcRate: srcRate,
		step:    float64(srcRate) / float64(alac.SampleRate),
	}
}

// Process converts a raw WASAPI buffer into 44100 Hz stereo s16le bytes.
func (r *Resampler) Process(raw []byte, srcChannels, bitsPerSample int, isFloat bool) []byte {
	if srcChannels <= 0 || bitsPerSample <= 0 {
		return nil
	}
	bytesPerSample := bitsPerSample / 8
	frameStride := srcChannels * bytesPerSample
	if frameStride <= 0 || len(raw) < frameStride {
		return nil
	}
	inFrames := len(raw) / frameStride
	if inFrames == 0 {
		return nil
	}

	// Fast path: already 44100 Hz, no resampling needed.
	if r.srcRate == alac.SampleRate {
		out := make([]byte, inFrames*alac.Channels*alac.BytesPerSample)
		for f := 0; f < inFrames; f++ {
			base := f * frameStride
			l := readSample(raw[base:base+bytesPerSample], bitsPerSample, isFloat)
			rv := l
			if srcChannels >= 2 {
				rv = readSample(raw[base+bytesPerSample:base+2*bytesPerSample], bitsPerSample, isFloat)
			}
			binary.LittleEndian.PutUint16(out[f*4:], uint16(clampS16(l)))
			binary.LittleEndian.PutUint16(out[f*4+2:], uint16(clampS16(rv)))
		}
		return out
	}

	// Decode input chunk into stereo float32 with optional previous boundary frame at index 0.
	offset := 0
	if r.hasPrev {
		offset = 1
	}
	left := make([]float32, inFrames+offset)
	right := make([]float32, inFrames+offset)
	if r.hasPrev {
		left[0] = r.prevL
		right[0] = r.prevR
	}
	for f := 0; f < inFrames; f++ {
		base := f * frameStride
		l := readSample(raw[base:base+bytesPerSample], bitsPerSample, isFloat)
		rv := l
		if srcChannels >= 2 {
			rv = readSample(raw[base+bytesPerSample:base+2*bytesPerSample], bitsPerSample, isFloat)
		}
		left[f+offset] = l
		right[f+offset] = rv
	}

	// Number of valid samples in left/right is N = inFrames + offset.
	// When hasPrev is true, sample 0 is the previous chunk's last sample (t = -1)
	// and sample 1 is the current chunk's first sample (t = 0).
	// We keep phase relative to the current chunk's start (t >= -1, advance while t <= inFrames-1).
	estOut := int(float64(inFrames)/r.step) + 4
	out := make([]byte, 0, estOut*4)

	maxT := float64(inFrames - 1)
	pos := r.phase
	for pos <= maxT {
		idxF := pos + float64(offset)
		if idxF < 0 {
			idxF = 0
		}
		i0 := int(math.Floor(idxF))
		frac := float32(idxF - float64(i0))
		i1 := i0 + 1
		if i1 >= len(left) {
			i1 = len(left) - 1
		}
		l := left[i0] + frac*(left[i1]-left[i0])
		rv := right[i0] + frac*(right[i1]-right[i0])

		var tmp [4]byte
		binary.LittleEndian.PutUint16(tmp[0:2], uint16(clampS16(l)))
		binary.LittleEndian.PutUint16(tmp[2:4], uint16(clampS16(rv)))
		out = append(out, tmp[:]...)

		pos += r.step
	}

	// Carry fractional remainder into the next chunk (shifted by inFrames).
	r.phase = pos - float64(inFrames)
	r.prevL = left[len(left)-1]
	r.prevR = right[len(right)-1]
	r.hasPrev = true
	return out
}

// ConvertToRAOPPCM is a stateless convenience wrapper around Resampler.
func ConvertToRAOPPCM(raw []byte, srcRate, srcChannels, bitsPerSample int, isFloat bool) []byte {
	return NewResampler(srcRate).Process(raw, srcChannels, bitsPerSample, isFloat)
}

func readSample(b []byte, bits int, isFloat bool) float32 {
	switch {
	case isFloat && bits == 32 && len(b) >= 4:
		return math.Float32frombits(binary.LittleEndian.Uint32(b))
	case !isFloat && bits == 16 && len(b) >= 2:
		return float32(int16(binary.LittleEndian.Uint16(b))) / 32768.0
	case !isFloat && bits == 32 && len(b) >= 4:
		return float32(int32(binary.LittleEndian.Uint32(b))) / 2147483648.0
	default:
		return 0
	}
}

func clampS16(v float32) int16 {
	if v > 1.0 {
		v = 1.0
	} else if v < -1.0 {
		v = -1.0
	}
	return int16(v * 32767.0)
}
