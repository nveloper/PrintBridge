package bridge

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

// Config is the on-disk configuration (TOML).
type Config struct {
	// Listen is the address the IPP relay binds to. AirPrint clients
	// do not care about the port, but 631 is the least surprising.
	Listen string `toml:"listen"`
	// Interfaces to advertise on (mDNS). Empty means every multicast
	// capable interface.
	Interfaces []string `toml:"interfaces"`
	// TLS enables ipps:// on the same port (self-signed certificate).
	TLS bool `toml:"tls"`
	// StateDir holds the generated certificate.
	StateDir string `toml:"state_dir"`
	// Printers to relay.
	Printers []*Printer `toml:"printer"`
}

// Printer is one upstream IPP queue exposed by the relay under /<ID>/.
type Printer struct {
	ID       string `toml:"id"`
	Name     string `toml:"name"`     // DNS-SD instance name; default: upstream printer-info
	Location string `toml:"location"` // overrides upstream printer-location
	Upstream string `toml:"upstream"` // ipp://host[:port]/path or ipps://

	upstream *url.URL // parsed Upstream, port always explicit

	mu    sync.RWMutex
	hosts map[string]bool // hostnames the upstream uses for itself in URIs
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// LoadConfig reads and validates a configuration file.
func LoadConfig(path string) (*Config, error) {
	cfg := &Config{Listen: ":631", TLS: true, StateDir: "/var/lib/printbridge"}
	md, err := toml.DecodeFile(path, cfg)
	if err != nil {
		return nil, err
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("unknown config key %q", u[0].String())
	}
	if len(cfg.Printers) == 0 {
		return nil, fmt.Errorf("no [[printer]] configured")
	}
	seen := map[string]bool{}
	for _, p := range cfg.Printers {
		if !idRe.MatchString(p.ID) {
			return nil, fmt.Errorf("printer id %q: must match %s", p.ID, idRe)
		}
		if seen[p.ID] {
			return nil, fmt.Errorf("duplicate printer id %q", p.ID)
		}
		seen[p.ID] = true
		if err := p.init(); err != nil {
			return nil, fmt.Errorf("printer %q: %w", p.ID, err)
		}
	}
	return cfg, nil
}

func (p *Printer) init() error {
	u, err := url.Parse(p.Upstream)
	if err != nil {
		return err
	}
	if u.Scheme != "ipp" && u.Scheme != "ipps" {
		return fmt.Errorf("upstream %q: scheme must be ipp or ipps", p.Upstream)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("upstream %q: missing host", p.Upstream)
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "631")
	}
	if u.Path == "" {
		u.Path = "/"
	}
	p.upstream = u
	p.hosts = map[string]bool{"localhost": true, strings.ToLower(u.Hostname()): true}
	return nil
}

// httpBase returns the http(s)://host:port the upstream is reached at.
func (p *Printer) httpBase() string {
	return httpScheme(p.upstream.Scheme) + "://" + p.upstream.Host
}

func httpScheme(s string) string {
	if s == "ipps" || s == "https" {
		return "https"
	}
	return "http"
}

func (p *Printer) knowsHost(h string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.hosts[strings.ToLower(h)]
}

func (p *Printer) learnHost(h string) {
	h = strings.ToLower(h)
	if h == "" || p.knowsHost(h) {
		return
	}
	p.mu.Lock()
	p.hosts[h] = true
	p.mu.Unlock()
}
