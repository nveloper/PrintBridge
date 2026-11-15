package bridge

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

// Config is the on-disk configuration (TOML).
type Config struct {
	// Interfaces to advertise on (mDNS). Empty means every multicast
	// capable interface.
	Interfaces []string `toml:"interfaces"`
	// TLS enables ipps:// and https:// on the relay ports (self-signed
	// certificate).
	TLS bool `toml:"tls"`
	// Theme replaces the upstream's web interface stylesheet with the
	// built-in one. The pages themselves are relayed unchanged.
	Theme bool `toml:"theme"`
	// StateDir holds the generated certificate.
	StateDir string `toml:"state_dir"`
	// Upstreams are the print servers to relay.
	Upstreams []*Upstream `toml:"upstream"`
}

// Upstream is one IPP server (typically CUPS) that is mirrored 1:1 on a
// local port: same paths, same web interface, only the host differs.
type Upstream struct {
	URL    string `toml:"url"`    // ipp://host[:port] or ipps://host[:port]
	Listen string `toml:"listen"` // local address, default ":631"
	// Printers are the resource paths to advertise, e.g.
	// "printers/EPSON_L3206". Empty: ask CUPS for its shared queues.
	Printers []string `toml:"printers"`

	base *url.URL // parsed URL, port always explicit, no path

	mu    sync.RWMutex
	hosts map[string]bool // hostnames the upstream uses for itself in URIs
}

// LoadConfig reads and validates a configuration file.
func LoadConfig(path string) (*Config, error) {
	cfg := &Config{TLS: true, Theme: true, StateDir: "/var/lib/printbridge"}
	md, err := toml.DecodeFile(path, cfg)
	if err != nil {
		return nil, err
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("unknown config key %q", u[0].String())
	}
	if len(cfg.Upstreams) == 0 {
		return nil, fmt.Errorf("no [[upstream]] configured")
	}
	seen := map[string]bool{}
	for _, u := range cfg.Upstreams {
		if err := u.init(); err != nil {
			return nil, err
		}
		if seen[u.Listen] {
			return nil, fmt.Errorf("listen address %q used by more than one upstream", u.Listen)
		}
		seen[u.Listen] = true
	}
	return cfg, nil
}

func (u *Upstream) init() error {
	b, err := url.Parse(u.URL)
	if err != nil {
		return err
	}
	if b.Scheme != "ipp" && b.Scheme != "ipps" {
		return fmt.Errorf("upstream %q: scheme must be ipp or ipps", u.URL)
	}
	if b.Hostname() == "" {
		return fmt.Errorf("upstream %q: missing host", u.URL)
	}
	if b.Path != "" && b.Path != "/" {
		return fmt.Errorf("upstream %q: give the server only; list queue paths under printers", u.URL)
	}
	if b.Port() == "" {
		b.Host = net.JoinHostPort(b.Hostname(), "631")
	}
	b.Path = ""
	u.base = b
	u.hosts = map[string]bool{"localhost": true, strings.ToLower(b.Hostname()): true}
	if u.Listen == "" {
		u.Listen = ":631"
	}
	for i, p := range u.Printers {
		u.Printers[i] = "/" + strings.Trim(p, "/")
	}
	return nil
}

// httpBase returns the http(s)://host:port the upstream is reached at.
func (u *Upstream) httpBase() string {
	return httpScheme(u.base.Scheme) + "://" + u.base.Host
}

func httpScheme(s string) string {
	if s == "ipps" || s == "https" {
		return "https"
	}
	return "http"
}

func (u *Upstream) knowsHost(h string) bool {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.hosts[strings.ToLower(h)]
}

func (u *Upstream) knownHosts() []string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	out := make([]string, 0, len(u.hosts))
	for h := range u.hosts {
		out = append(out, h)
	}
	return out
}

func (u *Upstream) learnHost(h string) {
	h = strings.ToLower(h)
	if h == "" || u.knowsHost(h) {
		return
	}
	u.mu.Lock()
	u.hosts[h] = true
	u.mu.Unlock()
}
