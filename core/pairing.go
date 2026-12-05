package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math/big"
	"net"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

// MDNSService represents a discovered ADB mDNS endpoint returned by `adb mdns services`.
type MDNSService struct {
	Name    string `json:"name"`    // Instance name (e.g. studio-XXXXXXXX or adb-<serial>-...)
	Type    string `json:"type"`    // Service type: _adb-tls-pairing._tcp or _adb-tls-connect._tcp
	Address string `json:"address"` // Advertised IP:port endpoint
}

// PairingSession tracks an active Android 11+ QR Wireless Debugging pairing flow.
// QR payloads follow Android's `WIFI:T:ADB;S:<serviceName>;P:<password>;;` format.
type PairingSession struct {
	ServiceName  string    `json:"serviceName"`          // Ephemeral mDNS pairing service name
	Password     string    `json:"password"`             // Ephemeral 8-character pairing PIN
	Payload      string    `json:"payload"`              // Raw QR payload string
	QRText       string    `json:"qrText"`               // ASCII/UTF-8 QR block rendering for TUI display
	QRPNGDataURL string    `json:"qrPngDataUrl"`         // Base64 PNG data URI for web dashboard display
	Status        string    `json:"status"`                  // Lifecycle state: "waiting", "connecting", "paired", "error", or "cancelled"
	Message       string    `json:"message"`                 // Human-readable status or error message
	PairedAddr    string    `json:"pairedAddr,omitempty"`    // Paired IP:port once pairing succeeds
	Connected     bool      `json:"connected"`               // True once `adb connect` succeeded and device is ready
	ConnectedAddr string    `json:"connectedAddr,omitempty"` // Active `_adb-tls-connect` IP:port once connected
	CreatedAt     time.Time `json:"createdAt"`               // Session creation timestamp

	cancel context.CancelFunc
}

func randomAlphaNum(n int) string {
	const chars = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, n)
	for i := range b {
		idx, _ := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		b[i] = chars[idx.Int64()]
	}
	return string(b)
}

// DiscoverMDNS lists active `_adb-tls-pairing._tcp` and `_adb-tls-connect._tcp` services.
func (e *Engine) DiscoverMDNS(ctx context.Context) ([]MDNSService, error) {
	out, err := e.RunADB(ctx, "mdns", "services")
	if err != nil {
		return nil, err
	}
	var services []MDNSService
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "List of") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			services = append(services, MDNSService{
				Name:    fields[0],
				Type:    fields[1],
				Address: fields[2],
			})
		}
	}
	return services, nil
}

// StartQRPairing creates a fresh Android 11+ Wireless Debugging QR session and
// watches mDNS in the background to auto-pair the moment the user scans it.
func (e *Engine) StartQRPairing(parentCtx context.Context) (*PairingSession, error) {
	serviceName := "studio-" + randomAlphaNum(8)
	password := randomAlphaNum(8)
	payload := fmt.Sprintf("WIFI:T:ADB;S:%s;P:%s;;", serviceName, password)

	qr, err := qrcode.New(payload, qrcode.Medium)
	if err != nil {
		return nil, fmt.Errorf("failed to generate QR code: %w", err)
	}
	pngBytes, err := qr.PNG(280)
	if err != nil {
		return nil, fmt.Errorf("failed to encode QR PNG: %w", err)
	}

	ctx, cancel := context.WithTimeout(parentCtx, 3*time.Minute)
	session := &PairingSession{
		ServiceName:  serviceName,
		Password:     password,
		Payload:      payload,
		QRText:       qr.ToSmallString(false),
		QRPNGDataURL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
		Status:       "waiting",
		Message:      "On your phone: Developer options -> Wireless debugging -> Pair device with QR code",
		CreatedAt:    time.Now(),
		cancel:       cancel,
	}

	e.mu.Lock()
	if e.activePairing != nil && e.activePairing.cancel != nil {
		e.activePairing.cancel()
	}
	e.activePairing = session
	e.mu.Unlock()

	go e.watchQRPairing(ctx, session)
	return session, nil
}

func (e *Engine) watchQRPairing(ctx context.Context, session *PairingSession) {
	ticker := time.NewTicker(1200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			e.mu.Lock()
			if session.Status == "waiting" {
				session.Status = "cancelled"
				session.Message = "Pairing session timed out. Generate a fresh QR code to try again."
			}
			e.mu.Unlock()
			return
		case <-ticker.C:
			services, err := e.DiscoverMDNS(ctx)
			if err != nil {
				continue
			}
			for _, svc := range services {
				if strings.Contains(svc.Type, "_adb-tls-pairing") && svc.Name == session.ServiceName {
					out, pairErr := e.RunADB(ctx, "pair", svc.Address, session.Password)
					if pairErr != nil {
						e.mu.Lock()
						session.Status = "error"
						session.Message = fmt.Sprintf("Pairing failed (%s): %s", svc.Address, out)
						e.mu.Unlock()
						return
					}

					e.mu.Lock()
					session.Status = "connecting"
					session.PairedAddr = svc.Address
					session.Message = fmt.Sprintf("Paired with %s — discovering Wireless ADB port...", svc.Address)
					e.mu.Unlock()

					connectCtx, connectCancel := context.WithTimeout(context.Background(), 10*time.Second)
					connectedAddr, connErr := e.autoConnectAfterPair(connectCtx, svc.Address)
					connectCancel()

					e.mu.Lock()
					session.Status = "paired"
					if connErr == nil && connectedAddr != "" {
						session.Connected = true
						session.ConnectedAddr = connectedAddr
						session.PairedAddr = connectedAddr
						session.Message = fmt.Sprintf("Paired & connected to %s!", connectedAddr)
					} else {
						session.Connected = false
						session.Message = fmt.Sprintf("Paired with %s, but could not auto-discover the connect port. Enter the IP:Port from Wireless debugging to connect.", svc.Address)
					}
					e.mu.Unlock()
					return
				}
			}
		}
	}
}

// GetPairingSession returns a snapshot of the active QR pairing session, if any.
func (e *Engine) GetPairingSession() *PairingSession {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.activePairing == nil {
		return nil
	}
	cp := *e.activePairing
	cp.cancel = nil
	return &cp
}

// buildMDNSPTRQuery builds a DNS PTR query for `_adb-tls-connect._tcp.local.`
// with the QU (unicast-response) bit set so Android responds directly over UDP
// even when multicast mDNS is filtered by Wi-Fi or Windows Firewall.
func buildMDNSPTRQuery() []byte {
	return []byte{
		0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		16, '_', 'a', 'd', 'b', '-', 't', 'l', 's', '-', 'c', 'o', 'n', 'n', 'e', 'c', 't',
		4, '_', 't', 'c', 'p',
		5, 'l', 'o', 'c', 'a', 'l', 0x00,
		0x00, 0x0c, // QTYPE = PTR (12)
		0x80, 0x01, // QCLASS = IN (1) | QU (0x8000)
	}
}

// skipDNSName advances offset past a DNS name (handling compression pointers).
func skipDNSName(pkt []byte, off int) (int, bool) {
	n := len(pkt)
	for off < n {
		l := int(pkt[off])
		if l == 0 {
			return off + 1, true
		}
		if l&0xC0 == 0xC0 {
			if off+1 >= n {
				return 0, false
			}
			return off + 2, true
		}
		off += 1 + l
	}
	return 0, false
}

// parseSRVPortFromMDNS extracts the first SRV record (TYPE 33) port from an mDNS response.
func parseSRVPortFromMDNS(pkt []byte) (int, bool) {
	if len(pkt) < 12 {
		return 0, false
	}
	qdCount := int(binary.BigEndian.Uint16(pkt[4:6]))
	anCount := int(binary.BigEndian.Uint16(pkt[6:8]))
	nsCount := int(binary.BigEndian.Uint16(pkt[8:10]))
	arCount := int(binary.BigEndian.Uint16(pkt[10:12]))

	off := 12
	for i := 0; i < qdCount; i++ {
		var ok bool
		off, ok = skipDNSName(pkt, off)
		if !ok || off+4 > len(pkt) {
			return 0, false
		}
		off += 4 // QTYPE + QCLASS
	}

	totalRRs := anCount + nsCount + arCount
	for i := 0; i < totalRRs; i++ {
		var ok bool
		off, ok = skipDNSName(pkt, off)
		if !ok || off+10 > len(pkt) {
			return 0, false
		}
		rrType := binary.BigEndian.Uint16(pkt[off : off+2])
		rdLen := int(binary.BigEndian.Uint16(pkt[off+8 : off+10]))
		off += 10
		if off+rdLen > len(pkt) {
			return 0, false
		}
		// SRV record (type 33): priority(2) + weight(2) + port(2) + target(...)
		if rrType == 33 && rdLen >= 6 {
			port := int(binary.BigEndian.Uint16(pkt[off+4 : off+6]))
			if port > 0 {
				return port, true
			}
		}
		off += rdLen
	}
	return 0, false
}

// queryUnicastMDNSConnectPort sends a direct unicast mDNS PTR query to `<ip>:5353`
// to discover the device's `_adb-tls-connect._tcp` port in milliseconds without
// relying on Wi-Fi multicast delivery or ADB's passive Openscreen cache.
func queryUnicastMDNSConnectPort(ctx context.Context, ip string) (int, error) {
	if strings.TrimSpace(ip) == "" {
		return 0, fmt.Errorf("empty device IP")
	}
	d := net.Dialer{Timeout: 1500 * time.Millisecond}
	conn, err := d.DialContext(ctx, "udp", net.JoinHostPort(ip, "5353"))
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	deadline := time.Now().Add(1500 * time.Millisecond)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	if _, err := conn.Write(buildMDNSPTRQuery()); err != nil {
		return 0, err
	}

	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return 0, err
	}
	port, ok := parseSRVPortFromMDNS(buf[:n])
	if !ok {
		return 0, fmt.Errorf("no SRV port found in mDNS reply from %s", ip)
	}
	return port, nil
}

// autoConnectAfterPair bridges Android 11+'s two-step wireless flow:
// `adb pair` only establishes TLS trust on the ephemeral pairing port, so we
// discover the device's `_adb-tls-connect._tcp` port (via direct unicast mDNS
// to the paired IP first, then `adb mdns services`) and run `adb connect`.
func (e *Engine) autoConnectAfterPair(ctx context.Context, pairedAddr string) (string, error) {
	pairedIP, _, _ := net.SplitHostPort(strings.TrimSpace(pairedAddr))
	ticker := time.NewTicker(750 * time.Millisecond)
	defer ticker.Stop()

	tryOnce := func() (string, bool) {
		// 1. Check if ADB already auto-connected the wireless device
		if devs, err := e.ListDevices(ctx); err == nil {
			for _, d := range devs {
				if d.State == "device" && d.Transport == "wireless" {
					if pairedIP == "" || strings.Contains(d.Serial, pairedIP) || strings.Contains(d.Serial, "_adb-tls-connect") {
						return d.Serial, true
					}
				}
			}
		}

		// 2. Direct unicast mDNS query to <pairedIP>:5353 (bypasses Wi-Fi multicast drops)
		var targetAddr string
		if pairedIP != "" {
			if port, err := queryUnicastMDNSConnectPort(ctx, pairedIP); err == nil && port > 0 {
				targetAddr = net.JoinHostPort(pairedIP, fmt.Sprintf("%d", port))
			}
		}

		// 3. Fallback to `adb mdns services` for `_adb-tls-connect._tcp`
		if targetAddr == "" {
			if services, err := e.DiscoverMDNS(ctx); err == nil {
				var fallbackAddr string
				for _, svc := range services {
					if !strings.Contains(svc.Type, "_adb-tls-connect") {
						continue
					}
					svcIP, _, _ := net.SplitHostPort(svc.Address)
					if pairedIP != "" && svcIP == pairedIP {
						targetAddr = svc.Address
						break
					}
					if fallbackAddr == "" {
						fallbackAddr = svc.Address
					}
				}
				if targetAddr == "" {
					targetAddr = fallbackAddr
				}
			}
		}
		if targetAddr == "" {
			return "", false
		}

		out, err := e.RunADB(ctx, "connect", targetAddr)
		if err == nil && (strings.Contains(strings.ToLower(out), "connected to") || strings.Contains(strings.ToLower(out), "already connected")) {
			return targetAddr, true
		}
		return "", false
	}

	if addr, ok := tryOnce(); ok {
		return addr, nil
	}
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
			if addr, ok := tryOnce(); ok {
				return addr, nil
			}
		}
	}
}

// PairWithCode pairs directly using a phone's IP:port and 6-digit pairing code,
// then automatically discovers and connects to the device's `_adb-tls-connect` port.
func (e *Engine) PairWithCode(ctx context.Context, hostPort, code string) (string, error) {
	addr := strings.TrimSpace(hostPort)
	out, err := e.RunADB(ctx, "pair", addr, strings.TrimSpace(code))
	if err != nil {
		return out, fmt.Errorf("adb pair failed: %w (%s)", err, out)
	}
	connectCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if connectedAddr, connErr := e.autoConnectAfterPair(connectCtx, addr); connErr == nil && connectedAddr != "" {
		return fmt.Sprintf("%s (connected to %s)", strings.TrimSpace(out), connectedAddr), nil
	}
	return out, nil
}
