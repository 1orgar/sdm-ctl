package mdns

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"

	"github.com/grandcat/zeroconf"
)

// Publisher manages pure-Go mDNS/Bonjour service announcements without avahi-daemon.
type Publisher struct {
	logger       *slog.Logger
	friendlyName string
	hostName     string
	httpPort     int
	raopPort     int
	sdmLinkPort  int
	macHex       string

	mu            sync.Mutex
	httpServer    *zeroconf.Server
	raopServer    *zeroconf.Server
	sdmLinkServer *zeroconf.Server
	closed        bool
}

// NewPublisher creates a pure-Go mDNS publisher for Web UI (_http._tcp), AirPlay 1 (_raop._tcp), and SDM-Link (_sdmlink._tcp).
func NewPublisher(logger *slog.Logger, friendlyName string, httpPort, raopPort, sdmLinkPort int, mac [6]byte) *Publisher {
	if friendlyName == "" {
		friendlyName = "SDM Audio Transport"
	}
	return &Publisher{
		logger:       logger,
		friendlyName: friendlyName,
		hostName:     "sdm-ctl",
		httpPort:     httpPort,
		raopPort:     raopPort,
		sdmLinkPort:  sdmLinkPort,
		macHex:       strings.ToUpper(fmt.Sprintf("%02X%02X%02X%02X%02X%02X", mac[0], mac[1], mac[2], mac[3], mac[4], mac[5])),
	}
}

// Start publishes _http._tcp and optionally _raop._tcp on active LAN IPv4 interfaces.
func (p *Publisher) Start(advertiseAirPlay bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}

	ips, ifaces := lanIPv4sAndIfaces()
	if len(ips) == 0 {
		p.logger.Warn("mDNS publisher: no non-loopback IPv4 interfaces found")
		return nil
	}

	if p.httpPort > 0 && p.httpServer == nil {
		srv, err := zeroconf.RegisterProxy(
			p.friendlyName,
			"_http._tcp",
			"local.",
			p.httpPort,
			p.hostName,
			ips,
			[]string{"path=/"},
			ifaces,
		)
		if err != nil {
			p.logger.Warn("mDNS register _http._tcp failed", "err", err)
		} else {
			p.httpServer = srv
			p.logger.Info("mDNS published Web UI", "host", p.hostName+".local", "port", p.httpPort, "ips", ips)
		}
	}

	if p.sdmLinkPort > 0 && p.sdmLinkServer == nil {
		srv, err := zeroconf.RegisterProxy(
			p.friendlyName,
			"_sdmlink._tcp",
			"local.",
			p.sdmLinkPort,
			p.hostName,
			ips,
			[]string{"proto=sdmlink-v1", "udp=iso", "mtu=1360", "features=reconfig,clock-hold,txtime", "dsd=512", "pcm=768000"},
			ifaces,
		)
		if err != nil {
			p.logger.Warn("mDNS register _sdmlink._tcp failed", "err", err)
		} else {
			p.sdmLinkServer = srv
			p.logger.Info("mDNS published SDM-Link (_sdmlink._tcp)", "host", p.hostName+".local", "port", p.sdmLinkPort, "ips", ips)
		}
	}

	if advertiseAirPlay {
		p.startRAOPLocked(ips, ifaces)
	}
	return nil
}

// SetAirPlayAdvertised dynamically publishes or unpublishes _raop._tcp (e.g. when Input Mode changes).
func (p *Publisher) SetAirPlayAdvertised(enabled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}

	if !enabled {
		if p.raopServer != nil {
			p.raopServer.Shutdown()
			p.raopServer = nil
			p.logger.Info("mDNS unpublished AirPlay (_raop._tcp)")
		}
		return
	}

	if p.raopServer == nil {
		ips, ifaces := lanIPv4sAndIfaces()
		if len(ips) > 0 {
			p.startRAOPLocked(ips, ifaces)
		}
	}
}

func (p *Publisher) startRAOPLocked(ips []string, ifaces []net.Interface) {
	if p.raopPort <= 0 || p.raopServer != nil {
		return
	}
	instance := fmt.Sprintf("%s@%s", p.macHex, p.friendlyName)
	txt := []string{
		"txtvers=1",
		"ch=2",
		"cn=0,1",
		"da=true",
		"ek=1",
		"et=0,1",
		"md=0,1,2",
		"pw=false",
		"sm=false",
		"sr=44100",
		"ss=16",
		"sv=false",
		"tp=UDP",
		"vn=65537",
		"vs=130.14",
		"am=SDMTransport,1",
	}

	srv, err := zeroconf.RegisterProxy(
		instance,
		"_raop._tcp",
		"local.",
		p.raopPort,
		p.hostName,
		ips,
		txt,
		ifaces,
	)
	if err != nil {
		p.logger.Warn("mDNS register _raop._tcp failed", "err", err)
		return
	}
	p.raopServer = srv
	p.logger.Info("mDNS published built-in AirPlay (_raop._tcp)", "instance", instance, "port", p.raopPort, "ips", ips)
}

// Shutdown unpublishes all mDNS services cleanly (sending TTL=0 goodbye packets).
func (p *Publisher) Shutdown() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.raopServer != nil {
		p.raopServer.Shutdown()
		p.raopServer = nil
	}
	if p.sdmLinkServer != nil {
		p.sdmLinkServer.Shutdown()
		p.sdmLinkServer = nil
	}
	if p.httpServer != nil {
		p.httpServer.Shutdown()
		p.httpServer = nil
	}
}

func lanIPv4sAndIfaces() ([]string, []net.Interface) {
	var ips []string
	var ifaces []net.Interface
	all, err := net.Interfaces()
	if err != nil {
		return nil, nil
	}
	for _, iface := range all {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		hasV4 := false
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			ips = append(ips, v4.String())
			hasV4 = true
		}
		if hasV4 {
			ifaces = append(ifaces, iface)
		}
	}
	return ips, ifaces
}
