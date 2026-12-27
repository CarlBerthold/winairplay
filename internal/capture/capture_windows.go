//go:build windows

// Package capture implements native Windows WASAPI loopback audio capture
// (all system audio, specific output device, or per-application process
// loopback on Windows 10 20348+ / Windows 11) with zero CGO dependencies.
package capture

import (
	"fmt"
	"log"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/moutend/go-wca/pkg/wca"

	"winairplay/internal/alac"
)

const (
	waveFormatPCM        = 1
	waveFormatIEEEFloat  = 3
	waveFormatExtensible = 0xFFFE

	// WASAPI stream flags for process loopback auto-conversion to 44.1 kHz s16le.
	audclntStreamFlagsAutoConvertPCM     = 0x80000000
	audclntStreamFlagsSrcDefaultQuality  = 0x08000000
	audclntActivationTypeProcessLoopback = 1
	processLoopbackModeIncludeTree       = 0
	vtBlob                               = 65

	processQueryLimitedInfo = 0x1000
)

var (
	winmm               = syscall.NewLazyDLL("winmm.dll")
	procTimeBeginPeriod = winmm.NewProc("timeBeginPeriod")
	procTimeEndPeriod   = winmm.NewProc("timeEndPeriod")

	mmdevapi                      = syscall.NewLazyDLL("Mmdevapi.dll")
	procActivateAudioInterfaceAsy = mmdevapi.NewProc("ActivateAudioInterfaceAsync")

	user32                    = syscall.NewLazyDLL("user32.dll")
	procEnumWindows           = user32.NewProc("EnumWindows")
	procIsWindowVisible       = user32.NewProc("IsWindowVisible")
	procGetWindowTextW        = user32.NewProc("GetWindowTextW")
	procGetWindowTextLengthW  = user32.NewProc("GetWindowTextLengthW")
	procGetWindowThreadProcID = user32.NewProc("GetWindowThreadProcessId")

	kernel32                      = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess               = kernel32.NewProc("OpenProcess")
	procCloseHandle               = kernel32.NewProc("CloseHandle")
	procQueryFullProcessImageName = kernel32.NewProc("QueryFullProcessImageNameW")
)

// Loopback captures Windows audio into 352-frame 44.1 kHz stereo s16le chunks.
type Loopback struct {
	DeviceName string
	SampleRate int
	Channels   int

	cfg    SourceConfig
	chunks chan []byte
	stopCh chan struct{}
	once   sync.Once
	wg     sync.WaitGroup
}

// Start initializes WASAPI loopback for the given SourceConfig.
func Start(cfg SourceConfig) (*Loopback, error) {
	cfg.Mode = NormalizeMode(cfg.Mode)
	lb := &Loopback{
		cfg:    cfg,
		chunks: make(chan []byte, 128),
		stopCh: make(chan struct{}),
	}

	ready := make(chan error, 1)
	lb.wg.Add(1)
	go lb.run(ready)

	if err := <-ready; err != nil {
		lb.Stop()
		return nil, err
	}
	return lb, nil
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

// Stop stops the WASAPI capture thread cleanly.
func (l *Loopback) Stop() {
	l.once.Do(func() { close(l.stopCh) })
	l.wg.Wait()
}

// ListOutputDevices enumerates active Windows audio playback endpoints.
func ListOutputDevices() ([]AudioDevice, error) {
	if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil {
		// S_FALSE or RPC_E_CHANGED_MODE can happen if COM is already initialized on this thread.
		if oleErr, ok := err.(*ole.OleError); !ok || (oleErr.Code() != 1 && oleErr.Code() != 0x80010106) {
			return nil, err
		}
	} else {
		defer ole.CoUninitialize()
	}

	var mmde *wca.IMMDeviceEnumerator
	if err := wca.CoCreateInstance(wca.CLSID_MMDeviceEnumerator, 0, wca.CLSCTX_ALL, wca.IID_IMMDeviceEnumerator, &mmde); err != nil {
		return nil, err
	}
	defer mmde.Release()

	defaultID := ""
	var defDev *wca.IMMDevice
	if err := mmde.GetDefaultAudioEndpoint(wca.ERender, wca.EConsole, &defDev); err == nil && defDev != nil {
		_ = defDev.GetId(&defaultID)
		defDev.Release()
	}

	var coll *wca.IMMDeviceCollection
	if err := mmde.EnumAudioEndpoints(wca.ERender, wca.DEVICE_STATE_ACTIVE, &coll); err != nil {
		return nil, err
	}
	defer coll.Release()

	var count uint32
	if err := coll.GetCount(&count); err != nil {
		return nil, err
	}

	devices := make([]AudioDevice, 0, count)
	for i := uint32(0); i < count; i++ {
		var dev *wca.IMMDevice
		if err := coll.Item(i, &dev); err != nil || dev == nil {
			continue
		}
		var id string
		_ = dev.GetId(&id)
		name := friendlyDeviceName(dev)
		dev.Release()
		if name == "" {
			name = id
		}
		devices = append(devices, AudioDevice{
			ID:        id,
			Name:      name,
			IsDefault: id != "" && id == defaultID,
		})
	}
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].IsDefault != devices[j].IsDefault {
			return devices[i].IsDefault
		}
		return strings.ToLower(devices[i].Name) < strings.ToLower(devices[j].Name)
	})
	return devices, nil
}

// ListApps returns visible Windows applications that can be captured individually
// via WASAPI Process Loopback (Windows 10 20348+ / Windows 11).
func ListApps() ([]AudioApp, error) {
	byProc := make(map[string]AudioApp)

	cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		if vis == 0 {
			return 1
		}
		length, _, _ := procGetWindowTextLengthW.Call(hwnd)
		if length == 0 {
			return 1
		}
		buf := make([]uint16, length+1)
		procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		title := strings.TrimSpace(syscall.UTF16ToString(buf))
		if title == "" {
			return 1
		}
		var pid uint32
		procGetWindowThreadProcID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if pid == 0 {
			return 1
		}
		procName := queryProcessName(pid)
		if procName == "" {
			return 1
		}
		low := strings.ToLower(procName)
		// Skip Windows shell chrome / self.
		if low == "winairplay.exe" || low == "textinputhost.exe" || low == "applicationframehost.exe" ||
			low == "searchhost.exe" || low == "shellexperiencehost.exe" || low == "startmenuexperiencehost.exe" {
			return 1
		}
		shortTitle := title
		if len([]rune(shortTitle)) > 40 {
			shortTitle = string([]rune(shortTitle)[:37]) + "..."
		}
		baseName := strings.TrimSuffix(procName, filepath.Ext(procName))
		label := fmt.Sprintf("%s — %s", baseName, shortTitle)
		if _, exists := byProc[low]; !exists {
			byProc[low] = AudioApp{
				ID:          strconv.FormatUint(uint64(pid), 10),
				PID:         pid,
				ProcessName: procName,
				WindowTitle: title,
				Label:       label,
			}
		}
		return 1
	})
	procEnumWindows.Call(cb, 0)

	apps := make([]AudioApp, 0, len(byProc))
	for _, a := range byProc {
		apps = append(apps, a)
	}
	sort.Slice(apps, func(i, j int) bool {
		return strings.ToLower(apps[i].ProcessName) < strings.ToLower(apps[j].ProcessName)
	})
	return apps, nil
}

func (l *Loopback) run(ready chan<- error) {
	defer l.wg.Done()

	// Request 1 ms Windows multimedia timer resolution (default is 15.6 ms).
	_, _, _ = procTimeBeginPeriod.Call(1)
	defer func() { _, _, _ = procTimeEndPeriod.Call(1) }()

	if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil {
		ready <- fmt.Errorf("CoInitializeEx fehlgeschlagen: %w", err)
		return
	}
	defer ole.CoUninitialize()

	if l.cfg.Mode == ModeApp {
		l.runProcessLoopback(ready)
		return
	}
	l.runDeviceLoopback(ready)
}

func (l *Loopback) runDeviceLoopback(ready chan<- error) {
	var mmde *wca.IMMDeviceEnumerator
	if err := wca.CoCreateInstance(wca.CLSID_MMDeviceEnumerator, 0, wca.CLSCTX_ALL, wca.IID_IMMDeviceEnumerator, &mmde); err != nil {
		ready <- fmt.Errorf("IMMDeviceEnumerator fehlgeschlagen: %w", err)
		return
	}
	defer mmde.Release()

	var mmd *wca.IMMDevice
	if l.cfg.Mode == ModeDevice && l.cfg.Device != "" {
		dev, err := findEndpoint(mmde, l.cfg.Device)
		if err != nil {
			ready <- err
			return
		}
		mmd = dev
	} else {
		if err := mmde.GetDefaultAudioEndpoint(wca.ERender, wca.EConsole, &mmd); err != nil {
			ready <- fmt.Errorf("Standard-Ausgabegerät nicht gefunden: %w", err)
			return
		}
	}
	defer mmd.Release()

	l.DeviceName = friendlyDeviceName(mmd)
	if l.DeviceName == "" {
		l.DeviceName = "Windows Standard-Ausgang"
	}

	var ac *wca.IAudioClient
	if err := mmd.Activate(wca.IID_IAudioClient, wca.CLSCTX_ALL, nil, &ac); err != nil {
		ready <- fmt.Errorf("IAudioClient Activate fehlgeschlagen: %w", err)
		return
	}
	defer ac.Release()

	var wfx *wca.WAVEFORMATEX
	if err := ac.GetMixFormat(&wfx); err != nil {
		ready <- fmt.Errorf("GetMixFormat fehlgeschlagen: %w", err)
		return
	}
	defer ole.CoTaskMemFree(uintptr(unsafe.Pointer(wfx)))

	l.SampleRate = int(wfx.NSamplesPerSec)
	l.Channels = int(wfx.NChannels)
	bits := int(wfx.WBitsPerSample)
	isFloat := wfx.WFormatTag == waveFormatIEEEFloat || (wfx.WFormatTag == waveFormatExtensible && bits == 32)
	blockAlign := int(wfx.NBlockAlign)

	const bufferDuration100ms wca.REFERENCE_TIME = 1_000_000
	if err := ac.Initialize(
		wca.AUDCLNT_SHAREMODE_SHARED,
		wca.AUDCLNT_STREAMFLAGS_LOOPBACK,
		bufferDuration100ms,
		0,
		wfx,
		nil,
	); err != nil {
		ready <- fmt.Errorf("IAudioClient Initialize (Loopback) fehlgeschlagen: %w", err)
		return
	}

	l.captureLoop(ac, bits, isFloat, blockAlign, ready)
}

func (l *Loopback) runProcessLoopback(ready chan<- error) {
	pid, label, err := resolveTargetPID(l.cfg)
	if err != nil {
		ready <- err
		return
	}
	l.DeviceName = fmt.Sprintf("App: %s (PID %d)", label, pid)

	ac, err := activateProcessLoopbackClient(pid)
	if err != nil {
		ready <- fmt.Errorf("Process-Loopback fehlgeschlagen (benötigt Windows 10 20348+ / Windows 11): %w", err)
		return
	}
	defer ac.Release()

	// Process loopback supports explicit PCM format + AUTOCONVERTPCM straight to 44.1 kHz s16le.
	wfx := wca.WAVEFORMATEX{
		WFormatTag:      waveFormatPCM,
		NChannels:       alac.Channels,
		NSamplesPerSec:  alac.SampleRate,
		NAvgBytesPerSec: alac.SampleRate * alac.Channels * alac.BytesPerSample,
		NBlockAlign:     alac.Channels * alac.BytesPerSample,
		WBitsPerSample:  16,
		CbSize:          0,
	}
	l.SampleRate = alac.SampleRate
	l.Channels = alac.Channels

	const bufferDuration100ms wca.REFERENCE_TIME = 1_000_000
	flags := uint32(wca.AUDCLNT_STREAMFLAGS_LOOPBACK | audclntStreamFlagsAutoConvertPCM | audclntStreamFlagsSrcDefaultQuality)
	if err := ac.Initialize(
		wca.AUDCLNT_SHAREMODE_SHARED,
		flags,
		bufferDuration100ms,
		0,
		&wfx,
		nil,
	); err != nil {
		ready <- fmt.Errorf("Process-Loopback Initialize fehlgeschlagen: %w", err)
		return
	}

	l.captureLoop(ac, 16, false, int(wfx.NBlockAlign), ready)
}

func (l *Loopback) captureLoop(ac *wca.IAudioClient, bits int, isFloat bool, blockAlign int, ready chan<- error) {
	var acc *wca.IAudioCaptureClient
	if err := ac.GetService(wca.IID_IAudioCaptureClient, &acc); err != nil {
		ready <- fmt.Errorf("IAudioCaptureClient fehlgeschlagen: %w", err)
		return
	}
	defer acc.Release()

	if err := ac.Start(); err != nil {
		ready <- fmt.Errorf("Audio-Capture Start fehlgeschlagen: %w", err)
		return
	}
	defer ac.Stop()

	log.Printf("[INFO] WASAPI aktiv: %s (%d Hz, %d ch, %d bit, float=%v)",
		l.DeviceName, l.SampleRate, l.Channels, bits, isFloat)
	ready <- nil

	resampler := NewResampler(l.SampleRate)
	var pending []byte
	var silentScratch []byte

	const pollInterval = 3 * time.Millisecond

	for {
		select {
		case <-l.stopCh:
			return
		default:
		}

		var packetLen uint32
		if err := acc.GetNextPacketSize(&packetLen); err != nil {
			time.Sleep(pollInterval)
			continue
		}
		for packetLen > 0 {
			var dataPtr *byte
			var numFrames uint32
			var flags uint32
			if err := acc.GetBuffer(&dataPtr, &numFrames, &flags, nil, nil); err != nil {
				break
			}
			byteCount := int(numFrames) * blockAlign
			if byteCount > 0 {
				var converted []byte
				if flags&wca.AUDCLNT_BUFFERFLAGS_SILENT != 0 {
					if len(silentScratch) < byteCount {
						silentScratch = make([]byte, byteCount)
					}
					converted = resampler.Process(silentScratch[:byteCount], l.Channels, bits, isFloat)
				} else {
					raw := unsafe.Slice(dataPtr, byteCount)
					converted = resampler.Process(raw, l.Channels, bits, isFloat)
				}
				pending = append(pending, converted...)
				for len(pending) >= alac.PCMPacketBytes {
					chunk := make([]byte, alac.PCMPacketBytes)
					copy(chunk, pending[:alac.PCMPacketBytes])
					pending = pending[alac.PCMPacketBytes:]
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
			_ = acc.ReleaseBuffer(numFrames)
			if err := acc.GetNextPacketSize(&packetLen); err != nil {
				break
			}
		}
		time.Sleep(pollInterval)
	}
}

func findEndpoint(mmde *wca.IMMDeviceEnumerator, target string) (*wca.IMMDevice, error) {
	var coll *wca.IMMDeviceCollection
	if err := mmde.EnumAudioEndpoints(wca.ERender, wca.DEVICE_STATE_ACTIVE, &coll); err != nil {
		return nil, err
	}
	defer coll.Release()

	var count uint32
	if err := coll.GetCount(&count); err != nil {
		return nil, err
	}

	needle := strings.ToLower(strings.TrimSpace(target))
	for i := uint32(0); i < count; i++ {
		var dev *wca.IMMDevice
		if err := coll.Item(i, &dev); err != nil || dev == nil {
			continue
		}
		var id string
		_ = dev.GetId(&id)
		name := friendlyDeviceName(dev)
		if strings.EqualFold(id, target) || strings.Contains(strings.ToLower(name), needle) {
			return dev, nil
		}
		dev.Release()
	}
	return nil, fmt.Errorf("Audiogerät %q nicht gefunden", target)
}

func friendlyDeviceName(mmd *wca.IMMDevice) string {
	var ps *wca.IPropertyStore
	if err := mmd.OpenPropertyStore(wca.STGM_READ, &ps); err != nil || ps == nil {
		return ""
	}
	defer ps.Release()
	var pv wca.PROPVARIANT
	if err := ps.GetValue(&wca.PKEY_Device_FriendlyName, &pv); err != nil {
		return ""
	}
	return pv.String()
}

func resolveTargetPID(cfg SourceConfig) (uint32, string, error) {
	if cfg.PID > 0 {
		name := queryProcessName(cfg.PID)
		if name == "" {
			name = cfg.App
		}
		return cfg.PID, name, nil
	}
	if cfg.App == "" {
		return 0, "", fmt.Errorf("keine Anwendung für mode=app angegeben")
	}
	if parsed, err := strconv.ParseUint(strings.TrimSpace(cfg.App), 10, 32); err == nil && parsed > 0 {
		name := queryProcessName(uint32(parsed))
		if name == "" {
			name = cfg.App
		}
		return uint32(parsed), name, nil
	}
	apps, err := ListApps()
	if err != nil {
		return 0, "", err
	}
	needle := strings.ToLower(strings.TrimSpace(cfg.App))
	for _, a := range apps {
		if strings.EqualFold(a.ProcessName, needle) ||
			strings.Contains(strings.ToLower(a.ProcessName), needle) ||
			strings.Contains(strings.ToLower(a.WindowTitle), needle) {
			return a.PID, a.ProcessName, nil
		}
	}
	return 0, "", fmt.Errorf("Anwendung %q läuft aktuell nicht (kein sichtbares Fenster gefunden)", cfg.App)
}

func queryProcessName(pid uint32) string {
	h, _, _ := procOpenProcess.Call(processQueryLimitedInfo, 0, uintptr(pid))
	if h == 0 {
		return ""
	}
	defer procCloseHandle.Call(h)

	buf := make([]uint16, 512)
	size := uint32(len(buf))
	r, _, _ := procQueryFullProcessImageName.Call(h, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r == 0 || size == 0 {
		return ""
	}
	return filepath.Base(syscall.UTF16ToString(buf[:size]))
}

// --- Windows 10/11 WASAPI Process Loopback COM interop (zero CGO) ---

type audioClientProcessLoopbackParams struct {
	TargetProcessID     uint32
	ProcessLoopbackMode uint32
}

type audioClientActivationParams struct {
	ActivationType        uint32
	ProcessLoopbackParams audioClientProcessLoopbackParams
}

type blobPropVariant struct {
	VT        uint16
	Reserved1 uint16
	Reserved2 uint16
	Reserved3 uint16
	CbSize    uint32
	_pad      uint32
	PBlobData uintptr
}

type completionHandlerVtbl struct {
	QueryInterface    uintptr
	AddRef            uintptr
	Release           uintptr
	ActivateCompleted uintptr
}

type completionHandler struct {
	vtbl *completionHandlerVtbl
	done chan *asyncOp
}

type asyncOpVtbl struct {
	QueryInterface    uintptr
	AddRef            uintptr
	Release           uintptr
	GetActivateResult uintptr
}

type asyncOp struct {
	vtbl *asyncOpVtbl
}

func activateProcessLoopbackClient(pid uint32) (*wca.IAudioClient, error) {
	if err := procActivateAudioInterfaceAsy.Find(); err != nil {
		return nil, err
	}

	params := audioClientActivationParams{
		ActivationType: audclntActivationTypeProcessLoopback,
		ProcessLoopbackParams: audioClientProcessLoopbackParams{
			TargetProcessID:     pid,
			ProcessLoopbackMode: processLoopbackModeIncludeTree,
		},
	}
	pv := blobPropVariant{
		VT:        vtBlob,
		CbSize:    uint32(unsafe.Sizeof(params)),
		PBlobData: uintptr(unsafe.Pointer(&params)),
	}

	doneCh := make(chan *asyncOp, 1)
	var handler completionHandler
	vtbl := completionHandlerVtbl{
		QueryInterface: syscall.NewCallback(func(this, riid uintptr, ppv *uintptr) uintptr {
			if ppv != nil {
				*ppv = this
			}
			return 0 // S_OK
		}),
		AddRef:  syscall.NewCallback(func(this uintptr) uintptr { return 1 }),
		Release: syscall.NewCallback(func(this uintptr) uintptr { return 1 }),
		ActivateCompleted: syscall.NewCallback(func(this uintptr, op *asyncOp) uintptr {
			select {
			case doneCh <- op:
			default:
			}
			return 0
		}),
	}
	handler.vtbl = &vtbl
	handler.done = doneCh

	devPath, err := syscall.UTF16PtrFromString(`VAD\Process_Loopback`)
	if err != nil {
		return nil, err
	}

	var opPtr *asyncOp
	hr, _, _ := procActivateAudioInterfaceAsy.Call(
		uintptr(unsafe.Pointer(devPath)),
		uintptr(unsafe.Pointer(wca.IID_IAudioClient)),
		uintptr(unsafe.Pointer(&pv)),
		uintptr(unsafe.Pointer(&handler)),
		uintptr(unsafe.Pointer(&opPtr)),
	)
	if hr != 0 {
		return nil, fmt.Errorf("ActivateAudioInterfaceAsync HRESULT=0x%X", hr)
	}

	var completedOp *asyncOp
	select {
	case completedOp = <-doneCh:
	case <-time.After(5 * time.Second):
		return nil, fmt.Errorf("Timeout bei ActivateAudioInterfaceAsync")
	}
	runtime.KeepAlive(&params)
	runtime.KeepAlive(&pv)
	runtime.KeepAlive(&handler)

	if completedOp == nil {
		completedOp = opPtr
	}
	if completedOp == nil {
		return nil, fmt.Errorf("ActivateAudioInterfaceAsync lieferte keinen Operations-Zeiger")
	}
	defer syscall.SyscallN(completedOp.vtbl.Release, uintptr(unsafe.Pointer(completedOp)))

	var activateHR uint32
	var audioClient *wca.IAudioClient
	r, _, _ := syscall.SyscallN(
		completedOp.vtbl.GetActivateResult,
		uintptr(unsafe.Pointer(completedOp)),
		uintptr(unsafe.Pointer(&activateHR)),
		uintptr(unsafe.Pointer(&audioClient)),
	)
	if r != 0 {
		return nil, fmt.Errorf("GetActivateResult HRESULT=0x%X", r)
	}
	if activateHR != 0 {
		return nil, fmt.Errorf("Process-Loopback Aktivierung fehlgeschlagen HRESULT=0x%X", activateHR)
	}
	if audioClient == nil {
		return nil, fmt.Errorf("IAudioClient Zeiger ist nil")
	}

	return audioClient, nil
}
