// Package api exposes an optional lightweight HTTP JSON REST API (v1) for
// Smart Home integrations (Home Assistant, scripts, open-source frontends).
package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"time"

	"winairplay/internal/capture"
	"winairplay/internal/config"
	"winairplay/internal/discovery"
	"winairplay/internal/engine"
)

// Server serves the /api/v1 REST endpoints.
type Server struct {
	engine  *engine.Engine
	getCfg  func() *config.Config
	httpSrv *http.Server
	addr    string
}

// New creates a REST API server bound to listenAddr (e.g. "127.0.0.1:8765").
func New(listenAddr string, eng *engine.Engine, getCfg func() *config.Config) *Server {
	s := &Server{
		engine: eng,
		getCfg: getCfg,
		addr:   listenAddr,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", s.handleStatus)
	mux.HandleFunc("/api/v1/devices", s.handleDevices)
	mux.HandleFunc("/api/v1/sources", s.handleSources)
	mux.HandleFunc("/api/v1/profiles", s.handleProfiles)
	mux.HandleFunc("/api/v1/start", s.handleStart)
	mux.HandleFunc("/api/v1/stop", s.handleStop)
	mux.HandleFunc("/api/v1/volume", s.handleVolume)

	s.httpSrv = &http.Server{
		Addr:              listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

// Start begins listening in a background goroutine and returns the bound address.
func (s *Server) Start() (string, error) {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return "", err
	}
	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return ln.Addr().String(), nil
}

// Handler returns the underlying HTTP handler (useful for tests).
func (s *Server) Handler() http.Handler {
	return s.httpSrv.Handler
}

// Close gracefully shuts down the HTTP server.
func (s *Server) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return s.httpSrv.Shutdown(ctx)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "use GET")
		return
	}
	writeJSON(w, http.StatusOK, s.engine.Status())
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "use GET")
		return
	}
	devs, err := discovery.Discover(3 * time.Second)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if devs == nil {
		devs = []discovery.Device{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devs})
}

func (s *Server) handleSources(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "use GET")
		return
	}
	devices, devErr := capture.ListOutputDevices()
	apps, appErr := capture.ListApps()
	if devices == nil {
		devices = []capture.AudioDevice{}
	}
	if apps == nil {
		apps = []capture.AudioApp{}
	}
	resp := map[string]any{
		"devices": devices,
		"apps":    apps,
	}
	if devErr != nil {
		resp["devices_error"] = devErr.Error()
	}
	if appErr != nil {
		resp["apps_error"] = appErr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleProfiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "use GET")
		return
	}
	var cfg *config.Config
	if s.getCfg != nil {
		cfg = s.getCfg()
	}
	if cfg == nil {
		cfg = &config.Config{Profiles: map[string]config.Profile{}}
	}
	writeJSON(w, http.StatusOK, cfg)
}

type startRequest struct {
	Profile  string   `json:"profile,omitempty"`
	Host     string   `json:"host,omitempty"`
	Port     int      `json:"port,omitempty"`
	Name     string   `json:"name,omitempty"`
	Password string   `json:"password,omitempty"`
	Volume   *float64 `json:"volume,omitempty"`
	BufferMS int      `json:"buffer_ms,omitempty"`
	Mode     string   `json:"mode,omitempty"`   // "all" | "device" | "app"
	Device   string   `json:"device,omitempty"` // output device name/id
	App      string   `json:"app,omitempty"`    // process name or window title
	PID      uint32   `json:"pid,omitempty"`
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	var req startRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}

	params := s.engine.CurrentParams()
	if req.Profile != "" && s.getCfg != nil {
		cfg := s.getCfg()
		key, prof, err := cfg.Lookup(req.Profile)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		params.Profile = key
		params.Host = prof.Host
		if prof.Port > 0 {
			params.Port = prof.Port
		}
		params.Name = prof.Name
		params.Password = prof.Password
		if prof.Volume != nil {
			params.Volume = *prof.Volume
		}
		if prof.BufferMS > 0 {
			params.BufferMS = prof.BufferMS
		}
		params.Source = capture.SourceConfig{
			Mode:   capture.NormalizeMode(prof.Mode),
			Device: prof.Device,
			App:    prof.App,
		}
	}

	if req.Host != "" {
		params.Host = req.Host
	}
	if req.Port > 0 {
		params.Port = req.Port
	}
	if req.Name != "" {
		params.Name = req.Name
	}
	if req.Password != "" {
		params.Password = req.Password
	}
	if req.Volume != nil {
		params.Volume = *req.Volume
	}
	if req.BufferMS > 0 {
		params.BufferMS = req.BufferMS
	}
	if req.Mode != "" {
		params.Source.Mode = capture.NormalizeMode(req.Mode)
	}
	if req.Device != "" {
		params.Source.Device = req.Device
		if req.Mode == "" {
			params.Source.Mode = capture.ModeDevice
		}
	}
	if req.App != "" || req.PID > 0 {
		params.Source.App = req.App
		params.Source.PID = req.PID
		if req.Mode == "" {
			params.Source.Mode = capture.ModeApp
		}
	}

	s.engine.Start(params)
	writeJSON(w, http.StatusAccepted, s.engine.Status())
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	s.engine.Stop()
	writeJSON(w, http.StatusOK, s.engine.Status())
}

func (s *Server) handleVolume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	var req struct {
		Volume *float64 `json:"volume"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Volume == nil {
		writeErr(w, http.StatusBadRequest, `expected JSON body {"volume": 0..100}`)
		return
	}
	if err := s.engine.SetVolume(*req.Volume); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.engine.Status())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
