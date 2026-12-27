// Package raop implements both AirPlay 2 (HAP Transient Pairing + ChaCha20-Poly1305
// realtime ALAC) and classic AirPlay 1 (RAOP) for AirPort Express Gen 1 & Gen 2.
package raop

import (
	"bufio"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	mathrand "math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"howett.net/plist"

	"winairplay/internal/alac"
)

const (
	ntpEpochOffset    = 2208988800
	defaultPubKeyFile = "raop_pubkey.b64"
	ringSize          = 1000
	minLatencyFrames  = 11025 // 250 ms AirPlay 2 receiver minimum latency

	featureBitTransientPairing = uint64(1) << 48
)

//go:embed raop_pubkey.b64
var embeddedPubKeyB64 string

var (
	portPattern  = regexp.MustCompile(`([a-z_]+)=(\d+)`)
	realmPattern = regexp.MustCompile(`realm="([^"]+)"`)
	noncePattern = regexp.MustCompile(`nonce="([^"]+)"`)
)

// Config holds RAOP / AirPlay session parameters.
type Config struct {
	Host          string
	Port          int
	Password      string
	Volume        float64 // 0..100
	LatencyFrames uint32
	Encrypt       bool
	PubKeyPath    string
	Timeout       time.Duration
}

// Client manages an active AirPlay 1 or AirPlay 2 realtime audio session.
type Client struct {
	cfg Config

	rtspConn    net.Conn
	audioConn   *net.UDPConn
	controlConn *net.UDPConn
	timingConn  *net.UDPConn
	eventConn   net.Conn

	serverAudioAddr   *net.UDPAddr
	serverControlAddr *net.UDPAddr

	localIP        string
	sessionID      string
	sessionUUID    string
	rtspSession    string
	cseq           int
	clientInstance string
	dacpID         string
	activeRemote   string
	authChallenge  string
	ssrc           uint32

	// AirPlay 1 (RAOP AES-128-CBC)
	aesKey []byte
	aesIV  []byte

	// AirPlay 2 (HAP + ChaCha20-Poly1305 realtime audio)
	airplay2     bool
	audioAEAD    cipher.AEAD
	audioKey     []byte
	audioCounter uint64

	seq          uint16
	rtpTime      uint32
	firstPacket  bool
	lastSyncTime time.Time
	hasAnchor    bool
	anchorWall   time.Time
	anchorRTP    uint32

	packetsSent     atomic.Uint64
	timingReplies   atomic.Uint64
	retransmitsSent atomic.Uint64

	ringMu sync.Mutex
	ring   map[uint16][]byte
	order  []uint16

	rtspMu    sync.Mutex
	stopCh    chan struct{}
	stopOnce  sync.Once
	wg        sync.WaitGroup
	connected atomic.Bool
}

// New creates a new Client with random session identifiers and encryption keys.
func New(cfg Config) (*Client, error) {
	if cfg.Port == 0 {
		cfg.Port = 7000
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.LatencyFrames == 0 {
		cfg.LatencyFrames = 11025 // 250 ms at 44.1 kHz
	}

	rng := mathrand.New(mathrand.NewSource(time.Now().UnixNano()))
	inst := make([]byte, 8)
	dacp := make([]byte, 8)
	aesKey := make([]byte, 16)
	aesIV := make([]byte, 16)
	audioKey := make([]byte, 32)
	uuidBytes := make([]byte, 16)
	_, _ = rand.Read(inst)
	_, _ = rand.Read(dacp)
	_, _ = rand.Read(aesKey)
	_, _ = rand.Read(aesIV)
	_, _ = rand.Read(audioKey)
	_, _ = rand.Read(uuidBytes)

	sessionUUID := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		uuidBytes[0:4], uuidBytes[4:6], uuidBytes[6:8], uuidBytes[8:10], uuidBytes[10:16])

	return &Client{
		cfg:            cfg,
		sessionID:      strconv.FormatInt(1000000000+rng.Int63n(8999999999), 10),
		sessionUUID:    sessionUUID,
		clientInstance: strings.ToUpper(hex.EncodeToString(inst)),
		dacpID:         strings.ToUpper(hex.EncodeToString(dacp)),
		activeRemote:   strconv.Itoa(100000000 + rng.Intn(899999999)),
		ssrc:           rng.Uint32(),
		aesKey:         aesKey,
		aesIV:          aesIV,
		audioKey:       audioKey,
		seq:            uint16(rng.Intn(65535)),
		rtpTime:        rng.Uint32(),
		firstPacket:    true,
		ring:           make(map[uint16][]byte, ringSize),
		order:          make([]uint16, 0, ringSize),
		stopCh:         make(chan struct{}),
	}, nil
}

// VolumePercentToDB converts 0..100% into AirPlay dB (-30..0, or -144 for mute).
func VolumePercentToDB(vol float64) float64 {
	if vol < 0 {
		vol = 0
	}
	if vol > 100 {
		vol = 100
	}
	if vol == 0 {
		return -144.0
	}
	return -30.0 + (vol/100.0)*30.0
}

// FetchPubKey loads the canonical 2048-bit Apple RAOP RSA public key modulus.
func FetchPubKey(customPath string) (*rsa.PublicKey, error) {
	candidates := []string{}
	if customPath != "" {
		candidates = append(candidates, customPath)
	} else {
		candidates = append(candidates, defaultPubKeyFile)
		if exe, err := os.Executable(); err == nil {
			candidates = append(candidates, filepath.Join(filepath.Dir(exe), defaultPubKeyFile))
		}
	}

	var raw []byte
	var foundPath string
	for _, p := range candidates {
		if b, err := os.ReadFile(p); err == nil {
			raw = b
			foundPath = p
			break
		}
	}
	if len(raw) == 0 && customPath == "" && strings.TrimSpace(embeddedPubKeyB64) != "" {
		raw = []byte(embeddedPubKeyB64)
		foundPath = "<embedded>"
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf(
			"RAOP Public Key (%s) nicht gefunden. Bitte build.bat ausführen oder --no-encrypt nutzen",
			defaultPubKeyFile,
		)
	}

	clean := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, string(raw))
	modBytes, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(clean, "="))
	if err != nil {
		return nil, fmt.Errorf("ungültiges Base64 in %s: %w", foundPath, err)
	}
	if len(modBytes) != 256 {
		return nil, fmt.Errorf("ungültiger RAOP Public Key (%d Bytes statt 256) in %s", len(modBytes), foundPath)
	}
	return &rsa.PublicKey{
		N: new(big.Int).SetBytes(modBytes),
		E: 65537,
	}, nil
}

// Connect opens RTSP, auto-detects AirPlay 2 (HAP Transient Pairing) vs
// AirPlay 1 (RAOP), completes handshake, and starts UDP responders.
func (c *Client) Connect() error {
	addr := net.JoinHostPort(c.cfg.Host, strconv.Itoa(c.cfg.Port))
	conn, err := net.DialTimeout("tcp", addr, c.cfg.Timeout)
	if err != nil {
		return err
	}
	c.rtspConn = conn
	if tcpAddr, ok := conn.LocalAddr().(*net.TCPAddr); ok {
		c.localIP = tcpAddr.IP.String()
	}

	c.audioConn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		c.Close()
		return err
	}
	c.controlConn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		c.Close()
		return err
	}
	c.timingConn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		c.Close()
		return err
	}

	c.wg.Add(2)
	go c.timingLoop()
	go c.controlLoop()

	// Probe /info to detect AirPlay 2 transient pairing (e.g. AirPort Express fw 7.8.1).
	if c.detectAirPlay2() {
		c.airplay2 = true
		if err := c.connectAirPlay2(); err != nil {
			c.Close()
			return err
		}
	} else {
		c.airplay2 = false
		if err := c.connectRAOP1(); err != nil {
			c.Close()
			return err
		}
	}

	if err := c.SetVolume(c.cfg.Volume); err != nil {
		log.Printf("[WARN] Lautstärke konnte nicht gesetzt werden: %v", err)
	}
	c.connected.Store(true)
	c.sendSync(true)
	return nil
}

func (c *Client) detectAirPlay2() bool {
	code, _, _, body, err := c.request("GET", "/info", nil, nil, false)
	if err != nil || code != 200 || len(body) == 0 {
		return false
	}
	var info map[string]any
	if _, err := plist.Unmarshal(body, &info); err != nil {
		return false
	}
	switch v := info["features"].(type) {
	case uint64:
		return v&featureBitTransientPairing != 0
	case int64:
		return uint64(v)&featureBitTransientPairing != 0
	}
	return false
}

func (c *Client) connectAirPlay2() error {
	// 1. HAP Transient Pair-Setup (M1 -> M2 -> M3 -> M4, PIN "3939")
	pin := "3939"
	if c.cfg.Password != "" {
		pin = c.cfg.Password
	}
	m1 := tlvEncode([]tlvItem{
		{Tag: 0x00, Val: []byte{0x00}},
		{Tag: 0x06, Val: []byte{0x01}},
		{Tag: 0x13, Val: []byte{0x10, 0x00, 0x00, 0x00}}, // kPairingFlag_Transient
	})
	code, reason, _, body, err := c.request("POST", "/pair-setup", map[string]string{
		"Content-Type":        "application/octet-stream",
		"X-Apple-HKP":         "4",
		"X-Apple-Client-Name": "WinAirPlay",
		"X-Apple-PD":          "1",
	}, m1, false)
	if err != nil {
		return fmt.Errorf("pair-setup M1 Fehler: %w", err)
	}
	if code != 200 {
		return fmt.Errorf("pair-setup M1 fehlgeschlagen: %d %s", code, reason)
	}
	t2 := tlvDecode(body)
	if errCode, ok := t2[0x07]; ok {
		return fmt.Errorf("pair-setup M2 Fehlercode: %x", errCode)
	}
	salt := t2[0x02]
	pubB := t2[0x03]
	if len(salt) == 0 || len(pubB) == 0 {
		return errors.New("pair-setup M2 unvollständig (Salt/PublicKey fehlt)")
	}

	pubA, proofM1, sharedK, err := srpClientProof("Pair-Setup", pin, salt, pubB)
	if err != nil {
		return fmt.Errorf("SRP-Berechnung fehlgeschlagen: %w", err)
	}
	m3 := tlvEncode([]tlvItem{
		{Tag: 0x06, Val: []byte{0x03}},
		{Tag: 0x03, Val: pubA},
		{Tag: 0x04, Val: proofM1},
	})
	code, reason, _, body, err = c.request("POST", "/pair-setup", map[string]string{
		"Content-Type":        "application/octet-stream",
		"X-Apple-HKP":         "4",
		"X-Apple-Client-Name": "WinAirPlay",
		"X-Apple-PD":          "1",
	}, m3, false)
	if err != nil {
		return fmt.Errorf("pair-setup M3 Fehler: %w", err)
	}
	if code != 200 {
		return fmt.Errorf("pair-setup M3 fehlgeschlagen: %d %s", code, reason)
	}
	t4 := tlvDecode(body)
	if errCode, ok := t4[0x07]; ok {
		return fmt.Errorf("pair-setup M4 abgelehnt (Fehlercode %x — ggf. falsches AirPlay-Passwort?)", errCode)
	}

	// 2. Upgrade RTSP socket to HAP ChaCha20-Poly1305 encryption
	hc, err := newHAPConn(c.rtspConn, sharedK)
	if err != nil {
		return err
	}
	c.rtspConn = hc

	c.audioAEAD, err = chacha20poly1305.New(c.audioKey)
	if err != nil {
		return err
	}

	localCtrlPort := c.controlConn.LocalAddr().(*net.UDPAddr).Port
	localTimingPort := c.timingConn.LocalAddr().(*net.UDPAddr).Port

	// 3. SETUP 1 (Session parameters + NTP timing)
	setup1Map := map[string]any{
		"deviceID":       "AA:BB:CC:DD:EE:FF",
		"macAddress":     "AA:BB:CC:DD:EE:FF",
		"model":          "Windows11",
		"name":           "WinAirPlay",
		"osBuildVersion": "10.0",
		"osName":         "Windows",
		"osVersion":      "10.0",
		"sessionUUID":    c.sessionUUID,
		"timingPort":     localTimingPort,
		"timingProtocol": "NTP",
	}
	setup1Body, err := plist.Marshal(setup1Map, plist.BinaryFormat)
	if err != nil {
		return err
	}
	code, reason, hdrs, resp1Body, err := c.request("SETUP", c.uri(), map[string]string{
		"Content-Type": "application/x-apple-binary-plist",
	}, setup1Body, false)
	if err != nil {
		return fmt.Errorf("AirPlay2 SETUP 1 Fehler: %w", err)
	}
	if code != 200 {
		return fmt.Errorf("AirPlay2 SETUP 1 fehlgeschlagen: %d %s", code, reason)
	}
	if sess := hdrs.Get("Session"); sess != "" {
		c.rtspSession = sess
	}

	// Also read timingPort from SETUP 1 response and send an initial NTP timing ping
	// so AirPort Express can lock its clock before SETUP 2 (works even across NAT/firewalls).
	if len(resp1Body) > 0 {
		var r1 map[string]any
		if _, err := plist.Unmarshal(resp1Body, &r1); err == nil {
			if ep := asInt(r1["eventPort"]); ep > 0 {
				if ec, err := net.DialTimeout("tcp", net.JoinHostPort(c.cfg.Host, strconv.Itoa(ep)), c.cfg.Timeout); err == nil {
					c.eventConn = ec
					go func() {
						_, _ = io.Copy(io.Discard, ec)
					}()
				}
			}
			if tp := asInt(r1["timingPort"]); tp > 0 {
				serverTimingAddr := &net.UDPAddr{IP: net.ParseIP(c.cfg.Host), Port: tp}
				c.sendTimingRequest(serverTimingAddr)
			}
		}
	}

	// 4. SETUP 2 (Realtime ALAC audio stream, type 96, ct=2)
	// Keep latencyMin at AirPlay 2's 250 ms (11025 frames) so the configured
	// buffer (--buffer-ms, e.g. 1000 ms) provides real cushion above latencyMin.
	sessIDInt, _ := strconv.ParseInt(c.sessionID, 10, 64)
	latMin := minLatencyFrames
	latMax := 88200
	if int(c.cfg.LatencyFrames)*2 > latMax {
		latMax = int(c.cfg.LatencyFrames) * 2
	}
	setup2Map := map[string]any{
		"streams": []map[string]any{
			{
				"audioFormat":             262144, // 0x40000 ALAC/44100/16/2
				"audioMode":               "default",
				"controlPort":             localCtrlPort,
				"ct":                      2, // ALAC
				"isMedia":                 true,
				"latencyMax":              latMax,
				"latencyMin":              latMin,
				"shk":                     c.audioKey,
				"spf":                     alac.FramesPerPacket,
				"sr":                      alac.SampleRate,
				"streamConnectionID":      sessIDInt,
				"supportsDynamicStreamID": false,
				"type":                    96,
			},
		},
	}
	setup2Body, err := plist.Marshal(setup2Map, plist.BinaryFormat)
	if err != nil {
		return err
	}
	code, reason, _, resp2Body, err := c.request("SETUP", c.uri(), map[string]string{
		"Content-Type": "application/x-apple-binary-plist",
	}, setup2Body, false)
	if err != nil {
		return fmt.Errorf("AirPlay2 SETUP 2 Fehler: %w", err)
	}
	if code != 200 {
		return fmt.Errorf("AirPlay2 SETUP 2 fehlgeschlagen: %d %s", code, reason)
	}

	var r2 map[string]any
	if _, err := plist.Unmarshal(resp2Body, &r2); err != nil {
		return fmt.Errorf("AirPlay2 SETUP 2 Plist-Fehler: %w", err)
	}
	streams, _ := r2["streams"].([]any)
	if len(streams) == 0 {
		return errors.New("AirPlay2 SETUP 2 lieferte keinen Audio-Stream zurück")
	}
	st, _ := streams[0].(map[string]any)
	dataPort := asInt(st["dataPort"])
	ctrlPort := asInt(st["controlPort"])
	if dataPort == 0 {
		return fmt.Errorf("kein dataPort in AirPlay2 SETUP 2 Antwort: %v", st)
	}
	remoteIP := net.ParseIP(c.cfg.Host)
	c.serverAudioAddr = &net.UDPAddr{IP: remoteIP, Port: dataPort}
	if ctrlPort > 0 {
		c.serverControlAddr = &net.UDPAddr{IP: remoteIP, Port: ctrlPort}
	}

	// 5. RECORD
	code, reason, _, _, err = c.request("RECORD", c.uri(), map[string]string{
		"Range":    "npt=0-",
		"RTP-Info": fmt.Sprintf("seq=%d;rtptime=%d", c.seq, c.rtpTime),
	}, nil, false)
	if err != nil {
		return fmt.Errorf("AirPlay2 RECORD Fehler: %w", err)
	}
	if code != 200 {
		return fmt.Errorf("AirPlay2 RECORD fehlgeschlagen: %d %s", code, reason)
	}
	return nil
}

func (c *Client) connectRAOP1() error {
	localCtrlPort := c.controlConn.LocalAddr().(*net.UDPAddr).Port
	localTimingPort := c.timingConn.LocalAddr().(*net.UDPAddr).Port

	// 1. OPTIONS
	challenge := make([]byte, 16)
	_, _ = rand.Read(challenge)
	code, reason, _, _, err := c.request("OPTIONS", "*", map[string]string{
		"Apple-Challenge": base64.RawStdEncoding.EncodeToString(challenge),
	}, nil, true)
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("OPTIONS fehlgeschlagen: %d %s", code, reason)
	}

	// 2. ANNOUNCE
	extraSDP := ""
	if c.cfg.Encrypt {
		pub, err := FetchPubKey(c.cfg.PubKeyPath)
		if err != nil {
			return err
		}
		encKey, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, c.aesKey, nil)
		if err != nil {
			return err
		}
		extraSDP = fmt.Sprintf(
			"a=rsaaeskey:%s\r\na=aesiv:%s\r\n",
			base64.RawStdEncoding.EncodeToString(encKey),
			base64.RawStdEncoding.EncodeToString(c.aesIV),
		)
	}
	sdp := fmt.Sprintf(
		"v=0\r\no=iTunes %s 0 IN IP4 %s\r\ns=iTunes\r\nc=IN IP4 %s\r\nt=0 0\r\n"+
			"m=audio 0 RTP/AVP 96\r\na=rtpmap:96 AppleLossless\r\n"+
			"a=fmtp:96 %d 0 16 40 10 14 2 255 0 0 %d\r\n%s",
		c.sessionID, c.localIP, c.cfg.Host, alac.FramesPerPacket, alac.SampleRate, extraSDP,
	)
	code, reason, _, _, err = c.request("ANNOUNCE", c.uri(), map[string]string{
		"Content-Type": "application/sdp",
	}, []byte(sdp), true)
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("ANNOUNCE fehlgeschlagen: %d %s", code, reason)
	}

	// 3. SETUP
	transport := fmt.Sprintf(
		"RTP/AVP/UDP;unicast;interleaved=0-1;mode=record;control_port=%d;timing_port=%d",
		localCtrlPort, localTimingPort,
	)
	code, reason, hdrs, _, err := c.request("SETUP", c.uri(), map[string]string{
		"Transport": transport,
	}, nil, true)
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("SETUP fehlgeschlagen: %d %s", code, reason)
	}

	c.rtspSession = hdrs.Get("Session")
	respTransport := hdrs.Get("Transport")
	ports := parsePorts(respTransport)
	if ports["server_port"] == 0 {
		return fmt.Errorf("kein server_port in SETUP-Antwort: %s", respTransport)
	}
	remoteIP := net.ParseIP(c.cfg.Host)
	c.serverAudioAddr = &net.UDPAddr{IP: remoteIP, Port: ports["server_port"]}
	if ports["control_port"] > 0 {
		c.serverControlAddr = &net.UDPAddr{IP: remoteIP, Port: ports["control_port"]}
	}

	// 4. RECORD
	code, reason, _, _, err = c.request("RECORD", c.uri(), map[string]string{
		"Range":    "npt=0-",
		"RTP-Info": fmt.Sprintf("seq=%d;rtptime=%d", c.seq, c.rtpTime),
	}, nil, true)
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("RECORD fehlgeschlagen: %d %s", code, reason)
	}
	return nil
}

// SetVolume sends SET_PARAMETER volume in dB.
func (c *Client) SetVolume(percent float64) error {
	c.cfg.Volume = percent
	if c.rtspConn == nil {
		return nil
	}
	db := VolumePercentToDB(percent)
	body := fmt.Sprintf("volume: %.6f\r\n", db)
	code, reason, _, _, err := c.request("SET_PARAMETER", c.uri(), map[string]string{
		"Content-Type": "text/parameters",
	}, []byte(body), !c.airplay2)
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("SET_PARAMETER fehlgeschlagen: %d %s", code, reason)
	}
	return nil
}

// Stats returns counters for sent audio packets, NTP timing replies, and retransmits.
func (c *Client) Stats() (packets, timingReplies, retransmits uint64) {
	return c.packetsSent.Load(), c.timingReplies.Load(), c.retransmitsSent.Load()
}

// SendPCMFrame encodes, encrypts (AirPlay 2 ChaCha20-Poly1305 or AirPlay 1 AES-128-CBC),
// and transmits one 352-frame PCM chunk.
func (c *Client) SendPCMFrame(pcmLE []byte) error {
	if !c.connected.Load() || c.audioConn == nil {
		return errors.New("nicht verbunden")
	}

	if !c.hasAnchor {
		c.anchorWall = time.Now()
		c.anchorRTP = c.rtpTime
		c.hasAnchor = true
		c.sendSync(true)
	}

	encoded, err := alac.EncodeVerbatim(pcmLE, alac.FramesPerPacket)
	if err != nil {
		return err
	}

	seq := c.seq
	var pkt []byte
	if c.airplay2 {
		// AirPlay 2 realtime RTP packet:
		//   header (12 bytes) || ChaCha20-Poly1305(plain, aad=header[4:12], nonce=0000||le64(cnt)) || le64(cnt)
		var hdr [12]byte
		hdr[0] = 0x80
		if c.firstPacket {
			hdr[1] = 0xE0
		} else {
			hdr[1] = 0x60
		}
		binary.BigEndian.PutUint16(hdr[2:4], seq)
		binary.BigEndian.PutUint32(hdr[4:8], c.rtpTime)
		binary.BigEndian.PutUint32(hdr[8:12], c.ssrc)

		var nonce [12]byte
		cnt := c.audioCounter
		c.audioCounter++
		binary.LittleEndian.PutUint64(nonce[4:], cnt)

		ct := c.audioAEAD.Seal(nil, nonce[:], encoded, hdr[4:12])
		pkt = make([]byte, 12+len(ct)+8)
		copy(pkt[:12], hdr[:])
		copy(pkt[12:12+len(ct)], ct)
		binary.LittleEndian.PutUint64(pkt[12+len(ct):], cnt)
	} else {
		payload := encoded
		if c.cfg.Encrypt {
			payload, err = alac.EncryptRAOP(encoded, c.aesKey, c.aesIV)
			if err != nil {
				return err
			}
		}
		pkt = BuildRTPPacket(seq, c.rtpTime, c.ssrc, payload, c.firstPacket)
	}
	c.firstPacket = false

	c.ringMu.Lock()
	if len(c.order) >= ringSize {
		old := c.order[0]
		c.order = c.order[1:]
		delete(c.ring, old)
	}
	c.order = append(c.order, seq)
	c.ring[seq] = pkt
	c.ringMu.Unlock()

	if _, err := c.audioConn.WriteToUDP(pkt, c.serverAudioAddr); err != nil {
		return err
	}
	c.packetsSent.Add(1)
	c.seq++
	c.rtpTime += alac.FramesPerPacket

	if time.Since(c.lastSyncTime) >= time.Second {
		c.sendSync(false)
	}
	return nil
}

// Close gracefully sends FLUSH and TEARDOWN and closes all sockets.
func (c *Client) Close() {
	c.connected.Store(false)
	c.stopOnce.Do(func() { close(c.stopCh) })

	if c.rtspConn != nil && (c.rtspSession != "" || c.airplay2) {
		_, _, _, _, _ = c.request("FLUSH", c.uri(), map[string]string{
			"RTP-Info": fmt.Sprintf("seq=%d;rtptime=%d", c.seq, c.rtpTime),
		}, nil, false)
		_, _, _, _, _ = c.request("TEARDOWN", c.uri(), nil, nil, false)
	}
	if c.eventConn != nil {
		_ = c.eventConn.Close()
		c.eventConn = nil
	}
	if c.rtspConn != nil {
		_ = c.rtspConn.Close()
		c.rtspConn = nil
	}
	if c.audioConn != nil {
		_ = c.audioConn.Close()
		c.audioConn = nil
	}
	if c.controlConn != nil {
		_ = c.controlConn.Close()
		c.controlConn = nil
	}
	if c.timingConn != nil {
		_ = c.timingConn.Close()
		c.timingConn = nil
	}
	c.wg.Wait()
}

func (c *Client) uri() string {
	return fmt.Sprintf("rtsp://%s/%s", c.localIP, c.sessionID)
}

func (c *Client) request(method, uri string, extra map[string]string, body []byte, allowRetry bool) (int, string, http.Header, []byte, error) {
	c.rtspMu.Lock()
	if c.rtspConn == nil {
		c.rtspMu.Unlock()
		return 0, "", nil, nil, errors.New("RTSP-Verbindung geschlossen")
	}
	_ = c.rtspConn.SetDeadline(time.Now().Add(c.cfg.Timeout))
	c.cseq++

	var b strings.Builder
	fmt.Fprintf(&b, "%s %s RTSP/1.0\r\n", method, uri)
	fmt.Fprintf(&b, "CSeq: %d\r\n", c.cseq)
	b.WriteString("User-Agent: AirPlay/366.0\r\n")
	fmt.Fprintf(&b, "Client-Instance: %s\r\n", c.clientInstance)
	fmt.Fprintf(&b, "DACP-ID: %s\r\n", c.dacpID)
	fmt.Fprintf(&b, "Active-Remote: %s\r\n", c.activeRemote)
	if c.rtspSession != "" {
		fmt.Fprintf(&b, "Session: %s\r\n", c.rtspSession)
	}
	for k, v := range extra {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	if c.authChallenge != "" && c.cfg.Password != "" {
		if auth := buildDigestAuth(method, uri, c.authChallenge, c.cfg.Password); auth != "" {
			fmt.Fprintf(&b, "Authorization: %s\r\n", auth)
		}
	}
	if len(body) > 0 {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")

	reqBytes := append([]byte(b.String()), body...)
	if _, err := c.rtspConn.Write(reqBytes); err != nil {
		c.rtspMu.Unlock()
		return 0, "", nil, nil, err
	}

	code, reason, hdrs, respBody, err := readRTSPResponse(c.rtspConn)
	c.rtspMu.Unlock()
	if err != nil {
		return 0, "", nil, nil, err
	}

	if code == 401 && allowRetry {
		if c.cfg.Password == "" {
			return code, reason, hdrs, respBody, errors.New("AirPort Express verlangt ein AirPlay-Passwort (--password)")
		}
		c.authChallenge = hdrs.Get("WWW-Authenticate")
		return c.request(method, uri, extra, body, false)
	}
	return code, reason, hdrs, respBody, nil
}

func readRTSPResponse(r io.Reader) (int, string, http.Header, []byte, error) {
	br := bufio.NewReader(r)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		return 0, "", nil, nil, err
	}
	parts := strings.SplitN(strings.TrimSpace(statusLine), " ", 3)
	code := 0
	reason := ""
	if len(parts) >= 2 {
		code, _ = strconv.Atoi(parts[1])
	}
	if len(parts) >= 3 {
		reason = parts[2]
	}

	hdrs := make(http.Header)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return 0, "", nil, nil, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		if idx := strings.IndexByte(line, ':'); idx > 0 {
			hdrs.Add(strings.TrimSpace(line[:idx]), strings.TrimSpace(line[idx+1:]))
		}
	}
	var body []byte
	if clStr := hdrs.Get("Content-Length"); clStr != "" {
		if cl, err := strconv.Atoi(clStr); err == nil && cl > 0 {
			body = make([]byte, cl)
			if _, err := io.ReadFull(br, body); err != nil {
				return code, reason, hdrs, body, err
			}
		}
	}
	return code, reason, hdrs, body, nil
}

func (c *Client) sendTimingRequest(addr *net.UDPAddr) {
	if c.timingConn == nil || addr == nil {
		return
	}
	sec, frac := ntpNow()
	req := make([]byte, 32)
	req[0] = 0x80
	req[1] = 0xD2
	binary.BigEndian.PutUint16(req[2:4], 7)
	binary.BigEndian.PutUint32(req[24:28], sec)
	binary.BigEndian.PutUint32(req[28:32], frac)
	_, _ = c.timingConn.WriteToUDP(req, addr)
}

func (c *Client) sendSync(first bool) {
	if c.controlConn == nil || c.serverControlAddr == nil {
		return
	}
	syncWall := time.Now()
	if c.hasAnchor {
		elapsedFrames := uint32(c.rtpTime - c.anchorRTP)
		expected := c.anchorWall.Add(time.Duration(elapsedFrames) * time.Second / alac.SampleRate)
		drift := syncWall.Sub(expected)
		if drift > 300*time.Millisecond || drift < -300*time.Millisecond {
			// Re-anchor cleanly after a long stall or OS sleep.
			c.anchorWall = syncWall
			c.anchorRTP = c.rtpTime
		} else {
			// Gently track hardware crystal drift without ±10 ms polling jitter.
			c.anchorWall = c.anchorWall.Add(drift / 20)
			syncWall = c.anchorWall.Add(time.Duration(elapsedFrames) * time.Second / alac.SampleRate)
		}
	}
	pkt := BuildSyncPacketAt(c.rtpTime, c.cfg.LatencyFrames, syncWall, first)
	if _, err := c.controlConn.WriteToUDP(pkt, c.serverControlAddr); err == nil {
		c.lastSyncTime = time.Now()
	}
}

func (c *Client) timingLoop() {
	defer c.wg.Done()
	buf := make([]byte, 128)
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		_ = c.timingConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, addr, err := c.timingConn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n < 32 || (buf[1]&0x7F) != 0x52 { // PT 0xD2
			continue
		}
		recvSec, recvFrac := ntpNow()
		sendSec, sendFrac := ntpNow()
		resp := make([]byte, 32)
		resp[0] = 0x80
		resp[1] = 0xD3
		binary.BigEndian.PutUint16(resp[2:4], 7)
		copy(resp[8:16], buf[24:32])
		binary.BigEndian.PutUint32(resp[16:20], recvSec)
		binary.BigEndian.PutUint32(resp[20:24], recvFrac)
		binary.BigEndian.PutUint32(resp[24:28], sendSec)
		binary.BigEndian.PutUint32(resp[28:32], sendFrac)
		if _, err := c.timingConn.WriteToUDP(resp, addr); err == nil {
			c.timingReplies.Add(1)
		}
	}
}

func (c *Client) controlLoop() {
	defer c.wg.Done()
	buf := make([]byte, 128)
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		_ = c.controlConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, _, err := c.controlConn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n < 8 || (buf[1]&0x7F) != 0x55 || c.serverControlAddr == nil { // PT 0xD5
			continue
		}
		firstSeq := binary.BigEndian.Uint16(buf[4:6])
		count := binary.BigEndian.Uint16(buf[6:8])
		c.ringMu.Lock()
		for i := uint16(0); i < count; i++ {
			reqSeq := firstSeq + i
			orig, ok := c.ring[reqSeq]
			if !ok {
				continue
			}
			resend := make([]byte, 4+len(orig))
			resend[0] = 0x80
			resend[1] = 0xD6
			binary.BigEndian.PutUint16(resend[2:4], reqSeq)
			copy(resend[4:], orig)
			if _, err := c.controlConn.WriteToUDP(resend, c.serverControlAddr); err == nil {
				c.retransmitsSent.Add(1)
			}
		}
		c.ringMu.Unlock()
	}
}

// BuildRTPPacket creates a 12-byte RTP header + payload.
func BuildRTPPacket(seq uint16, rtpTime, ssrc uint32, payload []byte, marker bool) []byte {
	pkt := make([]byte, 12+len(payload))
	pkt[0] = 0x80
	if marker {
		pkt[1] = 0xE0
	} else {
		pkt[1] = 0x60
	}
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	binary.BigEndian.PutUint32(pkt[4:8], rtpTime)
	binary.BigEndian.PutUint32(pkt[8:12], ssrc)
	copy(pkt[12:], payload)
	return pkt
}

// BuildSyncPacket creates a 20-byte RAOP sync packet (PT 0xD4) for the current wall clock.
func BuildSyncPacket(rtpTime, latencyFrames uint32, first bool) []byte {
	return BuildSyncPacketAt(rtpTime, latencyFrames, time.Now(), first)
}

// BuildSyncPacketAt creates a 20-byte RAOP sync packet (PT 0xD4) for the supplied wall clock.
func BuildSyncPacketAt(rtpTime, latencyFrames uint32, t time.Time, first bool) []byte {
	ntpSec, ntpFrac := ntpFromTime(t)
	pkt := make([]byte, 20)
	if first {
		pkt[0] = 0x90
	} else {
		pkt[0] = 0x80
	}
	pkt[1] = 0xD4
	binary.BigEndian.PutUint16(pkt[2:4], 7)
	binary.BigEndian.PutUint32(pkt[4:8], rtpTime-latencyFrames)
	binary.BigEndian.PutUint32(pkt[8:12], ntpSec)
	binary.BigEndian.PutUint32(pkt[12:16], ntpFrac)
	binary.BigEndian.PutUint32(pkt[16:20], rtpTime)
	return pkt
}

func ntpNow() (uint32, uint32) {
	return ntpFromTime(time.Now())
}

func ntpFromTime(t time.Time) (uint32, uint32) {
	sec := uint32(t.Unix() + ntpEpochOffset)
	frac := uint32((uint64(t.Nanosecond()) << 32) / 1e9)
	return sec, frac
}

func parsePorts(transport string) map[string]int {
	res := make(map[string]int)
	for _, m := range portPattern.FindAllStringSubmatch(transport, -1) {
		if p, err := strconv.Atoi(m[2]); err == nil {
			res[m[1]] = p
		}
	}
	return res
}

func buildDigestAuth(method, uri, wwwAuth, password string) string {
	rm := realmPattern.FindStringSubmatch(wwwAuth)
	nm := noncePattern.FindStringSubmatch(wwwAuth)
	if len(rm) < 2 || len(nm) < 2 {
		return ""
	}
	const user = "iTunes"
	ha1 := md5Hex(fmt.Sprintf("%s:%s:%s", user, rm[1], password))
	ha2 := md5Hex(fmt.Sprintf("%s:%s", method, uri))
	resp := md5Hex(fmt.Sprintf("%s:%s:%s", ha1, nm[1], ha2))
	return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`,
		user, rm[1], nm[1], uri, resp)
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func asInt(v any) int {
	switch n := v.(type) {
	case uint64:
		return int(n)
	case int64:
		return int(n)
	case int:
		return n
	default:
		return 0
	}
}
