package main

import (
	"bufio"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"winairplay/internal/api"
	"winairplay/internal/capture"
	"winairplay/internal/config"
	"winairplay/internal/discovery"
	"winairplay/internal/engine"
	"winairplay/internal/raop"
)

import "winairplay/internal/tray"

type options struct {
	list        bool
	listSources bool
	initConfig  bool
	cliMode     bool
	apiListen   string
	configPath  string
	profile     string
	host        string
	port        int
	name        string
	password    string
	volume      float64
	bufferMS    int
	mode        string
	device      string
	app         string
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
	flag.BoolVar(&opts.listSources, "list-sources", false, "Zeigt verfügbare Audio-Ausgabegeräte und laufende Anwendungen an.")
	flag.BoolVar(&opts.initConfig, "init-config", false, "Sucht Geräte im WLAN und erzeugt eine fertige config.json.")
	flag.BoolVar(&opts.cliMode, "cli", false, "Läuft im reinen Terminal-Modus (ohne Windows-Tray-Icon).")
	flag.StringVar(&opts.apiListen, "api", "", "Aktiviert die JSON-REST-API (z. B. 127.0.0.1:8765 oder 0.0.0.0:8765).")
	flag.StringVar(&opts.configPath, "config", "", "Pfad zu einer eigenen config.json (Standard: neben winairplay.exe).")
	flag.StringVar(&opts.profile, "profile", "", "Wählt ein Profil aus config.json (z. B. wohnzimmer).")
	flag.StringVar(&opts.host, "host", "", "Direkte IP-Adresse des AirPlay-Empfängers (überspringt mDNS-Suche).")
	flag.IntVar(&opts.port, "port", 7000, "AirPlay-Port bei --host (Standard: 7000; bei älterer Firmware 5000).")
	flag.StringVar(&opts.name, "name", "", "Wählt einen Empfänger anhand eines Teils seines Namens.")
	flag.StringVar(&opts.password, "password", "", "AirPlay-Passwort, falls auf dem Gerät gesetzt.")
	flag.Float64Var(&opts.volume, "volume", 80, "Lautstärke 0..100 Prozent.")
	flag.IntVar(&opts.bufferMS, "buffer-ms", 1000, "Sync-Puffer in Millisekunden (Standard: 1000; für Video ggf. 300-500).")
	flag.StringVar(&opts.mode, "mode", capture.ModeAll, "Ton-Quelle: all (alles) | device (Ausgabegerät) | app (Anwendung).")
	flag.StringVar(&opts.device, "device", "", "Name/ID des Ausgabegeräts bei --mode device.")
	flag.StringVar(&opts.app, "app", "", "Prozessname, Fenstertitel oder ID bei --mode app (z. B. spotify.exe).")
	flag.Float64Var(&opts.scanTimeout, "scan-timeout", 3.0, "Dauer der mDNS-Suche in Sekunden.")
	flag.BoolVar(&opts.noEncrypt, "no-encrypt", false, "Sendet unverschlüsseltes ALAC (et=0), falls unterstützt.")
	flag.StringVar(&opts.pubkeyPath, "pubkey", "", "Pfad zu einer eigenen raop_pubkey.b64 Datei.")
	flag.BoolVar(&opts.noReconnect, "no-reconnect", false, "Bei Verbindungsabbruch beenden statt neu verbinden.")
	flag.BoolVar(&opts.testConnect, "test-connect", false, "Prüft nur Verbindung + AirPlay-Handshake und beendet sich danach.")
	flag.BoolVar(&opts.verbose, "v", false, "Zeigt alle 5 Sekunden Live-Diagnose (im Terminal-Modus).")
	flag.Parse()

	visited := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	log.SetFlags(log.Ltime)

	// One-shot helper commands (always run in console).
	if opts.list {
		runList(opts)
		return
	}
	if opts.listSources {
		runListSources()
		return
	}
	if opts.initConfig {
		if err := runInitConfig(opts); err != nil {
			fmt.Fprintf(os.Stderr, "[Fehler] %v\n", err)
			os.Exit(1)
		}
		return
	}

	// If --verbose or --test-connect was passed on Windows, stay in CLI mode so output is visible.
	if opts.verbose || opts.testConnect {
		opts.cliMode = true
	}

	cfgPath, cfgExists := config.FindPath(opts.configPath)
	loadCfg := func() *config.Config {
		p, ok := config.FindPath(opts.configPath)
		if !ok {
			return nil
		}
		c, err := config.Load(p)
		if err != nil {
			return nil
		}
		return c
	}

	var initialCfg *config.Config
	if cfgExists {
		c, err := config.Load(cfgPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[Fehler] %v\n", err)
			os.Exit(1)
		}
		initialCfg = c
	} else if opts.configPath != "" {
		fmt.Fprintf(os.Stderr, "[Fehler] Konfigurationsdatei nicht gefunden: %s\n", opts.configPath)
		os.Exit(1)
	}

	if !visited["api"] && initialCfg != nil && initialCfg.APIListen != "" {
		opts.apiListen = initialCfg.APIListen
	}

	params, err := buildInitialParams(&opts, initialCfg, visited, opts.cliMode || runtime.GOOS != "windows")
	if err != nil {
		fmt.Fprintf(os.Stderr, "[Fehler] %v\n", err)
		os.Exit(1)
	}

	if opts.testConnect {
		if err := runTestConnect(params); err != nil {
			fmt.Fprintf(os.Stderr, "[Fehler] %v\n", err)
			os.Exit(1)
		}
		return
	}

	eng := engine.New()

	// Optional REST API v1 for Smart Home & Open-Source integrations.
	var apiSrv *api.Server
	boundAPIAddr := ""
	if opts.apiListen != "" {
		apiSrv = api.New(opts.apiListen, eng, loadCfg)
		addr, err := apiSrv.Start()
		if err != nil {
			fmt.Fprintf(os.Stderr, "[Fehler] REST-API konnte nicht gestartet werden (%s): %v\n", opts.apiListen, err)
			os.Exit(1)
		}
		boundAPIAddr = addr
		defer apiSrv.Close()
		log.Printf("[INFO] REST-API v1 aktiv: http://%s/api/v1/status", boundAPIAddr)
	}

	autoConnect := true
	if initialCfg != nil && initialCfg.AutoConnect != nil {
		autoConnect = *initialCfg.AutoConnect
	}

	// Start streaming immediately unless disabled in config.json.
	if autoConnect {
		eng.Start(params)
	}

	// Windows Tray Mode (default on Windows unless --cli was passed).
	if runtime.GOOS == "windows" && !opts.cliMode {
		err := tray.Run(tray.Options{
			Engine:      eng,
			GetConfig:   loadCfg,
			ConfigPath:  cfgPath,
			APIAddr:     boundAPIAddr,
			HideConsole: true,
		})
		eng.Stop()
		if err != nil {
			fmt.Fprintf(os.Stderr, "[Fehler] Tray-Fehler: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// CLI / Linux / Headless Mode.
	runCLIWaitLoop(eng, opts.verbose, boundAPIAddr)
}

func runCLIWaitLoop(eng *engine.Engine, verbose bool, apiAddr string) {
	if apiAddr != "" {
		fmt.Printf("REST-API v1 aktiv: http://%s/api/v1/status\n", apiAddr)
	}
	fmt.Println("Beenden mit Strg+C.")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	var statTicker *time.Ticker
	var statCh <-chan time.Time
	var prevPkts uint64
	lastStat := time.Now()
	if verbose {
		statTicker = time.NewTicker(5 * time.Second)
		defer statTicker.Stop()
		statCh = statTicker.C
	}

	for {
		select {
		case <-sigCh:
			fmt.Println("\nBeende Stream...")
			eng.Stop()
			return
		case <-statCh:
			snap := eng.Status()
			if snap.State == engine.StateStreaming {
				elapsed := time.Since(lastStat).Seconds()
				if elapsed > 0 {
					pps := float64(snap.PacketsSent-prevPkts) / elapsed
					fmt.Printf("[Stats] %.1f pkt/s (Soll 125.3) | Timing-Antworten: %d | Retransmits: %d | Quelle: %s\n",
						pps, snap.TimingReplies, snap.Retransmits, snap.SourceLabel)
				}
				prevPkts = snap.PacketsSent
			} else {
				fmt.Printf("[Stats] Status: %s %s\n", snap.State, snap.LastError)
			}
			lastStat = time.Now()
		}
	}
}

func runList(opts options) {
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
}

func runListSources() {
	fmt.Println("=== Audio-Ausgabegeräte (--mode device --device \"...\") ===")
	devs, err := capture.ListOutputDevices()
	if err != nil {
		fmt.Printf("  [Hinweis] %v\n", err)
	} else if len(devs) == 0 {
		fmt.Println("  (keine gefunden)")
	} else {
		for i, d := range devs {
			def := ""
			if d.IsDefault {
				def = " [Standard]"
			}
			fmt.Printf("  %d. %s%s\n", i+1, d.Name, def)
		}
	}

	fmt.Println("\n=== Laufende Anwendungen (--mode app --app \"...\") ===")
	apps, err := capture.ListApps()
	if err != nil {
		fmt.Printf("  [Hinweis] %v\n", err)
	} else if len(apps) == 0 {
		fmt.Println("  (keine gefunden)")
	} else {
		for i, a := range apps {
			fmt.Printf("  %d. %s  (app=%s, id=%s)\n", i+1, a.Label, a.ProcessName, a.ID)
		}
	}
}

func runTestConnect(p engine.Params) error {
	target := discovery.Device{Name: p.Name, Host: p.Host, Port: p.Port}
	if target.Host == "" {
		fmt.Printf("Suche AirPlay-Empfänger im WLAN (%.1fs)...\n", p.ScanTimeout.Seconds())
		devs, err := discovery.Discover(p.ScanTimeout)
		if err != nil {
			return err
		}
		if len(devs) == 0 {
			return fmt.Errorf("keine AirPlay-Geräte gefunden")
		}
		target = devs[0]
		if p.Name != "" {
			needle := strings.ToLower(p.Name)
			found := false
			for _, d := range devs {
				if strings.Contains(strings.ToLower(d.Name), needle) || strings.Contains(d.Host, needle) {
					target = d
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("kein AirPlay-Gerät mit %q gefunden", p.Name)
			}
		}
	} else if target.Name == "" {
		target.Name = target.Host
	}

	fmt.Printf("Verbinde mit %s ...\n", target.Display())
	cli, err := raop.New(raop.Config{
		Host:       target.Host,
		Port:       target.Port,
		Password:   p.Password,
		Volume:     p.Volume,
		Encrypt:    !p.NoEncrypt,
		PubKeyPath: p.PubKeyPath,
	})
	if err != nil {
		return err
	}
	defer cli.Close()
	if err := cli.Connect(); err != nil {
		return err
	}
	fmt.Printf("Verbindung erfolgreich -> %s!\n", target.Display())
	return nil
}

func buildInitialParams(opts *options, cfg *config.Config, visited map[string]bool, allowPrompt bool) (engine.Params, error) {
	if opts.profile != "" && cfg == nil {
		return engine.Params{}, fmt.Errorf("Profil %q angefordert, aber keine config.json gefunden", opts.profile)
	}

	selectedKey := opts.profile
	if cfg != nil && len(cfg.Profiles) > 0 && selectedKey == "" && !visited["host"] && !visited["name"] {
		if cfg.DefaultProfile != "" {
			selectedKey = cfg.DefaultProfile
		} else if names := cfg.ProfileNames(); len(names) == 1 {
			selectedKey = names[0]
		} else if allowPrompt {
			selectedKey = promptProfileChoice(cfg)
		} else if names := cfg.ProfileNames(); len(names) > 0 {
			selectedKey = names[0]
		}
	}

	if selectedKey != "" && cfg != nil {
		key, prof, err := cfg.Lookup(selectedKey)
		if err != nil {
			return engine.Params{}, err
		}
		opts.profile = key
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
		if !visited["mode"] && prof.Mode != "" {
			opts.mode = prof.Mode
		}
		if !visited["device"] && prof.Device != "" {
			opts.device = prof.Device
		}
		if !visited["app"] && prof.App != "" {
			opts.app = prof.App
		}
		fmt.Printf("Profil aktiv: %s\n", key)
	}

	mode := capture.NormalizeMode(opts.mode)
	if !visited["mode"] {
		if opts.app != "" {
			mode = capture.ModeApp
		} else if opts.device != "" {
			mode = capture.ModeDevice
		}
	}

	return engine.Params{
		Profile:     opts.profile,
		Host:        opts.host,
		Port:        opts.port,
		Name:        opts.name,
		Password:    opts.password,
		Volume:      opts.volume,
		BufferMS:    opts.bufferMS,
		ScanTimeout: time.Duration(opts.scanTimeout * float64(time.Second)),
		NoEncrypt:   opts.noEncrypt,
		PubKeyPath:  opts.pubkeyPath,
		NoReconnect: opts.noReconnect,
		Source: capture.SourceConfig{
			Mode:   mode,
			Device: opts.device,
			App:    opts.app,
		},
	}, nil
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
		APIListen: "127.0.0.1:8765",
		Profiles:  make(map[string]config.Profile),
	}

	if len(devs) == 0 {
		cfg.DefaultProfile = "wohnzimmer"
		cfg.Profiles["wohnzimmer"] = config.Profile{
			Name:     "Wohnzimmer AirPort Express",
			Port:     7000,
			Volume:   &vol,
			BufferMS: opts.bufferMS,
			Mode:     capture.ModeAll,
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
				Mode:     capture.ModeAll,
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
