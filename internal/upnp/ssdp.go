package upnp

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	ssdpMulticastAddr  = "239.255.255.250:1900"
	ssdpMaxAge         = 1800
	ssdpMulticastTTL   = 4
	ssdpNotifyInterval = 30 * time.Second
)

var ssdpTargets = []string{
	"upnp:rootdevice",
	DeviceTypeMediaRenderer,
	ServiceAVTransport,
	ServiceRenderingControl,
	ServiceConnectionManager,
}

type ssdpResponder struct {
	mu             sync.RWMutex
	udn            string
	friendlyName   string
	httpPort       int
	sdmLinkHdr     string
	notifyOnUpdate bool
	serverUA       string
	bootID         int64
	logger         *slog.Logger
}

func newSSDPResponder(cfg Config, httpPort int, logger *slog.Logger) *ssdpResponder {
	return &ssdpResponder{
		udn:          cfg.UDN,
		friendlyName: sanitizeSSDPHeader(cfg.FriendlyName),
		httpPort:     httpPort,
		sdmLinkHdr:   cfg.SDMLink.HeaderValue(),
		serverUA:     fmt.Sprintf("%s/%s UPnP/1.1 sdm-ctl/1.0", runtime.GOOS, runtime.GOARCH),
		bootID:       time.Now().Unix(),
		logger:       logger,
	}
}

func sanitizeSSDPHeader(v string) string {
	v = strings.ReplaceAll(v, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	return strings.TrimSpace(v)
}

func (s *ssdpResponder) UpdateSDMLinkHeader(hdr string) {
	s.mu.Lock()
	changed := s.sdmLinkHdr != hdr
	s.sdmLinkHdr = hdr
	doNotify := changed && s.notifyOnUpdate
	s.mu.Unlock()
	if !doNotify {
		return
	}
	if maddr, err := net.ResolveUDPAddr("udp4", ssdpMulticastAddr); err == nil {
		go s.sendNotifyAll(maddr, "ssdp:alive")
	}
}

func (s *ssdpResponder) extraHeaders() string {
	s.mu.RLock()
	hdr := s.sdmLinkHdr
	s.mu.RUnlock()
	if hdr == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("X-SDM-LINK: ")
	b.WriteString(hdr)
	b.WriteString("\r\n")
	if s.friendlyName != "" {
		b.WriteString("X-SDM-LINK-NAME: ")
		b.WriteString(s.friendlyName)
		b.WriteString("\r\n")
	}
	return b.String()
}

func (s *ssdpResponder) activeTargets() []string {
	s.mu.RLock()
	hdr := s.sdmLinkHdr
	s.mu.RUnlock()
	if hdr == "" {
		return ssdpTargets
	}
	out := make([]string, 0, len(ssdpTargets)+1)
	out = append(out, ssdpTargets...)
	out = append(out, ServiceSDMLink)
	return out
}

// Run starts the SSDP multicast listener and periodic alive announcer until ctx is cancelled.
func (s *ssdpResponder) Run(ctx context.Context) {
	maddr, err := net.ResolveUDPAddr("udp4", ssdpMulticastAddr)
	if err != nil {
		s.logger.Warn("ssdp resolve multicast addr failed", "err", err)
		return
	}

	conns := s.openMulticastListeners(maddr)
	if len(conns) == 0 {
		s.logger.Warn("ssdp could not bind multicast listener on any interface; UPnP discovery disabled")
		return
	}
	defer func() {
		s.sendNotifyAll(maddr, "ssdp:byebye")
		for _, c := range conns {
			_ = c.Close()
		}
	}()

	for _, conn := range conns {
		go s.serveConn(ctx, conn)
	}

	// Send initial alive announcements twice (per UPnP DA 1.1 spec for UDP reliability).
	s.sendNotifyAll(maddr, "ssdp:alive")
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(1500 * time.Millisecond):
			s.sendNotifyAll(maddr, "ssdp:alive")
		}
	}()

	// Frequent 30s NOTIFY ssdp:alive ensures passive listeners (Home Assistant, Audirvana,
	// BubbleUPnP, SSDP relays across VLANs) pick up the renderer quickly even after network hiccups.
	ticker := time.NewTicker(ssdpNotifyInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sendNotifyAll(maddr, "ssdp:alive")
		}
	}
}

func (s *ssdpResponder) openMulticastListeners(maddr *net.UDPAddr) []*net.UDPConn {
	var conns []*net.UDPConn
	ifaces, err := net.Interfaces()
	if err == nil {
		for i := range ifaces {
			iface := &ifaces[i]
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			c, err := net.ListenMulticastUDP("udp4", iface, maddr)
			if err != nil {
				continue
			}
			_ = c.SetReadBuffer(65536)
			conns = append(conns, c)
		}
	}
	if len(conns) == 0 {
		if c, err := net.ListenMulticastUDP("udp4", nil, maddr); err == nil {
			_ = c.SetReadBuffer(65536)
			conns = append(conns, c)
		}
	}
	return conns
}

func (s *ssdpResponder) serveConn(ctx context.Context, conn *net.UDPConn) {
	buf := make([]byte, 4096)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		// Copy payload and respond asynchronously so paced replies never block incoming M-SEARCH packets.
		pkt := append([]byte(nil), buf[:n]...)
		peer := *src
		go s.handlePacket(ctx, pkt, &peer)
	}
}

func (s *ssdpResponder) handlePacket(ctx context.Context, pkt []byte, src *net.UDPAddr) {
	scanner := bufio.NewScanner(bytes.NewReader(pkt))
	if !scanner.Scan() {
		return
	}
	firstLine := strings.TrimSpace(scanner.Text())
	if !strings.HasPrefix(strings.ToUpper(firstLine), "M-SEARCH ") {
		return
	}

	var st, man string
	mx := 1
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			break
		}
		if idx := strings.IndexByte(line, ':'); idx > 0 {
			k := strings.ToUpper(strings.TrimSpace(line[:idx]))
			v := strings.TrimSpace(line[idx+1:])
			switch k {
			case "ST":
				st = v
			case "MAN":
				man = v
			case "MX":
				if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
					mx = parsed
				}
			}
		}
	}

	if !strings.Contains(strings.ToLower(man), "ssdp:discover") || st == "" {
		return
	}

	targets := s.matchingTargets(st)
	if len(targets) == 0 {
		return
	}

	localIP := localIPForPeer(src.IP)
	if localIP == "" {
		return
	}
	location := fmt.Sprintf("http://%s:%d/upnp/description.xml", localIP, s.httpPort)

	// Small randomized UPnP MX delay (15..90ms) reduces collisions in relays and Wi-Fi APs.
	maxJitterMs := 90
	if mx == 1 {
		maxJitterMs = 50
	}
	delay := time.Duration(15+rand.Intn(maxJitterMs)) * time.Millisecond
	select {
	case <-ctx.Done():
		return
	case <-time.After(delay):
	}

	respConn, err := net.DialUDP("udp4", nil, src)
	if err != nil {
		return
	}
	defer respConn.Close()

	// Strict HTTP/1.1 GMT date format (required by UPnP DA 1.1).
	dateHdr := time.Now().UTC().Format(http.TimeFormat)
	extraHdrs := s.extraHeaders()
	for i, target := range targets {
		if i > 0 {
			// Gentle 12ms spacing prevents UDP burst drops in cross-VLAN SSDP relays.
			select {
			case <-ctx.Done():
				return
			case <-time.After(12 * time.Millisecond):
			}
		}
		usn := s.usnFor(target)
		msg := fmt.Sprintf(
			"HTTP/1.1 200 OK\r\n"+
				"CACHE-CONTROL: max-age=%d\r\n"+
				"DATE: %s\r\n"+
				"EXT:\r\n"+
				"LOCATION: %s\r\n"+
				"SERVER: %s\r\n"+
				"ST: %s\r\n"+
				"USN: %s\r\n"+
				"%s"+
				"BOOTID.UPNP.ORG: %d\r\n"+
				"CONFIGID.UPNP.ORG: 1\r\n\r\n",
			ssdpMaxAge, dateHdr, location, s.serverUA, target, usn, extraHdrs, s.bootID,
		)
		_, _ = respConn.Write([]byte(msg))
	}
}

func (s *ssdpResponder) matchingTargets(st string) []string {
	active := s.activeTargets()
	if strings.EqualFold(st, "ssdp:all") {
		all := make([]string, 0, len(active)+1)
		all = append(all, s.udn)
		all = append(all, active...)
		return all
	}
	if strings.EqualFold(st, s.udn) {
		return []string{s.udn}
	}
	for _, t := range active {
		if strings.EqualFold(st, t) {
			return []string{t}
		}
	}
	// Compatibility for clients specifically searching for MediaRenderer:2.
	if strings.EqualFold(st, "urn:schemas-upnp-org:device:MediaRenderer:2") {
		return []string{DeviceTypeMediaRenderer}
	}
	return nil
}

func (s *ssdpResponder) sendNotifyAll(maddr *net.UDPAddr, nts string) {
	ips := localLANIPv4s()
	if len(ips) == 0 {
		return
	}
	allTargets := append([]string{s.udn}, s.activeTargets()...)
	dateHdr := time.Now().UTC().Format(http.TimeFormat)
	extraHdrs := s.extraHeaders()

	for _, ip := range ips {
		laddr := &net.UDPAddr{IP: net.ParseIP(ip), Port: 0}
		conn, err := net.DialUDP("udp4", laddr, maddr)
		if err != nil {
			continue
		}
		setMulticastTTL(conn, ssdpMulticastTTL)
		location := fmt.Sprintf("http://%s:%d/upnp/description.xml", ip, s.httpPort)
		for i, nt := range allTargets {
			if i > 0 && nts == "ssdp:alive" {
				time.Sleep(15 * time.Millisecond)
			}
			usn := s.usnFor(nt)
			var msg string
			if nts == "ssdp:alive" {
				msg = fmt.Sprintf(
					"NOTIFY * HTTP/1.1\r\n"+
						"HOST: %s\r\n"+
						"CACHE-CONTROL: max-age=%d\r\n"+
						"DATE: %s\r\n"+
						"LOCATION: %s\r\n"+
						"NT: %s\r\n"+
						"NTS: ssdp:alive\r\n"+
						"SERVER: %s\r\n"+
						"USN: %s\r\n"+
						"%s"+
						"BOOTID.UPNP.ORG: %d\r\n"+
						"CONFIGID.UPNP.ORG: 1\r\n\r\n",
					ssdpMulticastAddr, ssdpMaxAge, dateHdr, location, nt, s.serverUA, usn, extraHdrs, s.bootID,
				)
			} else {
				msg = fmt.Sprintf(
					"NOTIFY * HTTP/1.1\r\n"+
						"HOST: %s\r\n"+
						"NT: %s\r\n"+
						"NTS: ssdp:byebye\r\n"+
						"USN: %s\r\n"+
						"BOOTID.UPNP.ORG: %d\r\n"+
						"CONFIGID.UPNP.ORG: 1\r\n\r\n",
					ssdpMulticastAddr, nt, usn, s.bootID,
				)
			}
			_, _ = conn.Write([]byte(msg))
		}
		_ = conn.Close()
	}
}

func setMulticastTTL(conn *net.UDPConn, ttl int) {
	rc, err := conn.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, ttl)
	})
}

func (s *ssdpResponder) usnFor(target string) string {
	if target == s.udn {
		return s.udn
	}
	return s.udn + "::" + target
}

func localIPForPeer(peer net.IP) string {
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: peer, Port: 1900})
	if err == nil {
		defer conn.Close()
		if la, ok := conn.LocalAddr().(*net.UDPAddr); ok && la.IP != nil && !la.IP.IsLoopback() {
			return la.IP.String()
		}
	}
	ips := localLANIPv4s()
	if len(ips) > 0 {
		return ips[0]
	}
	return ""
}

func localLANIPv4s() []string {
	var ips []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			ips = append(ips, v4.String())
		}
	}
	return ips
}
