package bridge

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/libp2p/zeroconf/v2"
)

const (
	probeInterval = 30 * time.Second
	// Withdraw the advertisements after this many failed polls in a
	// row, so clients do not see printers they cannot reach.
	maxFailures = 3
)

// Advertiser keeps the DNS-SD registrations of one upstream's printers
// in step with what the upstream reports.
type Advertiser struct {
	Upstream *Upstream
	Client   *http.Client
	Ifaces   []net.Interface // nil: all multicast interfaces
	Port     int
	TLS      bool

	live map[string]*registration // by queue path
}

type registration struct {
	servers []*zeroconf.Server
	name    string
	txt     []string
}

// Run blocks until ctx is cancelled.
func (a *Advertiser) Run(ctx context.Context) {
	a.live = map[string]*registration{}
	defer a.withdrawAll()
	failures := 0
	renamed := a.Upstream.Store.Changed()
	t := time.NewTicker(probeInterval)
	defer t.Stop()
	for {
		pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := a.poll(pctx)
		cancel()
		switch {
		case err == nil:
			failures = 0
		case ctx.Err() != nil:
			return
		default:
			failures++
			if failures == 1 || failures == maxFailures {
				log.Printf("[%s] poll failed (%d): %v", a.Upstream.base.Host, failures, err)
			}
			if failures == maxFailures {
				a.withdrawAll()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-renamed: // a name was changed on the web page
		}
	}
}

// poll brings the registrations in line with the upstream's queues.
func (a *Advertiser) poll(ctx context.Context) error {
	queues, err := a.Upstream.Queues(ctx, a.Client)
	if err != nil {
		return err
	}
	adminHost := net.JoinHostPort(MDNSHostname(), strconv.Itoa(a.Port))
	for _, q := range queues {
		info, err := a.Upstream.Probe(ctx, a.Client, q)
		if err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
		info.UUID = a.Upstream.LocalUUID(info.UUID) // a printer of its own here
		a.publish(q, info, TXT(info, a.Upstream.LocalPath(q), a.TLS, adminHost))
	}
	for q := range a.live {
		if !slices.Contains(queues, q) {
			a.withdraw(q) // queue deleted or unshared upstream
		}
	}
	return nil
}

func (a *Advertiser) publish(q string, info *Info, txt []string) {
	if reg := a.live[q]; reg != nil && reg.name == info.Name {
		if !slices.Equal(txt, reg.txt) {
			for _, s := range reg.servers {
				s.SetText(txt)
			}
			reg.txt = txt
			log.Printf("[%s] %s: advertisement updated", a.Upstream.base.Host, q)
		}
		return
	}
	a.withdraw(q)
	if !info.AirPrintReady() {
		log.Printf("[%s] %s: WARNING: neither image/urf nor application/pdf offered; Apple devices cannot print (formats: %v)",
			a.Upstream.base.Host, q, info.Formats)
	}
	reg := &registration{name: info.Name, txt: txt}
	// The _universal subtype is what iOS browses for.
	types := []string{"_ipp._tcp,_universal"}
	if a.TLS {
		types = append(types, "_ipps._tcp,_universal")
	}
	for _, st := range types {
		s, err := zeroconf.Register(info.Name, st, "local.", a.Port, txt, a.Ifaces)
		if err != nil {
			log.Printf("[%s] %s: mDNS registration of %s failed: %v", a.Upstream.base.Host, q, st, err)
			for _, s := range reg.servers {
				s.Shutdown()
			}
			return
		}
		reg.servers = append(reg.servers, s)
	}
	a.live[q] = reg
	log.Printf("[%s] %s: advertising %q (%s) uuid %s", a.Upstream.base.Host, q, info.Name, info.MakeModel, info.UUID)
}

func (a *Advertiser) withdraw(q string) {
	reg := a.live[q]
	if reg == nil {
		return
	}
	for _, s := range reg.servers {
		s.Shutdown() // sends goodbye packets
	}
	delete(a.live, q)
	log.Printf("[%s] %s: advertisement withdrawn", a.Upstream.base.Host, q)
}

func (a *Advertiser) withdrawAll() {
	for q := range a.live {
		a.withdraw(q)
	}
}

// MDNSHostname is the name this machine answers to on mDNS.
func MDNSHostname() string {
	h, _ := os.Hostname()
	h, _, _ = strings.Cut(h, ".")
	return h + ".local"
}

// Interfaces resolves interface names from the configuration. With no
// names it picks the LAN interfaces itself (see lanInterfaces).
func Interfaces(names []string) ([]net.Interface, error) {
	if len(names) == 0 {
		all, err := net.Interfaces()
		if err != nil {
			return nil, err
		}
		out := lanInterfaces(all, func(i net.Interface) bool {
			addrs, err := i.Addrs()
			return err == nil && len(addrs) > 0
		})
		if len(out) == 0 {
			return nil, fmt.Errorf("no LAN interface found to advertise on; set interfaces in the config")
		}
		return out, nil
	}
	var out []net.Interface
	for _, n := range names {
		i, err := net.InterfaceByName(n)
		if err != nil {
			return nil, fmt.Errorf("interface %q: %w", n, err)
		}
		if i.Flags&net.FlagMulticast == 0 {
			return nil, fmt.Errorf("interface %q is not multicast capable; mDNS cannot be used on it", n)
		}
		out = append(out, *i)
	}
	return out, nil
}

// Name prefixes of virtual interfaces that are never the LAN: container
// and VM plumbing, and VPNs that present themselves as Ethernet (tap).
var virtualPrefixes = []string{"docker", "br-", "veth", "virbr", "fwbr", "fwpr", "fwln", "tap", "tun", "wg", "zt", "tailscale", "lxc", "cni", "flannel", "kube"}

// lanInterfaces keeps the interfaces mDNS should run on: up, multicast,
// broadcast (so not a point-to-point VPN link), not loopback, not a
// known virtual interface, and holding an address.
func lanInterfaces(all []net.Interface, hasAddr func(net.Interface) bool) []net.Interface {
	var out []net.Interface
next:
	for _, i := range all {
		const need = net.FlagUp | net.FlagMulticast | net.FlagBroadcast
		if i.Flags&need != need || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		for _, p := range virtualPrefixes {
			if strings.HasPrefix(i.Name, p) {
				continue next
			}
		}
		if hasAddr(i) {
			out = append(out, i)
		}
	}
	return out
}
