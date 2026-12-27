//go:build !windows

package tray

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"winairplay/internal/config"
	"winairplay/internal/engine"
)

// Options configures the non-Windows (Linux/headless) runner.
type Options struct {
	Engine      *engine.Engine
	GetConfig   func() *config.Config
	ConfigPath  string
	APIAddr     string
	HideConsole bool
}

// Run blocks on OS signals in headless/terminal mode on Linux and other non-Windows OSes.
func Run(opts Options) error {
	if opts.APIAddr != "" {
		fmt.Printf("REST-API aktiv: http://%s/api/v1/status\n", opts.APIAddr)
	}
	fmt.Println("Läuft im Hintergrund-/Terminal-Modus. Beenden mit Strg+C.")
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh
	fmt.Println("\nBeende Stream...")
	opts.Engine.Stop()
	return nil
}
