// Package config loads and saves optional JSON device profiles (config.json)
// so WinAirPlay can be started via tray / double-click without CLI flags.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const DefaultFileName = "config.json"

// Profile describes one AirPlay speaker / room configuration.
type Profile struct {
	Name     string   `json:"name,omitempty"`
	Host     string   `json:"host,omitempty"`
	Port     int      `json:"port,omitempty"`
	Password string   `json:"password,omitempty"`
	Volume   *float64 `json:"volume,omitempty"`
	BufferMS int      `json:"buffer_ms,omitempty"`
	Mode     string   `json:"mode,omitempty"`   // "all" (default) | "device" | "app"
	Device   string   `json:"device,omitempty"` // output device name/id when mode="device"
	App      string   `json:"app,omitempty"`    // process name or window title when mode="app"
}

// Config is the root structure of config.json.
type Config struct {
	DefaultProfile string             `json:"default_profile,omitempty"`
	APIListen      string             `json:"api_listen,omitempty"` // e.g. "127.0.0.1:8765" or "0.0.0.0:8765"
	AutoConnect    *bool              `json:"auto_connect,omitempty"`
	Profiles       map[string]Profile `json:"profiles"`
}

// FindPath locates config.json (explicit path > current directory > exe directory)
// and always returns an absolute path so UNC/WSL paths work reliably on Windows.
func FindPath(explicit string) (string, bool) {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			abs = explicit
		}
		_, statErr := os.Stat(abs)
		return abs, statErr == nil
	}
	var candidates []string
	if absCwd, err := filepath.Abs(DefaultFileName); err == nil {
		candidates = append(candidates, absCwd)
	}
	exeDefault := DefaultFileName
	if exe, err := os.Executable(); err == nil {
		exeCfg := filepath.Join(filepath.Dir(exe), DefaultFileName)
		exeDefault = exeCfg
		if len(candidates) == 0 || candidates[0] != exeCfg {
			candidates = append(candidates, exeCfg)
		}
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, true
		}
	}
	return exeDefault, false
}

// Load reads and parses a config.json file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Strip UTF-8 BOM if edited with Windows Notepad.
	data = stripBOM(data)
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config.json ungültig (%s): %w", path, err)
	}
	if cfg.Profiles == nil {
		cfg.Profiles = make(map[string]Profile)
	}
	return &cfg, nil
}

// Save writes cfg as pretty-printed JSON to path.
func Save(path string, cfg *Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o644)
}

// Lookup finds a profile by case-insensitive key.
func (c *Config) Lookup(key string) (string, Profile, error) {
	if c == nil || len(c.Profiles) == 0 {
		return "", Profile{}, errors.New("keine Profile in config.json definiert")
	}
	if p, ok := c.Profiles[key]; ok {
		return key, p, nil
	}
	low := strings.ToLower(strings.TrimSpace(key))
	for k, p := range c.Profiles {
		if strings.ToLower(k) == low {
			return k, p, nil
		}
	}
	return "", Profile{}, fmt.Errorf("Profil %q nicht in config.json gefunden (verfügbar: %s)",
		key, strings.Join(c.ProfileNames(), ", "))
}

// ProfileNames returns all profile keys sorted alphabetically.
func (c *Config) ProfileNames() []string {
	if c == nil {
		return nil
	}
	names := make([]string, 0, len(c.Profiles))
	for k := range c.Profiles {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func stripBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}
