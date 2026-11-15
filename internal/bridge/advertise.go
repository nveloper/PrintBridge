package bridge

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/libp2p/zeroconf/v2"
)

const (
	probeInterval = 30 * time.Second
	// Withdraw the advertisement after this many failed probes in a
	// row, so clients do not see a printer they cannot reach.
	maxFailures = 3
)

// Advertiser keeps one printer's DNS-SD registration in step with the
// reachability and attributes of its upstream.
type Advertiser struct {
	Printer *Printer
	Client  *http.Client
	Ifaces  []net.Interface // nil: all multicast interfaces
	Port    int
	TLS     bool

	servers []*zeroconf.Server
	txt     []string
	name    string
}

// Run blocks until ctx is cancelled.
func (a *Advertiser) Run(ctx context.Context) {
	defer a.withdraw()
	failures := 0
	t := time.NewTicker(probeInterval)
	defer t.Stop()
	for {
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		info, err := a.Printer.Probe(pctx, a.Client)
		cancel()
		switch {
		case err == nil:
			failures = 0
			a.publish(info)
		case ctx.Err() != nil:
			return
		default:
			failures++
			if failures == 1 || failures == maxFailures {
				log.Printf("[%s] upstream probe failed (%d): %v", a.Printer.ID, failures, err)
			}
			if failures == maxFailures {
				a.withdraw()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *Advertiser) publish(info *Info) {
	name := a.Printer.Name
	if name == "" {
		name = info.Name
	}
	txt := a.Printer.TXT(info, a.TLS)
	if a.servers != nil && name == a.name {
		if !slices.Equal(txt, a.txt) {
			for _, s := range a.servers {
				s.SetText(txt)
			}
			a.txt = txt
			log.Printf("[%s] advertisement updated", a.Printer.ID)
		}
		return
	}
	a.withdraw()
	if !info.AirPrintReady() {
		log.Printf("[%s] WARNING: upstream offers neither image/urf nor application/pdf; Apple devices will not be able to print (formats: %v)",
			a.Printer.ID, info.Formats)
	}
	// The _universal subtype is what iOS browses for.
	types := []string{"_ipp._tcp,_universal"}
	if a.TLS {
		types = append(types, "_ipps._tcp,_universal")
	}
	for _, st := range types {
		s, err := zeroconf.Register(name, st, "local.", a.Port, txt, a.Ifaces)
		if err != nil {
			log.Printf("[%s] mDNS registration of %s failed: %v", a.Printer.ID, st, err)
			a.withdraw()
			return
		}
		a.servers = append(a.servers, s)
	}
	a.txt, a.name = txt, name
	log.Printf("[%s] advertising %q (%s)", a.Printer.ID, name, info.MakeModel)
}

func (a *Advertiser) withdraw() {
	if a.servers == nil {
		return
	}
	for _, s := range a.servers {
		s.Shutdown() // sends goodbye packets
	}
	a.servers = nil
	log.Printf("[%s] advertisement withdrawn", a.Printer.ID)
}

// Interfaces resolves interface names from the configuration.
func Interfaces(names []string) ([]net.Interface, error) {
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
