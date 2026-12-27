//go:build windows

// Package tray implements a native zero-CGO Windows System Tray icon and dynamic
// right-click/left-click popup menu for controlling WinAirPlay without a terminal.
package tray

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"winairplay/internal/capture"
	"winairplay/internal/config"
	"winairplay/internal/discovery"
	"winairplay/internal/engine"
)

const (
	wmDestroy     = 0x0002
	wmCommand     = 0x0111
	wmUser        = 0x0400
	wmTrayIcon    = wmUser + 1
	wmUpdateIcon  = wmUser + 2
	wmLButtonUp   = 0x0202
	wmLButtonDbl  = 0x0203
	wmRButtonUp   = 0x0205
	wmContextMenu = 0x007B

	nimAdd    = 0x00000000
	nimModify = 0x00000001
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString    = 0x00000000
	mfGrayed    = 0x00000001
	mfDisabled  = 0x00000002
	mfChecked   = 0x00000008
	mfPopup     = 0x00000010
	mfSeparator = 0x00000800

	tpmRightButton = 0x0002
	tpmBottomAlign = 0x0020
	tpmReturnCmd   = 0x0100

	swHide       = 0
	swShowNormal = 1

	// Menu command IDs
	cmdToggleStart = 1001
	cmdScanDevices = 1002
	cmdModeAll     = 1003
	cmdOpenConfig  = 1004
	cmdQuit        = 1005

	cmdVolBase     = 1100
	cmdBufBase     = 1200
	cmdProfileBase = 2000
	cmdDiscBase    = 3000
	cmdDevBase     = 4000
	cmdAppBase     = 5000
)

var (
	user32                  = syscall.NewLazyDLL("user32.dll")
	shell32                 = syscall.NewLazyDLL("shell32.dll")
	kernel32                = syscall.NewLazyDLL("kernel32.dll")
	procRegisterClassExW    = user32.NewProc("RegisterClassExW")
	procCreateWindowExW     = user32.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procPostQuitMessage     = user32.NewProc("PostQuitMessage")
	procPostMessageW        = user32.NewProc("PostMessageW")
	procDestroyWindow       = user32.NewProc("DestroyWindow")
	procCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	procDestroyMenu         = user32.NewProc("DestroyMenu")
	procAppendMenuW         = user32.NewProc("AppendMenuW")
	procTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procCreateIconFromResEx = user32.NewProc("CreateIconFromResourceEx")
	procDestroyIcon         = user32.NewProc("DestroyIcon")
	procShowWindow          = user32.NewProc("ShowWindow")
	procShellNotifyIconW    = shell32.NewProc("Shell_NotifyIconW")
	procShellExecuteW       = shell32.NewProc("ShellExecuteW")
	procGetModuleHandleW    = kernel32.NewProc("GetModuleHandleW")
	procGetConsoleWindow    = kernel32.NewProc("GetConsoleWindow")
)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type point struct {
	x, y int32
}

type msg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}

type notifyIconDataW struct {
	cbSize           uint32
	hwnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

// Options configures the tray controller.
type Options struct {
	Engine      *engine.Engine
	GetConfig   func() *config.Config
	ConfigPath  string
	APIAddr     string
	HideConsole bool
}

type controller struct {
	opts       Options
	hwnd       uintptr
	iconIdle   uintptr
	iconActive uintptr

	mu          sync.Mutex
	discovered  []discovery.Device
	lastDevices []capture.AudioDevice
	lastApps    []capture.AudioApp
	lastProfs   []string
}

var activeCtrl *controller

// Run launches the native Windows System Tray icon and blocks until the user exits.
func Run(opts Options) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if opts.HideConsole {
		if consoleWnd, _, _ := procGetConsoleWindow.Call(); consoleWnd != 0 {
			procShowWindow.Call(consoleWnd, swHide)
		}
	}

	ctrl := &controller{opts: opts}
	activeCtrl = ctrl

	ctrl.iconIdle = createIconHandle(buildAirPlayIconDIB(false))
	ctrl.iconActive = createIconHandle(buildAirPlayIconDIB(true))
	defer func() {
		if ctrl.iconIdle != 0 {
			procDestroyIcon.Call(ctrl.iconIdle)
		}
		if ctrl.iconActive != 0 {
			procDestroyIcon.Call(ctrl.iconActive)
		}
	}()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("WinAirPlayTrayClass")
	wndTitle, _ := syscall.UTF16PtrFromString("WinAirPlay")

	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		lpfnWndProc:   syscall.NewCallback(trayWndProc),
		hInstance:     hInst,
		lpszClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, err := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(wndTitle)),
		0, 0, 0, 0, 0, 0, 0, hInst, 0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowExW fehlgeschlagen: %v", err)
	}
	ctrl.hwnd = hwnd

	ctrl.addTrayIcon()
	defer ctrl.removeTrayIcon()

	opts.Engine.OnChange(func(_ engine.StatusSnapshot) {
		procPostMessageW.Call(ctrl.hwnd, wmUpdateIcon, 0, 0)
	})

	// Background initial discovery so the "Raum / Gerät" menu already lists LAN speakers.
	go ctrl.scanDevicesAsync()

	var m msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}

func trayWndProc(hwnd uintptr, umsg uint32, wParam, lParam uintptr) uintptr {
	ctrl := activeCtrl
	switch umsg {
	case wmTrayIcon:
		switch uint32(lParam) {
		case wmRButtonUp, wmLButtonUp, wmContextMenu:
			if ctrl != nil {
				ctrl.showMenu()
			}
		case wmLButtonDbl:
			if ctrl != nil {
				ctrl.toggleStartStop()
			}
		}
		return 0
	case wmUpdateIcon:
		if ctrl != nil {
			ctrl.updateTrayIcon()
		}
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(umsg), wParam, lParam)
	return r
}

func (c *controller) addTrayIcon() {
	nid := c.buildNID()
	procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
}

func (c *controller) updateTrayIcon() {
	nid := c.buildNID()
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func (c *controller) removeTrayIcon() {
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hwnd = c.hwnd
	nid.uID = 1
	procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
}

func (c *controller) buildNID() notifyIconDataW {
	snap := c.opts.Engine.Status()
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hwnd = c.hwnd
	nid.uID = 1
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmTrayIcon

	tip := "WinAirPlay — Gestoppt"
	nid.hIcon = c.iconIdle
	switch snap.State {
	case engine.StateStreaming:
		nid.hIcon = c.iconActive
		tip = fmt.Sprintf("WinAirPlay — Aktiv: %s (%.0f%%)", snap.TargetName, snap.Volume)
	case engine.StateConnecting:
		tip = fmt.Sprintf("WinAirPlay — Verbinde: %s...", snap.TargetName)
	case engine.StateError:
		tip = "WinAirPlay — Fehler (klicken für Details)"
	}
	copyUTF16(nid.szTip[:], tip)
	return nid
}

func (c *controller) showMenu() {
	snap := c.opts.Engine.Status()
	cfg := c.opts.GetConfig()
	devices, _ := capture.ListOutputDevices()
	apps, _ := capture.ListApps()

	c.mu.Lock()
	c.lastDevices = devices
	c.lastApps = apps
	if cfg != nil {
		c.lastProfs = cfg.ProfileNames()
	} else {
		c.lastProfs = nil
	}
	discovered := append([]discovery.Device{}, c.discovered...)
	profs := append([]string{}, c.lastProfs...)
	c.mu.Unlock()

	hMenu, _, _ := procCreatePopupMenu.Call()
	defer procDestroyMenu.Call(hMenu)

	// 1. Status Header
	statusText := "○ Gestoppt"
	switch snap.State {
	case engine.StateStreaming:
		statusText = fmt.Sprintf("● Aktiv: %s", snap.TargetName)
	case engine.StateConnecting:
		statusText = fmt.Sprintf("◌ Verbinde: %s...", snap.TargetName)
	case engine.StateError:
		errShort := snap.LastError
		if len(errShort) > 45 {
			errShort = errShort[:42] + "..."
		}
		statusText = "⚠ " + errShort
	}
	appendItem(hMenu, mfString|mfGrayed|mfDisabled, 0, statusText)
	if snap.SourceLabel != "" && snap.State == engine.StateStreaming {
		appendItem(hMenu, mfString|mfGrayed|mfDisabled, 0, "  Quelle: "+snap.SourceLabel)
	}
	if c.opts.APIAddr != "" {
		appendItem(hMenu, mfString|mfGrayed|mfDisabled, 0, "  API: http://"+c.opts.APIAddr)
	}
	appendSep(hMenu)

	// 2. Start / Stop
	if snap.State == engine.StateStreaming || snap.State == engine.StateConnecting {
		appendItem(hMenu, mfString, cmdToggleStart, "⏹ Stoppen")
	} else {
		appendItem(hMenu, mfString, cmdToggleStart, "▶ Starten")
	}

	// 3. Raum / AirPlay-Gerät Submenu
	hRoomMenu, _, _ := procCreatePopupMenu.Call()
	for i, key := range profs {
		p := cfg.Profiles[key]
		label := key
		if p.Name != "" {
			label = fmt.Sprintf("%s (%s)", key, p.Name)
		}
		flags := uint32(mfString)
		if snap.Profile == key {
			flags |= mfChecked
		}
		appendItem(hRoomMenu, flags, uintptr(cmdProfileBase+i), label)
	}
	if len(profs) > 0 && len(discovered) > 0 {
		appendSep(hRoomMenu)
	}
	for i, d := range discovered {
		flags := uint32(mfString)
		if snap.TargetHost == d.Host && snap.TargetPort == d.Port && snap.Profile == "" {
			flags |= mfChecked
		}
		appendItem(hRoomMenu, flags, uintptr(cmdDiscBase+i), d.Display())
	}
	if len(profs) > 0 || len(discovered) > 0 {
		appendSep(hRoomMenu)
	}
	appendItem(hRoomMenu, mfString, cmdScanDevices, "🔍 Im WLAN suchen...")
	appendSubMenu(hMenu, hRoomMenu, "Raum / Lautsprecher")

	// 4. Ton-Quelle Submenu (Alles | Ausgabegerät | Anwendung)
	hSrcMenu, _, _ := procCreatePopupMenu.Call()
	allFlags := uint32(mfString)
	if snap.Source.Mode == capture.ModeAll || snap.Source.Mode == "" {
		allFlags |= mfChecked
	}
	appendItem(hSrcMenu, allFlags, cmdModeAll, "Alles (gesamter PC-Ton)")

	hDevMenu, _, _ := procCreatePopupMenu.Call()
	if len(devices) == 0 {
		appendItem(hDevMenu, mfString|mfGrayed|mfDisabled, 0, "(keine Geräte gefunden)")
	}
	for i, dev := range devices {
		flags := uint32(mfString)
		if snap.Source.Mode == capture.ModeDevice && (snap.Source.Device == dev.ID || snap.Source.Device == dev.Name) {
			flags |= mfChecked
		}
		label := dev.Name
		if dev.IsDefault {
			label += " (Standard)"
		}
		appendItem(hDevMenu, flags, uintptr(cmdDevBase+i), label)
	}
	appendSubMenu(hSrcMenu, hDevMenu, "Ausgabegerät")

	hAppMenu, _, _ := procCreatePopupMenu.Call()
	if len(apps) == 0 {
		appendItem(hAppMenu, mfString|mfGrayed|mfDisabled, 0, "(keine laufenden Apps)")
	}
	for i, app := range apps {
		flags := uint32(mfString)
		if snap.Source.Mode == capture.ModeApp && (snap.Source.PID == app.PID || snap.Source.App == app.ProcessName) {
			flags |= mfChecked
		}
		appendItem(hAppMenu, flags, uintptr(cmdAppBase+i), app.Label)
	}
	appendSubMenu(hSrcMenu, hAppMenu, "Nur eine Anwendung")
	appendSubMenu(hMenu, hSrcMenu, "Ton-Quelle")

	// 5. Lautstärke Submenu
	hVolMenu, _, _ := procCreatePopupMenu.Call()
	vols := []int{100, 80, 60, 40, 20, 0}
	for i, v := range vols {
		flags := uint32(mfString)
		if int(snap.Volume+0.5) == v {
			flags |= mfChecked
		}
		lbl := fmt.Sprintf("%d%%", v)
		if v == 0 {
			lbl = "Stumm (0%)"
		}
		appendItem(hVolMenu, flags, uintptr(cmdVolBase+i), lbl)
	}
	appendSubMenu(hMenu, hVolMenu, fmt.Sprintf("Lautstärke (%.0f%%)", snap.Volume))

	// 6. Modus (Buffer) Submenu
	hBufMenu, _, _ := procCreatePopupMenu.Call()
	bufs := []struct {
		ms    int
		label string
	}{
		{1000, "Musik — extra stabil (1000 ms)"},
		{500, "Ausgewogen (500 ms)"},
		{300, "Video — geringe Latenz (300 ms)"},
	}
	for i, b := range bufs {
		flags := uint32(mfString)
		if snap.BufferMS == b.ms {
			flags |= mfChecked
		}
		appendItem(hBufMenu, flags, uintptr(cmdBufBase+i), b.label)
	}
	appendSubMenu(hMenu, hBufMenu, "Modus / Latenz")

	appendSep(hMenu)
	appendItem(hMenu, mfString, cmdOpenConfig, "config.json öffnen")
	appendItem(hMenu, mfString, cmdQuit, "Beenden")

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(c.hwnd)
	cmd, _, _ := procTrackPopupMenu.Call(
		hMenu,
		tpmRightButton|tpmBottomAlign|tpmReturnCmd,
		uintptr(pt.x),
		uintptr(pt.y),
		0,
		c.hwnd,
		0,
	)
	if cmd != 0 {
		c.handleCommand(int(cmd), vols, []int{1000, 500, 300})
	}
}

func (c *controller) handleCommand(cmd int, vols []int, bufs []int) {
	switch {
	case cmd == cmdToggleStart:
		c.toggleStartStop()

	case cmd == cmdScanDevices:
		go c.scanDevicesAsync()

	case cmd == cmdModeAll:
		p := c.opts.Engine.CurrentParams()
		p.Source = capture.SourceConfig{Mode: capture.ModeAll}
		c.opts.Engine.Start(p)

	case cmd == cmdOpenConfig:
		c.openConfigFile()

	case cmd == cmdQuit:
		c.opts.Engine.Stop()
		procDestroyWindow.Call(c.hwnd)

	case cmd >= cmdVolBase && cmd < cmdVolBase+len(vols):
		_ = c.opts.Engine.SetVolume(float64(vols[cmd-cmdVolBase]))

	case cmd >= cmdBufBase && cmd < cmdBufBase+len(bufs):
		p := c.opts.Engine.CurrentParams()
		p.BufferMS = bufs[cmd-cmdBufBase]
		c.opts.Engine.Start(p)

	case cmd >= cmdProfileBase && cmd < cmdDiscBase:
		idx := cmd - cmdProfileBase
		c.mu.Lock()
		var key string
		if idx >= 0 && idx < len(c.lastProfs) {
			key = c.lastProfs[idx]
		}
		c.mu.Unlock()
		if key != "" {
			if cfg := c.opts.GetConfig(); cfg != nil {
				if k, prof, err := cfg.Lookup(key); err == nil {
					p := c.opts.Engine.CurrentParams()
					p.Profile = k
					p.Host = prof.Host
					if prof.Port > 0 {
						p.Port = prof.Port
					} else {
						p.Port = 7000
					}
					p.Name = prof.Name
					p.Password = prof.Password
					if prof.Volume != nil {
						p.Volume = *prof.Volume
					}
					if prof.BufferMS > 0 {
						p.BufferMS = prof.BufferMS
					}
					if prof.Mode != "" {
						p.Source = capture.SourceConfig{
							Mode:   capture.NormalizeMode(prof.Mode),
							Device: prof.Device,
							App:    prof.App,
						}
					}
					c.opts.Engine.Start(p)
				}
			}
		}

	case cmd >= cmdDiscBase && cmd < cmdDevBase:
		idx := cmd - cmdDiscBase
		c.mu.Lock()
		var dev *discovery.Device
		if idx >= 0 && idx < len(c.discovered) {
			d := c.discovered[idx]
			dev = &d
		}
		c.mu.Unlock()
		if dev != nil {
			p := c.opts.Engine.CurrentParams()
			p.Profile = ""
			p.Host = dev.Host
			p.Port = dev.Port
			p.Name = dev.Name
			c.opts.Engine.Start(p)
		}

	case cmd >= cmdDevBase && cmd < cmdAppBase:
		idx := cmd - cmdDevBase
		c.mu.Lock()
		var dev *capture.AudioDevice
		if idx >= 0 && idx < len(c.lastDevices) {
			d := c.lastDevices[idx]
			dev = &d
		}
		c.mu.Unlock()
		if dev != nil {
			p := c.opts.Engine.CurrentParams()
			p.Source = capture.SourceConfig{
				Mode:   capture.ModeDevice,
				Device: dev.Name,
			}
			c.opts.Engine.Start(p)
		}

	case cmd >= cmdAppBase:
		idx := cmd - cmdAppBase
		c.mu.Lock()
		var app *capture.AudioApp
		if idx >= 0 && idx < len(c.lastApps) {
			a := c.lastApps[idx]
			app = &a
		}
		c.mu.Unlock()
		if app != nil {
			p := c.opts.Engine.CurrentParams()
			p.Source = capture.SourceConfig{
				Mode: capture.ModeApp,
				App:  app.ProcessName,
				PID:  app.PID,
			}
			c.opts.Engine.Start(p)
		}
	}
}

func (c *controller) toggleStartStop() {
	snap := c.opts.Engine.Status()
	if snap.State == engine.StateStreaming || snap.State == engine.StateConnecting {
		c.opts.Engine.Stop()
		return
	}
	c.opts.Engine.Start(c.opts.Engine.CurrentParams())
}

func (c *controller) scanDevicesAsync() {
	devs, err := discovery.Discover(3 * time.Second)
	if err != nil {
		log.Printf("[WARN] Suche fehlgeschlagen: %v", err)
		return
	}
	c.mu.Lock()
	c.discovered = devs
	c.mu.Unlock()
}

func (c *controller) openConfigFile() {
	path := c.opts.ConfigPath
	if path == "" || !filepath.IsAbs(path) {
		if exe, err := os.Executable(); err == nil {
			path = filepath.Join(filepath.Dir(exe), config.DefaultFileName)
		} else if abs, err := filepath.Abs(config.DefaultFileName); err == nil {
			path = abs
		} else {
			path = config.DefaultFileName
		}
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		vol := 80.0
		_ = config.Save(path, &config.Config{
			DefaultProfile: "wohnzimmer",
			APIListen:      "127.0.0.1:8765",
			Profiles: map[string]config.Profile{
				"wohnzimmer": {
					Name:     "Wohnzimmer AirPort Express",
					Port:     7000,
					Volume:   &vol,
					BufferMS: 1000,
					Mode:     capture.ModeAll,
				},
			},
		})
	}
	// Use ShellExecuteW directly (works on UNC paths like \\wsl.localhost\... where
	// cmd.exe resets CWD to C:\Windows). Fall back to notepad.exe if .json has no
	// associated editor on the machine.
	verb, _ := syscall.UTF16PtrFromString("open")
	filePtr, _ := syscall.UTF16PtrFromString(path)
	dirPtr, _ := syscall.UTF16PtrFromString(filepath.Dir(path))
	ret, _, _ := procShellExecuteW.Call(
		c.hwnd,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(filePtr)),
		0,
		uintptr(unsafe.Pointer(dirPtr)),
		swShowNormal,
	)
	if ret <= 32 {
		_ = exec.Command("notepad.exe", path).Start()
	}
}

func createIconHandle(dib []byte) uintptr {
	if len(dib) == 0 {
		return 0
	}
	h, _, _ := procCreateIconFromResEx.Call(
		uintptr(unsafe.Pointer(&dib[0])),
		uintptr(len(dib)),
		1, // fIcon = TRUE
		0x00030000,
		16,
		16,
		0,
	)
	return h
}

func appendItem(hMenu uintptr, flags uint32, id uintptr, text string) {
	u16, _ := syscall.UTF16PtrFromString(text)
	procAppendMenuW.Call(hMenu, uintptr(flags), id, uintptr(unsafe.Pointer(u16)))
}

func appendSubMenu(hMenu, hSub uintptr, text string) {
	u16, _ := syscall.UTF16PtrFromString(text)
	procAppendMenuW.Call(hMenu, mfPopup|mfString, hSub, uintptr(unsafe.Pointer(u16)))
}

func appendSep(hMenu uintptr) {
	procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
}

func copyUTF16(dst []uint16, s string) {
	u16, _ := syscall.UTF16FromString(s)
	if len(u16) > len(dst) {
		u16 = u16[:len(dst)]
		u16[len(u16)-1] = 0
	}
	copy(dst, u16)
}
