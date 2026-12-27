//go:build linux

// Package capture implements Linux audio loopback capture using PipeWire
// (pw-record / pw-dump) or PulseAudio (parec / pactl) without CGO.
package capture

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"winairplay/internal/alac"
)

// Loopback captures Linux audio into 352-frame 44.1 kHz stereo s16le chunks.
type Loopback struct {
	DeviceName string
	SampleRate int
	Channels   int

	cfg    SourceConfig
	chunks chan []byte
	stopCh chan struct{}
	once   sync.Once
	wg     sync.WaitGroup
	cmd    *exec.Cmd
	mu     sync.Mutex
}

// Start launches PipeWire (pw-record) or PulseAudio (parec) capture.
func Start(cfg SourceConfig) (*Loopback, error) {
	cfg.Mode = NormalizeMode(cfg.Mode)
	lb := &Loopback{
		cfg:        cfg,
		SampleRate: alac.SampleRate,
		Channels:   alac.Channels,
		chunks:     make(chan []byte, 128),
		stopCh:     make(chan struct{}),
	}

	cmd, label, err := buildLinuxCaptureCmd(cfg)
	if err != nil {
		return nil, err
	}
	lb.DeviceName = label

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("Linux Audio-Capture Start fehlgeschlagen: %w", err)
	}
	lb.mu.Lock()
	lb.cmd = cmd
	lb.mu.Unlock()

	log.Printf("[INFO] Linux Audio-Capture aktiv: %s (44100 Hz, 2 ch, s16le)", lb.DeviceName)
	lb.wg.Add(1)
	go lb.readLoop(stdout, &stderrBuf)
	return lb, nil
}

func (l *Loopback) readLoop(r io.Reader, stderrBuf *bytes.Buffer) {
	defer l.wg.Done()
	buf := make([]byte, alac.PCMPacketBytes)
	for {
		select {
		case <-l.stopCh:
			return
		default:
		}
		if _, err := io.ReadFull(r, buf); err != nil {
			if msg := strings.TrimSpace(stderrBuf.String()); msg != "" {
				log.Printf("[WARN] Capture beendet: %s", msg)
			}
			return
		}
		chunk := make([]byte, alac.PCMPacketBytes)
		copy(chunk, buf)
		select {
		case l.chunks <- chunk:
		default:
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

// Stop terminates the underlying pw-record / parec process cleanly.
func (l *Loopback) Stop() {
	l.once.Do(func() {
		close(l.stopCh)
		l.mu.Lock()
		cmd := l.cmd
		l.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	l.wg.Wait()
}

// ListOutputDevices lists active PipeWire/PulseAudio sinks via pactl.
func ListOutputDevices() ([]AudioDevice, error) {
	if _, err := exec.LookPath("pactl"); err != nil {
		return nil, errors.New("pactl nicht gefunden (installiere pipewire-pulse oder pulseaudio-utils)")
	}
	defSink := ""
	if out, err := exec.Command("pactl", "get-default-sink").Output(); err == nil {
		defSink = strings.TrimSpace(string(out))
	}

	out, err := exec.Command("pactl", "list", "short", "sinks").Output()
	if err != nil {
		return nil, err
	}
	var devices []AudioDevice
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		name := fields[1]
		devices = append(devices, AudioDevice{
			ID:        name,
			Name:      name,
			IsDefault: name == defSink,
		})
	}
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].IsDefault != devices[j].IsDefault {
			return devices[i].IsDefault
		}
		return devices[i].Name < devices[j].Name
	})
	return devices, nil
}

// ListApps lists currently active PipeWire playback streams (Audio/Output/Audio).
func ListApps() ([]AudioApp, error) {
	if _, err := exec.LookPath("pw-dump"); err != nil {
		return nil, nil
	}
	out, err := exec.Command("pw-dump").Output()
	if err != nil {
		return nil, err
	}
	var objs []struct {
		ID   int    `json:"id"`
		Type string `json:"type"`
		Info struct {
			Props map[string]any `json:"props"`
		} `json:"info"`
	}
	if err := json.Unmarshal(out, &objs); err != nil {
		return nil, err
	}

	var apps []AudioApp
	for _, o := range objs {
		if o.Type != "PipeWire:Interface:Node" {
			continue
		}
		mediaClass, _ := o.Info.Props["media.class"].(string)
		if mediaClass != "Stream/Output/Audio" {
			continue
		}
		appName, _ := o.Info.Props["application.name"].(string)
		mediaName, _ := o.Info.Props["media.name"].(string)
		if appName == "" {
			appName, _ = o.Info.Props["node.name"].(string)
		}
		if appName == "" {
			continue
		}
		label := appName
		if mediaName != "" && mediaName != appName {
			label = fmt.Sprintf("%s — %s", appName, mediaName)
		}
		apps = append(apps, AudioApp{
			ID:          strconv.Itoa(o.ID),
			ProcessName: appName,
			WindowTitle: mediaName,
			Label:       label,
		})
	}
	sort.Slice(apps, func(i, j int) bool {
		return strings.ToLower(apps[i].Label) < strings.ToLower(apps[j].Label)
	})
	return apps, nil
}

func buildLinuxCaptureCmd(cfg SourceConfig) (*exec.Cmd, string, error) {
	hasPW := exec.Command("sh", "-c", "command -v pw-record").Run() == nil
	hasPA := exec.Command("sh", "-c", "command -v parec").Run() == nil

	if cfg.Mode == ModeApp {
		if !hasPW {
			return nil, "", errors.New("App-Capture unter Linux benötigt PipeWire (pw-record)")
		}
		target := strings.TrimSpace(cfg.App)
		if target == "" {
			return nil, "", errors.New("keine Anwendung für mode=app angegeben")
		}
		if _, err := strconv.Atoi(target); err != nil {
			apps, _ := ListApps()
			needle := strings.ToLower(target)
			for _, a := range apps {
				if strings.Contains(strings.ToLower(a.ProcessName), needle) || strings.Contains(strings.ToLower(a.Label), needle) {
					target = a.ID
					break
				}
			}
		}
		cmd := exec.Command("pw-record",
			"--target", target,
			"--rate", strconv.Itoa(alac.SampleRate),
			"--channels", strconv.Itoa(alac.Channels),
			"--format", "s16",
			"-",
		)
		return cmd, fmt.Sprintf("PipeWire App (%s)", target), nil
	}

	// Device or All (sink monitor)
	monitor := ""
	label := "Linux Standard-Audio"
	if cfg.Mode == ModeDevice && cfg.Device != "" {
		monitor = cfg.Device
		if !strings.HasSuffix(monitor, ".monitor") {
			monitor += ".monitor"
		}
		label = cfg.Device
	} else if _, err := exec.LookPath("pactl"); err == nil {
		if out, err := exec.Command("pactl", "get-default-sink").Output(); err == nil {
			if sink := strings.TrimSpace(string(out)); sink != "" {
				monitor = sink + ".monitor"
				label = sink
			}
		}
	}

	if hasPA {
		args := []string{
			"--format=s16le",
			fmt.Sprintf("--rate=%d", alac.SampleRate),
			fmt.Sprintf("--channels=%d", alac.Channels),
			"--latency-msec=20",
		}
		if monitor != "" {
			args = append(args, "-d", monitor)
		}
		return exec.Command("parec", args...), label, nil
	}
	if hasPW {
		args := []string{
			"--rate", strconv.Itoa(alac.SampleRate),
			"--channels", strconv.Itoa(alac.Channels),
			"--format", "s16",
			"-",
		}
		return exec.Command("pw-record", args...), label, nil
	}
	return nil, "", errors.New("weder parec (PulseAudio/PipeWire-Pulse) noch pw-record (PipeWire) gefunden")
}
