//go:build !windows && !linux

package capture

import (
	"errors"
	"time"
)

// Loopback is supported on Windows (WASAPI) and Linux (PipeWire/PulseAudio).
type Loopback struct {
	DeviceName string
	SampleRate int
	Channels   int
}

func Start(SourceConfig) (*Loopback, error) {
	return nil, errors.New("Audio-Loopback wird aktuell unter Windows und Linux unterstützt")
}

func ListOutputDevices() ([]AudioDevice, error) { return nil, nil }
func ListApps() ([]AudioApp, error)             { return nil, nil }

func (l *Loopback) ReadChunk(time.Duration) []byte { return nil }
func (l *Loopback) Stop()                          {}
