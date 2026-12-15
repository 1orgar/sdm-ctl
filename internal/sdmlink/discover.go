package sdmlink

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// SSDPSearchTarget is the dedicated UPnP SSDP Search Target (ST / NT) advertised by SDM-Link endpoints.
	SSDPSearchTarget  = "urn:sdm-lab:service:SDMLink:1"
	ssdpMulticastAddr = "239.255.255.250:1900"
)

// DiscoveredEndpoint describes an SDM-Link receiver discovered via UPnP SSDP (`X-SDM-LINK`).
type DiscoveredEndpoint struct {
	Host        string
	Port        int // TCP control / fallback port
	UDPPort     int // Isochronous UDP audio port
	Name        string
	Version     string
	UDPIso      bool
	MTU         int
	MaxDSD      int
	MaxPCM      int
	LocationURL string
	USN         string
}

// Addr returns "Host:Port" ready for SendOptions.TargetAddr.
func (e DiscoveredEndpoint) Addr() string {
	return net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
}

// ParseSSDPLinkHeader parses the semicolon-delimited `X-SDM-LINK` SSDP header value, e.g.:
// `v1;port=49153;udp_port=49153;transport=udp-iso,tcp;mtu=1360;dsd=512;pcm=768000;formats=...`
func ParseSSDPLinkHeader(val string) (ep DiscoveredEndpoint, ok bool) {
	val = strings.TrimSpace(val)
	if val == "" {
		return ep, false
	}
	ep.Port = DefaultPort
	ep.UDPPort = DefaultPort
	ep.MTU = 1360

	parts := strings.Split(val, ";")
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if i == 0 && !strings.Contains(part, "=") {
			ep.Version = part
			continue
		}
		k, v, hasEq := strings.Cut(part, "=")
		if !hasEq {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "port":
			if p, err := strconv.Atoi(v); err == nil && p > 0 {
				ep.Port = p
			}
		case "udp_port":
			if p, err := strconv.Atoi(v); err == nil && p > 0 {
				ep.UDPPort = p
			}
		case "transport":
			ep.UDPIso = strings.Contains(strings.ToLower(v), "udp-iso")
		case "mtu":
			if m, err := strconv.Atoi(v); err == nil && m > 0 {
				ep.MTU = m
			}
		case "dsd":
			if d, err := strconv.Atoi(v); err == nil && d >= 0 {
				ep.MaxDSD = d
			}
		case "pcm":
			if r, err := strconv.Atoi(v); err == nil && r > 0 {
				ep.MaxPCM = r
			}
		}
	}
	return ep, ep.Version != ""
}

// DiscoverSSDP broadcasts a targeted UPnP SSDP M-SEARCH (`ST: urn:sdm-lab:service:SDMLink:1`)
// and collects unique SDM-Link endpoints responding within timeout (works across VLAN SSDP relays).
func DiscoverSSDP(ctx context.Context, timeout time.Duration) ([]DiscoveredEndpoint, error) {
	if timeout <= 0 {
		timeout = 1200 * time.Millisecond
	}
	maddr, err := net.ResolveUDPAddr("udp4", ssdpMulticastAddr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	query := fmt.Sprintf(
		"M-SEARCH * HTTP/1.1\r\n"+
			"HOST: %s\r\n"+
			"MAN: \"ssdp:discover\"\r\n"+
			"MX: 1\r\n"+
			"ST: %s\r\n\r\n",
		ssdpMulticastAddr, SSDPSearchTarget,
	)
	_, _ = conn.WriteToUDP([]byte(query), maddr)

	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)

	seen := make(map[string]bool)
	var results []DiscoveredEndpoint
	buf := make([]byte, 4096)

	for {
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			break
		}
		ep, ok := parseSSDPResponse(buf[:n], src.IP.String())
		if !ok {
			continue
		}
		key := ep.Addr()
		if !seen[key] {
			seen[key] = true
			results = append(results, ep)
		}
	}
	return results, nil
}

func parseSSDPResponse(pkt []byte, fallbackIP string) (DiscoveredEndpoint, bool) {
	sc := bufio.NewScanner(bytes.NewReader(pkt))
	if !sc.Scan() {
		return DiscoveredEndpoint{}, false
	}
	statusLine := strings.ToUpper(strings.TrimSpace(sc.Text()))
	if !strings.HasPrefix(statusLine, "HTTP/1.1 200") && !strings.HasPrefix(statusLine, "NOTIFY ") {
		return DiscoveredEndpoint{}, false
	}

	var xLink, xName, location, usn string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(k)) {
		case "X-SDM-LINK":
			xLink = strings.TrimSpace(v)
		case "X-SDM-LINK-NAME":
			xName = strings.TrimSpace(v)
		case "LOCATION":
			location = strings.TrimSpace(v)
		case "USN":
			usn = strings.TrimSpace(v)
		}
	}

	ep, ok := ParseSSDPLinkHeader(xLink)
	if !ok {
		return DiscoveredEndpoint{}, false
	}
	ep.Name = xName
	ep.LocationURL = location
	ep.USN = usn

	// Prefer host IP from LOCATION URL (vital when packets traverse a cross-VLAN SSDP proxy/relay!).
	if location != "" {
		if u, err := url.Parse(location); err == nil && u.Hostname() != "" {
			ep.Host = u.Hostname()
		}
	}
	if ep.Host == "" {
		ep.Host = fallbackIP
	}
	return ep, ep.Host != ""
}
