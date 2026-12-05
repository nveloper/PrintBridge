package bridge

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

// Config is the on-disk configuration (TOML).
type Config struct {
	// Interfaces to advertise on (mDNS). Empty means the LAN interfaces,
	// picked automatically (VPN and virtual interfaces left out).
	Interfaces []string `toml:"interfaces"`
	// TLS enables ipps:// and https:// on the relay ports (self-signed
	// certificate).
	TLS bool `toml:"tls"`
	// Theme replaces the upstream's web interface stylesheet with the
	// built-in one. The pages themselves are relayed unchanged.
	Theme bool `toml:"theme"`
	// Debug logs every IPP request and what was answered.
	Debug bool `toml:"debug"`
	// StateDir holds the generated certificate.
	StateDir string `toml:"state_dir"`
	// Upstreams are the print servers to relay.
	Upstreams []*Upstream `toml:"upstream"`
	// Scan, if present, runs the scan service on this machine (the
	// one the scanner is plugged into).
	Scan *ScanConfig `toml:"scan"`
}

// ScanConfig configures the local scan service.
type ScanConfig struct {
	Listen    string `toml:"listen"`    // default "127.0.0.1:8632"
	Dir       string `toml:"dir"`       // default <state_dir>/scans
	Scanimage string `toml:"scanimage"` // default "scanimage"
}

// Upstream is one IPP server (typically CUPS) that is mirrored 1:1 on a
// local port: same paths, same web interface, only the host differs.
type Upstream struct {
	URL    string `toml:"url"`    // ipp://host[:port] or ipps://host[:port]
	Listen string `toml:"listen"` // local address, default ":631"
	// Printers are the resource paths to advertise, e.g.
	// "printers/EPSON_L3206". Empty: ask CUPS for its shared queues.
	Printers []string `toml:"printers"`
	// ScanURL is the scan service to show under /scan/, e.g.
	// "http://10.8.0.1:8632". Empty: no scanning.
	ScanURL string `toml:"scan_url"`
	// Advertise controls the mDNS announcements; set it to false on
	// the print server itself, where CUPS already announces.
	Advertise *bool `toml:"advertise"`
	// Names gives queues the name they are advertised under here,
	// independent of their name on the print server. Keys are queue
	// names ("EPSON_L3206") or paths ("printers/EPSON_L3206").
	Names map[string]string `toml:"names"`
	// Store holds the names set from the web page; they take
	// precedence over Names. Shared by upstreams with the same URL.
	Store *NameStore `toml:"-"`

	scan *url.URL

	base *url.URL // parsed URL, port always explicit, no path

	mu    sync.RWMutex
	hosts map[string]bool // hostnames the upstream uses for itself in URIs

	// Hide publishes the queues under local names (see hide.go); set
	// on a relay, which announces them on a network of its own.
	Hide   bool              `toml:"-"`
	queues []string          // queue paths, as last listed
	infos  map[string]string // queue path -> printer-info, as last seen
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
	if len(cfg.Upstreams) == 0 && cfg.Scan == nil {
		return nil, fmt.Errorf("neither [[upstream]] nor [scan] configured")
	}
	if cfg.Scan != nil {
		if cfg.Scan.Listen == "" {
			cfg.Scan.Listen = "127.0.0.1:8632"
		}
		if cfg.Scan.Dir == "" {
			cfg.Scan.Dir = filepath.Join(cfg.StateDir, "scans")
		}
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
	if u.ScanURL != "" {
		u.scan, err = url.Parse(u.ScanURL)
		if err != nil || (u.scan.Scheme != "http" && u.scan.Scheme != "https") || u.scan.Host == "" {
			return fmt.Errorf("scan_url %q: must be http://host:port", u.ScanURL)
		}
		u.scan.Path = ""
	}
	names := make(map[string]string, len(u.Names))
	for q, n := range u.Names {
		n, err := checkName(n)
		if err != nil || n == "" {
			return fmt.Errorf("upstream %q: name for %q must be 1-63 bytes", u.URL, q)
		}
		q = strings.Trim(q, "/")
		if !strings.Contains(q, "/") {
			q = "printers/" + q
		}
		names["/"+q] = n
	}
	u.Names = names
	for i, p := range u.Printers {
		u.Printers[i] = "/" + strings.Trim(p, "/")
	}
	return nil
}

// Key identifies the print server, whichever local port mirrors it.
func (u *Upstream) Key() string { return u.base.String() }

// Alias is the name queue is advertised under on this network, or ""
// to use the print server's own.
func (u *Upstream) Alias(queue string) string {
	if n := u.Store.get(u.Key(), queue); n != "" {
		return n
	}
	return u.Names[queue]
}

// Advertised reports whether the upstream's printers are announced.
func (u *Upstream) Advertised() bool { return u.Advertise == nil || *u.Advertise }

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
