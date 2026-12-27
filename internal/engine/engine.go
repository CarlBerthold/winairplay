// Package engine manages the live AirPlay streaming lifecycle (connect, capture,
// send, live volume, reconnect, and status reporting) shared by CLI, Tray, and API.
package engine

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"winairplay/internal/alac"
	"winairplay/internal/capture"
	"winairplay/internal/discovery"
	"winairplay/internal/raop"
)

var (
	silencePacket  = make([]byte, alac.PCMPacketBytes)
	packetInterval = time.Duration(alac.FramesPerPacket) * time.Second / time.Duration(alac.SampleRate)
)

const (
	StateStopped    = "stopped"
	StateConnecting = "connecting"
	StateStreaming  = "streaming"
	StateError      = "error"
)

// Params describes what and where to stream.
type Params struct {
	Profile     string               `json:"profile,omitempty"`
	Host        string               `json:"host,omitempty"`
	Port        int                  `json:"port,omitempty"`
	Name        string               `json:"name,omitempty"`
	Password    string               `json:"password,omitempty"`
	Volume      float64              `json:"volume"`
	BufferMS    int                  `json:"buffer_ms"`
	ScanTimeout time.Duration        `json:"-"`
	NoEncrypt   bool                 `json:"no_encrypt,omitempty"`
	PubKeyPath  string               `json:"-"`
	NoReconnect bool                 `json:"-"`
	Source      capture.SourceConfig `json:"source"`
}

// StatusSnapshot is a thread-safe view of the engine's current state.
type StatusSnapshot struct {
	State         string               `json:"state"`
	Profile       string               `json:"profile,omitempty"`
	TargetName    string               `json:"target_name,omitempty"`
	TargetHost    string               `json:"target_host,omitempty"`
	TargetPort    int                  `json:"target_port,omitempty"`
	Source        capture.SourceConfig `json:"source"`
	SourceLabel   string               `json:"source_label,omitempty"`
	Volume        float64              `json:"volume"`
	BufferMS      int                  `json:"buffer_ms"`
	PacketsSent   uint64               `json:"packets_sent"`
	TimingReplies uint64               `json:"timing_replies"`
	Retransmits   uint64               `json:"retransmits"`
	LastError     string               `json:"last_error,omitempty"`
}

// Engine coordinates one active AirPlay audio stream.
type Engine struct {
	mu       sync.RWMutex
	state    string
	params   Params
	target   discovery.Device
	srcLabel string
	lastErr  string

	client    *raop.Client
	cancelCh  chan struct{}
	doneCh    chan struct{}
	listeners []func(StatusSnapshot)
}

// New creates an idle streaming engine.
func New() *Engine {
	return &Engine{
		state: StateStopped,
		params: Params{
			Port:        7000,
			Volume:      80,
			BufferMS:    1000,
			ScanTimeout: 3 * time.Second,
			Source:      capture.SourceConfig{Mode: capture.ModeAll},
		},
	}
}

// OnChange registers a callback invoked whenever state changes.
func (e *Engine) OnChange(fn func(StatusSnapshot)) {
	e.mu.Lock()
	e.listeners = append(e.listeners, fn)
	e.mu.Unlock()
}

func (e *Engine) notify() {
	snap := e.Status()
	e.mu.RLock()
	cbs := append([]func(StatusSnapshot){}, e.listeners...)
	e.mu.RUnlock()
	for _, fn := range cbs {
		fn(snap)
	}
}

// Status returns the current engine snapshot.
func (e *Engine) Status() StatusSnapshot {
	e.mu.RLock()
	defer e.mu.RUnlock()

	var pkts, timing, retr uint64
	if e.client != nil {
		pkts, timing, retr = e.client.Stats()
	}
	return StatusSnapshot{
		State:         e.state,
		Profile:       e.params.Profile,
		TargetName:    e.target.Name,
		TargetHost:    e.target.Host,
		TargetPort:    e.target.Port,
		Source:        e.params.Source,
		SourceLabel:   e.srcLabel,
		Volume:        e.params.Volume,
		BufferMS:      e.params.BufferMS,
		PacketsSent:   pkts,
		TimingReplies: timing,
		Retransmits:   retr,
		LastError:     e.lastErr,
	}
}

// CurrentParams returns a copy of the most recently configured parameters.
func (e *Engine) CurrentParams() Params {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.params
}

// Start stops any existing session and begins streaming with the given params.
func (e *Engine) Start(p Params) {
	if p.Port <= 0 {
		p.Port = 7000
	}
	if p.BufferMS <= 0 {
		p.BufferMS = 1000
	}
	if p.ScanTimeout <= 0 {
		p.ScanTimeout = 3 * time.Second
	}
	if p.Volume < 0 {
		p.Volume = 0
	}
	if p.Volume > 100 {
		p.Volume = 100
	}
	p.Source.Mode = capture.NormalizeMode(p.Source.Mode)

	e.Stop()

	cancelCh := make(chan struct{})
	doneCh := make(chan struct{})

	e.mu.Lock()
	e.params = p
	e.state = StateConnecting
	e.lastErr = ""
	e.target = discovery.Device{Name: p.Name, Host: p.Host, Port: p.Port}
	e.cancelCh = cancelCh
	e.doneCh = doneCh
	e.mu.Unlock()
	e.notify()

	go e.runLoop(p, cancelCh, doneCh)
}

// Stop terminates the current stream and blocks until cleanup finishes.
func (e *Engine) Stop() {
	e.mu.Lock()
	cancelCh := e.cancelCh
	doneCh := e.doneCh
	e.cancelCh = nil
	e.doneCh = nil
	e.mu.Unlock()

	if cancelCh != nil {
		close(cancelCh)
		<-doneCh
	}

	e.mu.Lock()
	e.state = StateStopped
	e.client = nil
	e.srcLabel = ""
	e.mu.Unlock()
	e.notify()
}

// SetVolume updates playback volume live on the active AirPlay receiver.
func (e *Engine) SetVolume(percent float64) error {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	e.mu.Lock()
	e.params.Volume = percent
	cli := e.client
	e.mu.Unlock()

	if cli != nil {
		if err := cli.SetVolume(percent); err != nil {
			return err
		}
	}
	e.notify()
	return nil
}

func (e *Engine) runLoop(p Params, cancelCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)

	for {
		select {
		case <-cancelCh:
			return
		default:
		}

		err := e.streamOnce(p, cancelCh)
		select {
		case <-cancelCh:
			return
		default:
		}
		if err == nil {
			return
		}

		e.mu.Lock()
		e.state = StateError
		e.lastErr = err.Error()
		e.client = nil
		e.mu.Unlock()
		e.notify()
		log.Printf("[Fehler] %v", err)

		if p.NoReconnect {
			return
		}

		select {
		case <-time.After(5 * time.Second):
		case <-cancelCh:
			return
		}

		e.mu.Lock()
		e.state = StateConnecting
		e.mu.Unlock()
		e.notify()
	}
}

func (e *Engine) streamOnce(p Params, cancelCh <-chan struct{}) error {
	target, err := resolveTarget(p)
	if err != nil {
		return err
	}

	e.mu.Lock()
	e.target = target
	e.state = StateConnecting
	e.mu.Unlock()
	e.notify()

	latencyFrames := uint32(float64(alac.SampleRate) * (float64(p.BufferMS) / 1000.0))
	if latencyFrames < alac.FramesPerPacket {
		latencyFrames = alac.FramesPerPacket
	}

	client, err := raop.New(raop.Config{
		Host:          target.Host,
		Port:          target.Port,
		Password:      p.Password,
		Volume:        p.Volume,
		LatencyFrames: latencyFrames,
		Encrypt:       !p.NoEncrypt,
		PubKeyPath:    p.PubKeyPath,
	})
	if err != nil {
		return err
	}
	if err := client.Connect(); err != nil {
		client.Close()
		return err
	}
	defer func() {
		e.mu.Lock()
		if e.client == client {
			e.client = nil
		}
		e.mu.Unlock()
		client.Close()
	}()

	lb, err := capture.Start(p.Source)
	if err != nil {
		return err
	}
	defer lb.Stop()

	e.mu.Lock()
	e.client = client
	e.srcLabel = lb.DeviceName
	e.state = StateStreaming
	e.lastErr = ""
	e.mu.Unlock()
	e.notify()

	log.Printf("[INFO] Streaming aktiv -> %s | Quelle: %s | Lautstärke: %.0f%% | Puffer: %d ms",
		target.Display(), lb.DeviceName, p.Volume, p.BufferMS)

	idle := false
	for {
		select {
		case <-cancelCh:
			return nil
		default:
		}

		wait := 35 * time.Millisecond
		if idle {
			wait = packetInterval
		}
		chunk := lb.ReadChunk(wait)
		if chunk != nil {
			idle = false
			if err := client.SendPCMFrame(chunk); err != nil {
				return err
			}
			continue
		}
		idle = true
		if err := client.SendPCMFrame(silencePacket); err != nil {
			return err
		}
	}
}

func resolveTarget(p Params) (discovery.Device, error) {
	if p.Host != "" {
		name := p.Name
		if name == "" {
			name = p.Host
		}
		return discovery.Device{Name: name, Host: p.Host, Port: p.Port}, nil
	}
	devs, err := discovery.Discover(p.ScanTimeout)
	if err != nil {
		return discovery.Device{}, err
	}
	if len(devs) == 0 {
		return discovery.Device{}, errors.New("keine AirPort Express / AirPlay-Geräte im WLAN gefunden")
	}
	if p.Name != "" {
		needle := strings.ToLower(strings.TrimSpace(p.Name))
		for _, d := range devs {
			if strings.Contains(strings.ToLower(d.Name), needle) || strings.Contains(d.Host, needle) {
				return d, nil
			}
		}
		return discovery.Device{}, fmt.Errorf("kein AirPlay-Gerät mit %q gefunden", p.Name)
	}
	return devs[0], nil
}
