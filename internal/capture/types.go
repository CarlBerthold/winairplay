package capture

// Supported audio capture modes across Windows and Linux.
const (
	ModeAll    = "all"
	ModeDevice = "device"
	ModeApp    = "app"
)

// SourceConfig selects what system audio should be captured.
type SourceConfig struct {
	Mode   string `json:"mode"`             // "all" (default) | "device" | "app"
	Device string `json:"device,omitempty"` // output device ID or name substring (mode="device")
	App    string `json:"app,omitempty"`    // process name, window title, or Linux node ID (mode="app")
	PID    uint32 `json:"pid,omitempty"`    // optional explicit PID (mode="app")
}

// AudioDevice represents a selectable playback device / sink.
type AudioDevice struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsDefault bool   `json:"is_default"`
}

// AudioApp represents a running application/window that can be captured individually.
type AudioApp struct {
	ID          string `json:"id"`                     // PID string on Windows, PipeWire/PA node ID on Linux
	PID         uint32 `json:"pid,omitempty"`          // OS process ID when available
	ProcessName string `json:"process_name"`           // e.g. "spotify.exe" or "firefox"
	WindowTitle string `json:"window_title,omitempty"` // visible window title when available
	Label       string `json:"label"`                  // human-friendly menu label
}

// NormalizeMode coerces empty/unknown modes to ModeAll.
func NormalizeMode(mode string) string {
	switch mode {
	case ModeDevice:
		return ModeDevice
	case ModeApp:
		return ModeApp
	default:
		return ModeAll
	}
}
