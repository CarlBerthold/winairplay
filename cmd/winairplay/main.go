package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"winairplay/internal/alac"
	"winairplay/internal/capture"
	"winairplay/internal/config"
	"winairplay/internal/discovery"
	"winairplay/internal/raop"
)

var (
	silencePacket  = make([]byte, alac.PCMPacketBytes)
	packetInterval = time.Duration(alac.FramesPerPacket) * time.Second / time.Duration(alac.SampleRate)
)

type options struct {
	list        bool
	initConfig  bool
	configPath  string
	profile     string
	host        string
	port        int
	name        string
	password    string
	volume      float64
	bufferMS    int
	scanTimeout float64
	noEncrypt   bool
	pubkeyPath  string
	noReconnect bool
	testConnect bool
	verbose     bool
}

func main() {
	var opts options
	flag.BoolVar(&opts.list, "list", false, "Sucht AirPlay-Empfänger im WLAN und zeigt sie an.")
	flag.BoolVar(&opts.initConfig, "init-config", false, "Sucht Geräte im WLAN und erzeugt eine fertige config.json.")
	flag.StringVar(&opts.configPath, "config", "", "Pfad zu einer eigenen config.json (Standard: neben winairplay.exe).")
	flag.StringVar(&opts.profile, "profile", "", "Wählt ein Profil aus config.json (z. B. wohnzimmer).")
	flag.StringVar(&opts.host, "host", "", "Direkte IP-Adresse der AirPort Express (überspringt mDNS-Suche).")
	flag.IntVar(&opts.port, "port", 7000, "AirPlay-Port bei --host (Standard: 7000; bei älterer Firmware 5000).")
	flag.StringVar(&opts.name, "name", "", "Wählt einen Empfänger anhand eines Teils seines Namens.")
	flag.StringVar(&opts.password, "password", "", "AirPlay-Passwort, falls auf der AirPort Express gesetzt.")
	flag.Float64Var(&opts.volume, "volume", 80, "Lautstärke 0..100 Prozent.")
	flag.IntVar(&opts.bufferMS, "buffer-ms", 1000, "Sync-Puffer in Millisekunden (Standard: 1000; für Video ggf. 400-500).")
	flag.Float64Var(&opts.scanTimeout, "scan-timeout", 3.0, "Dauer der mDNS-Suche in Sekunden.")
	flag.BoolVar(&opts.noEncrypt, "no-encrypt", false, "Sendet unverschlüsseltes ALAC (et=0), falls unterstützt.")
	flag.StringVar(&opts.pubkeyPath, "pubkey", "", "Pfad zu einer eigenen raop_pubkey.b64 Datei.")
	flag.BoolVar(&opts.noReconnect, "no-reconnect", false, "Bei Verbindungsabbruch beenden statt neu verbinden.")
	flag.BoolVar(&opts.testConnect, "test-connect", false, "Prüft nur Verbindung + AirPlay-Handshake und beendet sich danach.")
	flag.BoolVar(&opts.verbose, "v", false, "Zeigt alle 5 Sekunden Live-Diagnose (Pakete, Timing, Retransmits).")
	flag.Parse()

	visited := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	log.SetFlags(log.Ltime)

	if opts.list {
		fmt.Printf("Suche AirPlay-Empfänger (%.1fs)...\n", opts.scanTimeout)
		devs, err := discovery.Discover(time.Duration(opts.scanTimeout * float64(time.Second)))
		if err != nil {
			fmt.Fprintf(os.Stderr, "[Fehler] %v\n", err)
			os.Exit(1)
		}
		if len(devs) == 0 {
			fmt.Println("Keine AirPlay-Geräte gefunden.")
			os.Exit(1)
		}
		for i, d := range devs {
			fmt.Printf("  %d. %s\n", i+1, d.Display())
		}
		return
	}

	if opts.initConfig {
		if err := runInitConfig(opts); err != nil {
			fmt.Fprintf(os.Stderr, "[Fehler] %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := applyConfig(&opts, visited); err != nil {
		fmt.Fprintf(os.Stderr, "[Fehler] %v\n", err)
		os.Exit(1)
	}

	stopCh := make(chan os.Signal, 1)
	signal.Notify(stopCh, os.Interrupt, syscall.SIGTERM)

	stopping := false
	go func() {
		<-stopCh
		stopping = true
		fmt.Println("\nBeende Stream...")
	}()

	for !stopping {
		err := streamOnce(opts, stopCh, &stopping)
		if err == nil || stopping {
			return
		}
		fmt.Fprintf(os.Stderr, "[Fehler] %v\n", err)
		if opts.noReconnect {
			os.Exit(1)
		}
		fmt.Println("Neuer Verbindungsversuch in 5 Sekunden... (Strg+C zum Abbrechen)")
		select {
		case <-time.After(5 * time.Second):
		case <-stopCh:
			return
		}
	}
}

func runInitConfig(opts options) error {
	targetPath := opts.configPath
	if targetPath == "" {
		if exe, err := os.Executable(); err == nil {
			targetPath = filepath.Join(filepath.Dir(exe), config.DefaultFileName)
		} else {
			targetPath = config.DefaultFileName
		}
	}

	fmt.Printf("Suche AirPlay-Empfänger für %s (%.1fs)...\n", targetPath, opts.scanTimeout)
	devs, err := discovery.Discover(time.Duration(opts.scanTimeout * float64(time.Second)))
	if err != nil {
		return err
	}

	vol := opts.volume
	cfg := &config.Config{
		Profiles: make(map[string]config.Profile),
	}

	if len(devs) == 0 {
		cfg.DefaultProfile = "wohnzimmer"
		cfg.Profiles["wohnzimmer"] = config.Profile{
			Name:     "AirPort Express",
			Port:     7000,
			Volume:   &vol,
			BufferMS: opts.bufferMS,
		}
		fmt.Println("Hinweis: Keine Geräte gefunden — Beispiel-Profil 'wohnzimmer' wird angelegt.")
	} else {
		for i, d := range devs {
			key := slugifyProfileKey(d.Name, i+1)
			if _, exists := cfg.Profiles[key]; exists {
				key = fmt.Sprintf("%s_%d", key, i+1)
			}
			if i == 0 {
				cfg.DefaultProfile = key
			}
			cfg.Profiles[key] = config.Profile{
				Name:     d.Name,
				Host:     d.Host,
				Port:     d.Port,
				Volume:   &vol,
				BufferMS: opts.bufferMS,
			}
		}
	}

	if err := config.Save(targetPath, cfg); err != nil {
		return err
	}
	fmt.Printf("OK! Gespeichert unter: %s (Standard-Profil: %s)\n", targetPath, cfg.DefaultProfile)
	return nil
}

func slugifyProfileKey(name string, idx int) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == 'ä':
			b.WriteString("ae")
		case r == 'ö':
			b.WriteString("oe")
		case r == 'ü':
			b.WriteString("ue")
		case r == 'ß':
			b.WriteString("ss")
		case r == ' ' || r == '-' || r == '_':
			if b.Len() > 0 && b.String()[b.Len()-1] != '_' {
				b.WriteByte('_')
			}
		}
	}
	res := strings.Trim(b.String(), "_")
	if res == "" {
		return fmt.Sprintf("geraet_%d", idx)
	}
	return res
}

func applyConfig(opts *options, visited map[string]bool) error {
	cfgPath, exists := config.FindPath(opts.configPath)
	if !exists {
		if opts.configPath != "" {
			return fmt.Errorf("Konfigurationsdatei nicht gefunden: %s", opts.configPath)
		}
		if opts.profile != "" {
			return fmt.Errorf("Profil %q angefordert, aber keine config.json gefunden (erstelle eine mit --init-config)", opts.profile)
		}
		return nil
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if len(cfg.Profiles) == 0 {
		return nil
	}

	// If user explicitly passed --host or --name without --profile, skip profile prompt.
	if opts.profile == "" && (visited["host"] || visited["name"]) {
		return nil
	}

	selectedKey := opts.profile
	if selectedKey == "" {
		if cfg.DefaultProfile != "" {
			selectedKey = cfg.DefaultProfile
		} else if names := cfg.ProfileNames(); len(names) == 1 {
			selectedKey = names[0]
		} else {
			selectedKey = promptProfileChoice(cfg)
		}
	}

	key, prof, err := cfg.Lookup(selectedKey)
	if err != nil {
		return err
	}
	fmt.Printf("Profil aktiv: %s (aus %s)\n", key, filepath.Base(cfgPath))

	// Apply profile values only where CLI flags were NOT explicitly provided.
	if !visited["host"] && prof.Host != "" {
		opts.host = prof.Host
	}
	if !visited["port"] && prof.Port > 0 {
		opts.port = prof.Port
	}
	if !visited["name"] && prof.Name != "" {
		opts.name = prof.Name
	}
	if !visited["password"] && prof.Password != "" {
		opts.password = prof.Password
	}
	if !visited["volume"] && prof.Volume != nil {
		opts.volume = *prof.Volume
	}
	if !visited["buffer-ms"] && prof.BufferMS > 0 {
		opts.bufferMS = prof.BufferMS
	}
	return nil
}

func promptProfileChoice(cfg *config.Config) string {
	names := cfg.ProfileNames()
	fmt.Println("Welchen Lautsprecher möchtest du nutzen?")
	for i, k := range names {
		p := cfg.Profiles[k]
		label := p.Name
		if label == "" {
			label = p.Host
		}
		if p.Host != "" && p.Name != "" {
			label = fmt.Sprintf("%s (%s)", p.Name, p.Host)
		}
		fmt.Printf("  %d. %s — %s\n", i+1, k, label)
	}
	fmt.Printf("Nummer eingeben [1-%d, Enter = 1]: ", len(names))
	reader := bufio.NewReader(os.Stdin)
	line, _ := reader.ReadString('\n')
	line = strings.TrimSpace(line)
	if idx, err := strconv.Atoi(line); err == nil && idx >= 1 && idx <= len(names) {
		return names[idx-1]
	}
	return names[0]
}

func pickDevice(devices []discovery.Device, nameFilter string) *discovery.Device {
	if len(devices) == 0 {
		return nil
	}
	if nameFilter != "" {
		needle := strings.ToLower(nameFilter)
		for i := range devices {
			if strings.Contains(strings.ToLower(devices[i].Name), needle) || strings.Contains(devices[i].Host, needle) {
				return &devices[i]
			}
		}
		return nil
	}
	if len(devices) == 1 {
		return &devices[0]
	}
	// Multiple speakers found without filter: offer a simple numbered choice.
	fmt.Println("Mehrere AirPlay-Geräte gefunden:")
	for i, d := range devices {
		fmt.Printf("  %d. %s\n", i+1, d.Display())
	}
	fmt.Printf("Nummer wählen [1-%d, Enter = 1]: ", len(devices))
	reader := bufio.NewReader(os.Stdin)
	line, _ := reader.ReadString('\n')
	line = strings.TrimSpace(line)
	if idx, err := strconv.Atoi(line); err == nil && idx >= 1 && idx <= len(devices) {
		return &devices[idx-1]
	}
	return &devices[0]
}

func streamOnce(opts options, _ <-chan os.Signal, stopping *bool) error {
	var target discovery.Device
	if opts.host != "" {
		label := opts.name
		if label == "" {
			label = opts.host
		}
		target = discovery.Device{Name: label, Host: opts.host, Port: opts.port}
	} else {
		fmt.Printf("Suche AirPort Express im WLAN (%.1fs)...\n", opts.scanTimeout)
		devs, err := discovery.Discover(time.Duration(opts.scanTimeout * float64(time.Second)))
		if err != nil {
			return err
		}
		picked := pickDevice(devs, opts.name)
		if picked == nil {
			if opts.name != "" {
				return fmt.Errorf("kein AirPlay-Gerät mit %q gefunden", opts.name)
			}
			return errors.New("keine AirPort Express gefunden. Prüfe WLAN, Windows-Firewall ('Privat') oder nutze --host <IP>")
		}
		target = *picked
	}

	latencyFrames := uint32(float64(alac.SampleRate) * (float64(opts.bufferMS) / 1000.0))
	if latencyFrames < alac.FramesPerPacket {
		latencyFrames = alac.FramesPerPacket
	}

	fmt.Printf("Verbinde mit %s ...\n", target.Display())
	client, err := raop.New(raop.Config{
		Host:          target.Host,
		Port:          target.Port,
		Password:      opts.password,
		Volume:        opts.volume,
		LatencyFrames: latencyFrames,
		Encrypt:       !opts.noEncrypt,
		PubKeyPath:    opts.pubkeyPath,
	})
	if err != nil {
		return err
	}
	if err := client.Connect(); err != nil {
		client.Close()
		return err
	}
	defer client.Close()

	if opts.testConnect {
		fmt.Printf("Verbindung erfolgreich -> %s!\n", target.Display())
		return nil
	}

	lb, err := capture.Start()
	if err != nil {
		return err
	}
	defer lb.Stop()

	fmt.Printf("Streaming aktiv -> %s | Quelle: %s | Lautstärke: %.0f%% | Puffer: %d ms\n",
		target.Name, lb.DeviceName, opts.volume, opts.bufferMS)
	fmt.Println("Beenden mit Strg+C (oder Fenster schließen).")

	// WASAPI itself is hardware-clocked at exact 44.1 kHz (via the continuous-phase
	// resampler), so when audio is active we transmit each 352-frame chunk as soon
	// as it arrives without fighting a second OS ticker (avoiding spurious silence
	// gaps). Only when Windows plays no audio at all (>35 ms idle) do we feed timed
	// silence packets to keep the AirPlay session alive smoothly.
	idle := false
	lastStat := time.Now()
	var prevPkts uint64
	for !*stopping {
		if opts.verbose && time.Since(lastStat) >= 5*time.Second {
			pkts, timing, retr := client.Stats()
			pps := float64(pkts-prevPkts) / time.Since(lastStat).Seconds()
			fmt.Printf("[Stats] %.1f pkt/s (Soll 125.3) | Timing-Antworten: %d | Retransmits: %d\n", pps, timing, retr)
			prevPkts = pkts
			lastStat = time.Now()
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
	return nil
}
