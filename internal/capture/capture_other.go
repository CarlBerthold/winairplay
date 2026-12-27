//go:build !windows

package capture

import (
	"errors"
	"time"
)

// Loopback is only supported on Windows (WASAPI loopback).
type Loopback struct {
	DeviceName string
	SampleRate int
	Channels   int
}

func Start() (*Loopback, error) {
	return nil, errors.New("WASAPI-Loopback ist nur unter Windows verfügbar")
}

func (l *Loopback) ReadChunk(time.Duration) []byte { return nil }
func (l *Loopback) Stop()                          {}
