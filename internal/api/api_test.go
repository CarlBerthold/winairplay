package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"winairplay/internal/config"
	"winairplay/internal/engine"
)

func TestAPIStatusProfilesAndVolume(t *testing.T) {
	eng := engine.New()
	vol := 85.0
	cfg := &config.Config{
		DefaultProfile: "wohnzimmer",
		Profiles: map[string]config.Profile{
			"wohnzimmer": {Name: "Wohnzimmer AirPort Express", Volume: &vol},
		},
	}
	srv := New("127.0.0.1:0", eng, func() *config.Config { return cfg })

	// GET /api/v1/status
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var snap engine.StatusSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("invalid status json: %v", err)
	}
	if snap.State != engine.StateStopped {
		t.Fatalf("expected stopped, got %q", snap.State)
	}

	// POST /api/v1/volume
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/volume", bytes.NewBufferString(`{"volume":65}`))
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on volume, got %d: %s", rec.Code, rec.Body.String())
	}
	if eng.Status().Volume != 65 {
		t.Fatalf("expected volume 65, got %v", eng.Status().Volume)
	}

	// GET /api/v1/profiles
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/profiles", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on profiles, got %d", rec.Code)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("wohnzimmer")) {
		t.Fatalf("expected profile 'wohnzimmer' in response: %s", rec.Body.String())
	}
}
