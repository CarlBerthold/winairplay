// Package discovery locates AirPlay / RAOP receivers (e.g. AirPort Express)
// via mDNS with an automatic fast LAN subnet fallback for Windows Firewall /
// multi-adapter setups (Public Wi-Fi, Tailscale, WSL, Docker).
package discovery

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grandcat/zeroconf"
	"howett.net/plist"
)

const ServiceType = "_raop._tcp"

// Device represents a discovered AirPlay / RAOP receiver.
type Device struct {
	Name             string
	Host             string
	Port             int
	MAC              string
	PasswordRequired bool
}

func (d Device) Display() string {
	pw := ""
	if d.PasswordRequired {
		pw = " [Passwort]"
	}
	return fmt.Sprintf("%s (%s:%d)%s", d.Name, d.Host, d.Port, pw)
}

// ParseServiceName splits "<MAC>@<Friendly Name>" into (mac, name).
func ParseServiceName(instance string) (string, string) {
	instance = strings.TrimSuffix(instance, "._raop._tcp.local.")
	instance = strings.Trim(instance, ".")
	if idx := strings.IndexByte(instance, '@'); idx >= 0 {
		return strings.TrimSpace(instance[:idx]), strings.TrimSpace(instance[idx+1:])
	}
	return "", strings.TrimSpace(instance)
}

// Discover searches the LAN via mDNS first, then falls back to probing local
// /24 subnets on AirPlay ports (7000, 5000) so discovery still works even when
// Windows Firewall blocks mDNS on Public Wi-Fi or virtual adapters interfere.
func Discover(timeout time.Duration) ([]Device, error) {
	devices := discoverMDNS(timeout)
	if len(devices) > 0 {
		return devices, nil
	}
	return discoverLANFallback(1200 * time.Millisecond), nil
}

func discoverMDNS(timeout time.Duration) []Device {
	var (
		mu    sync.Mutex
		found = make(map[string]Device)
	)

	// Try querying on physical LAN/WLAN interfaces explicitly if possible.
	ifaces := candidateLANInterfaces()
	if len(ifaces) == 0 {
		ifaces = []net.Interface{{}}
	}

	var wg sync.WaitGroup
	for _, iface := range ifaces {
		wg.Add(1)
		go func(ifc net.Interface) {
			defer wg.Done()
			var opts []zeroconf.ClientOption
			if ifc.Name != "" {
				opts = append(opts, zeroconf.SelectIfaces([]net.Interface{ifc}))
			}
			resolver, err := zeroconf.NewResolver(opts...)
			if err != nil {
				return
			}
			entries := make(chan *zeroconf.ServiceEntry, 16)
			done := make(chan struct{})
			go func() {
				defer close(done)
				for entry := range entries {
					if len(entry.AddrIPv4) == 0 {
						continue
					}
					host := entry.AddrIPv4[0].String()
					port := entry.Port
					if port == 0 {
						port = 5000
					}
					mac, name := ParseServiceName(entry.Instance)
					if name == "" {
						name = host
					}
					pw := false
					for _, txt := range entry.Text {
						if strings.HasPrefix(strings.ToLower(txt), "pw=") {
							val := strings.ToLower(txt[3:])
							pw = val == "true" || val == "1" || val == "yes"
						}
					}
					key := fmt.Sprintf("%s:%d", host, port)
					mu.Lock()
					found[key] = Device{
						Name:             name,
						Host:             host,
						Port:             port,
						MAC:              mac,
						PasswordRequired: pw,
					}
					mu.Unlock()
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			_ = resolver.Browse(ctx, ServiceType, "local.", entries)
			<-ctx.Done()
			<-done
		}(iface)
	}
	wg.Wait()

	return sortedDevices(found)
}

func discoverLANFallback(perHostTimeout time.Duration) []Device {
	prefixes := localIPv4Prefixes()
	if len(prefixes) == 0 {
		return nil
	}

	var (
		mu    sync.Mutex
		found = make(map[string]Device)
		sem   = make(chan struct{}, 96)
		wg    sync.WaitGroup
	)

	for _, prefix := range prefixes {
		for hostNum := 1; hostNum <= 254; hostNum++ {
			ip := fmt.Sprintf("%s.%d", prefix, hostNum)
			for _, port := range []int{7000, 5000} {
				wg.Add(1)
				sem <- struct{}{}
				go func(ip string, port int) {
					defer wg.Done()
					defer func() { <-sem }()
					dev, ok := probeAirPlayHost(ip, port, perHostTimeout)
					if !ok {
						return
					}
					key := fmt.Sprintf("%s:%d", dev.Host, dev.Port)
					mu.Lock()
					found[key] = dev
					mu.Unlock()
				}(ip, port)
			}
		}
	}
	wg.Wait()
	return sortedDevices(found)
}

func probeAirPlayHost(ip string, port int, timeout time.Duration) (Device, bool) {
	addr := net.JoinHostPort(ip, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return Device{}, false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	// Query GET /info to confirm AirTunes/AirPlay and get the friendly name.
	_, err = conn.Write([]byte("GET /info RTSP/1.0\r\nCSeq: 1\r\nUser-Agent: AirPlay/366.0\r\n\r\n"))
	if err != nil {
		return Device{}, false
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(statusLine, "RTSP/1.0") {
		return Device{}, false
	}

	serverHdr := ""
	contentLen := 0
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			break
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		low := strings.ToLower(line)
		if strings.HasPrefix(low, "server:") {
			serverHdr = strings.TrimSpace(line[7:])
		} else if strings.HasPrefix(low, "content-length:") {
			contentLen, _ = strconv.Atoi(strings.TrimSpace(line[15:]))
		}
	}

	if !strings.Contains(strings.ToLower(serverHdr), "airtunes") && !strings.Contains(strings.ToLower(serverHdr), "airplay") {
		return Device{}, false
	}

	dev := Device{
		Name: ip,
		Host: ip,
		Port: port,
	}

	if contentLen > 0 && contentLen < 65536 {
		body := make([]byte, contentLen)
		if _, err := io.ReadFull(br, body); err == nil {
			var info map[string]any
			if _, err := plist.Unmarshal(body, &info); err == nil {
				if name, ok := info["name"].(string); ok && name != "" {
					dev.Name = name
				}
				if mac, ok := info["deviceID"].(string); ok {
					dev.MAC = mac
				}
			}
		}
	}
	return dev, true
}

func candidateLANInterfaces() []net.Interface {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.Interface
	for _, ifc := range all {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagMulticast == 0 {
			continue
		}
		low := strings.ToLower(ifc.Name)
		if strings.Contains(low, "tailscale") || strings.Contains(low, "vethernet") ||
			strings.Contains(low, "docker") || strings.Contains(low, "wsl") ||
			strings.Contains(low, "loopback") || strings.Contains(low, "vmware") ||
			strings.Contains(low, "virtualbox") {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || isIgnoredPrivateIP(ip4) {
				continue
			}
			out = append(out, ifc)
			break
		}
	}
	return out
}

func localIPv4Prefixes() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var preferred []string
	var secondary []string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		low := strings.ToLower(ifc.Name)
		if strings.Contains(low, "tailscale") || strings.Contains(low, "vethernet") ||
			strings.Contains(low, "docker") || strings.Contains(low, "wsl") {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || isIgnoredPrivateIP(ip4) {
				continue
			}
			prefix := fmt.Sprintf("%d.%d.%d", ip4[0], ip4[1], ip4[2])
			if seen[prefix] {
				continue
			}
			seen[prefix] = true
			if ip4[0] == 192 && ip4[1] == 168 {
				preferred = append(preferred, prefix)
			} else {
				secondary = append(secondary, prefix)
			}
		}
	}
	if len(preferred) > 0 {
		return preferred
	}
	return secondary
}

func isIgnoredPrivateIP(ip4 net.IP) bool {
	if ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
		return true
	}
	// Ignore Tailscale CGNAT (100.64.0.0/10)
	if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
		return true
	}
	return false
}

func sortedDevices(found map[string]Device) []Device {
	devices := make([]Device, 0, len(found))
	for _, d := range found {
		devices = append(devices, d)
	}
	sort.Slice(devices, func(i, j int) bool {
		li, lj := strings.ToLower(devices[i].Name), strings.ToLower(devices[j].Name)
		if li != lj {
			return li < lj
		}
		return devices[i].Host < devices[j].Host
	})
	return devices
}
