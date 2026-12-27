//go:build windows

// Package capture implements native Windows WASAPI loopback audio capture
// via COM / go-wca with zero CGO dependencies.
package capture

import (
	"fmt"
	"log"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/moutend/go-wca/pkg/wca"

	"winairplay/internal/alac"
)

const (
	waveFormatIEEEFloat  = 3
	waveFormatExtensible = 0xFFFE
)

var (
	winmm               = syscall.NewLazyDLL("winmm.dll")
	procTimeBeginPeriod = winmm.NewProc("timeBeginPeriod")
	procTimeEndPeriod   = winmm.NewProc("timeEndPeriod")
)

// Loopback captures the default Windows playback device audio into 352-frame
// 44.1 kHz stereo s16le chunks.
type Loopback struct {
	DeviceName string
	SampleRate int
	Channels   int

	chunks chan []byte
	stopCh chan struct{}
	once   sync.Once
	wg     sync.WaitGroup
}

// Start initializes WASAPI loopback on the default Windows audio output.
func Start() (*Loopback, error) {
	lb := &Loopback{
		chunks: make(chan []byte, 128),
		stopCh: make(chan struct{}),
	}

	ready := make(chan error, 1)
	lb.wg.Add(1)
	go lb.run(ready)

	if err := <-ready; err != nil {
		lb.Stop()
		return nil, err
	}
	return lb, nil
}

// ReadChunk returns the next 1408-byte PCM packet, or nil on timeout.
func (l *Loopback) ReadChunk(timeout time.Duration) []byte {
	if timeout <= 0 {
		select {
		case chunk := <-l.chunks:
			return chunk
		default:
			return nil
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case chunk := <-l.chunks:
		return chunk
	case <-timer.C:
		return nil
	}
}

// Stop stops the WASAPI capture thread cleanly.
func (l *Loopback) Stop() {
	l.once.Do(func() { close(l.stopCh) })
	l.wg.Wait()
}

func (l *Loopback) run(ready chan<- error) {
	defer l.wg.Done()

	// Request 1 ms Windows multimedia timer resolution (default is 15.6 ms).
	_, _, _ = procTimeBeginPeriod.Call(1)
	defer func() { _, _, _ = procTimeEndPeriod.Call(1) }()

	if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil {
		ready <- fmt.Errorf("CoInitializeEx fehlgeschlagen: %w", err)
		return
	}
	defer ole.CoUninitialize()

	var mmde *wca.IMMDeviceEnumerator
	if err := wca.CoCreateInstance(wca.CLSID_MMDeviceEnumerator, 0, wca.CLSCTX_ALL, wca.IID_IMMDeviceEnumerator, &mmde); err != nil {
		ready <- fmt.Errorf("IMMDeviceEnumerator fehlgeschlagen: %w", err)
		return
	}
	defer mmde.Release()

	var mmd *wca.IMMDevice
	if err := mmde.GetDefaultAudioEndpoint(wca.ERender, wca.EConsole, &mmd); err != nil {
		ready <- fmt.Errorf("Standard-Ausgabegerät nicht gefunden: %w", err)
		return
	}
	defer mmd.Release()

	var ps *wca.IPropertyStore
	if err := mmd.OpenPropertyStore(wca.STGM_READ, &ps); err == nil {
		var pv wca.PROPVARIANT
		if err := ps.GetValue(&wca.PKEY_Device_FriendlyName, &pv); err == nil {
			l.DeviceName = pv.String()
		}
		ps.Release()
	}
	if l.DeviceName == "" {
		l.DeviceName = "Windows Standard-Ausgang"
	}

	var ac *wca.IAudioClient
	if err := mmd.Activate(wca.IID_IAudioClient, wca.CLSCTX_ALL, nil, &ac); err != nil {
		ready <- fmt.Errorf("IAudioClient Activate fehlgeschlagen: %w", err)
		return
	}
	defer ac.Release()

	var wfx *wca.WAVEFORMATEX
	if err := ac.GetMixFormat(&wfx); err != nil {
		ready <- fmt.Errorf("GetMixFormat fehlgeschlagen: %w", err)
		return
	}
	defer ole.CoTaskMemFree(uintptr(unsafe.Pointer(wfx)))

	l.SampleRate = int(wfx.NSamplesPerSec)
	l.Channels = int(wfx.NChannels)
	bits := int(wfx.WBitsPerSample)
	isFloat := wfx.WFormatTag == waveFormatIEEEFloat || (wfx.WFormatTag == waveFormatExtensible && bits == 32)
	blockAlign := int(wfx.NBlockAlign)

	// Request a generous 100 ms WASAPI shared ring buffer (100ns units) to prevent
	// internal capture overruns during short Windows scheduler spikes.
	const bufferDuration100ms wca.REFERENCE_TIME = 1_000_000

	if err := ac.Initialize(
		wca.AUDCLNT_SHAREMODE_SHARED,
		wca.AUDCLNT_STREAMFLAGS_LOOPBACK,
		bufferDuration100ms,
		0,
		wfx,
		nil,
	); err != nil {
		ready <- fmt.Errorf("IAudioClient Initialize (Loopback) fehlgeschlagen: %w", err)
		return
	}

	var acc *wca.IAudioCaptureClient
	if err := ac.GetService(wca.IID_IAudioCaptureClient, &acc); err != nil {
		ready <- fmt.Errorf("IAudioCaptureClient fehlgeschlagen: %w", err)
		return
	}
	defer acc.Release()

	if err := ac.Start(); err != nil {
		ready <- fmt.Errorf("Audio-Capture Start fehlgeschlagen: %w", err)
		return
	}
	defer ac.Stop()

	log.Printf("[INFO] WASAPI-Loopback aktiv: %s (%d Hz, %d ch, %d bit, float=%v)",
		l.DeviceName, l.SampleRate, l.Channels, bits, isFloat)
	ready <- nil

	resampler := NewResampler(l.SampleRate)
	var pending []byte
	var silentScratch []byte

	const pollInterval = 3 * time.Millisecond

	for {
		select {
		case <-l.stopCh:
			return
		default:
		}

		var packetLen uint32
		if err := acc.GetNextPacketSize(&packetLen); err != nil {
			time.Sleep(pollInterval)
			continue
		}
		for packetLen > 0 {
			var dataPtr *byte
			var numFrames uint32
			var flags uint32
			if err := acc.GetBuffer(&dataPtr, &numFrames, &flags, nil, nil); err != nil {
				break
			}
			byteCount := int(numFrames) * blockAlign
			if byteCount > 0 {
				var converted []byte
				if flags&wca.AUDCLNT_BUFFERFLAGS_SILENT != 0 {
					if len(silentScratch) < byteCount {
						silentScratch = make([]byte, byteCount)
					}
					converted = resampler.Process(silentScratch[:byteCount], l.Channels, bits, isFloat)
				} else {
					raw := unsafe.Slice(dataPtr, byteCount)
					converted = resampler.Process(raw, l.Channels, bits, isFloat)
				}
				pending = append(pending, converted...)
				for len(pending) >= alac.PCMPacketBytes {
					chunk := make([]byte, alac.PCMPacketBytes)
					copy(chunk, pending[:alac.PCMPacketBytes])
					pending = pending[alac.PCMPacketBytes:]
					select {
					case l.chunks <- chunk:
					default:
						// Queue full: drop oldest frame to bound latency.
						select {
						case <-l.chunks:
						default:
						}
						select {
						case l.chunks <- chunk:
						default:
						}
					}
				}
			}
			_ = acc.ReleaseBuffer(numFrames)
			if err := acc.GetNextPacketSize(&packetLen); err != nil {
				break
			}
		}
		time.Sleep(pollInterval)
	}
}
