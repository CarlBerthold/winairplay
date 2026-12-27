package config

import (
	"path/filepath"
	"testing"
)

func TestSaveLoadAndLookup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	vol := 90.0
	orig := &Config{
		DefaultProfile: "wohnzimmer",
		Profiles: map[string]Profile{
			"wohnzimmer": {
				Name:     "Wohnzimmer AirPort Express",
				Port:     7000,
				Volume:   &vol,
				BufferMS: 1000,
			},
			"kueche": {
				Host: "192.168.1.51",
				Port: 5000,
			},
		},
	}

	if err := Save(path, orig); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.DefaultProfile != "wohnzimmer" {
		t.Fatalf("unexpected default_profile: %q", loaded.DefaultProfile)
	}

	key, prof, err := loaded.Lookup("Wohnzimmer")
	if err != nil {
		t.Fatalf("case-insensitive Lookup failed: %v", err)
	}
	if key != "wohnzimmer" || prof.Name != "Wohnzimmer AirPort Express" || prof.Volume == nil || *prof.Volume != 90.0 {
		t.Fatalf("unexpected profile: %+v", prof)
	}

	names := loaded.ProfileNames()
	if len(names) != 2 || names[0] != "kueche" || names[1] != "wohnzimmer" {
		t.Fatalf("unexpected ProfileNames: %v", names)
	}
}
