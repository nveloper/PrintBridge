// printbridge re-advertises IPP print queues (typically CUPS queues
// reached over a VPN) as AirPrint printers on the local network and
// relays IPP traffic to them.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nveloper/printbridge/internal/bridge"
	"github.com/nveloper/printbridge/internal/cupsconf"
	"github.com/nveloper/printbridge/internal/scan"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "cups-access" {
		os.Exit(cupsAccess(os.Args[2:]))
	}
	cfgPath := flag.String("config", "/etc/printbridge/config.toml", "configuration file")
	probe := flag.Bool("probe", false, "query the upstream printers, print what would be advertised, and exit")
	flag.Parse()
	log.SetFlags(0) // journald adds timestamps

	cfg, err := bridge.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	hc := bridge.NewUpstreamClient()

	store, err := bridge.OpenNameStore(cfg.StateDir)
	if err != nil {
		log.Fatalf("names: %v", err)
	}
	advertisedHere := map[string]bool{} // by upstream key
	for _, up := range cfg.Upstreams {
		up.Store = store
		if up.Advertised() {
			advertisedHere[up.Key()] = true
		}
	}
	for _, up := range cfg.Upstreams {
		up.Hide = advertisedHere[up.Key()] // a relay: keep the print server's names out of sight
	}
	if *probe {
		os.Exit(runProbe(cfg, hc))
	}

	var ifaces []net.Interface
	var ifaceNames []string
	for _, up := range cfg.Upstreams {
		if !up.Advertised() {
			continue
		}
		ifaces, err = bridge.Interfaces(cfg.Interfaces)
		if err != nil {
			log.Fatalf("config: %v", err)
		}
		for _, f := range ifaces {
			ifaceNames = append(ifaceNames, f.Name)
		}
		log.Printf("advertising on %s", strings.Join(ifaceNames, ", "))
		break
	}
	var tlsCfg *tls.Config
	if cfg.TLS {
		cert, err := bridge.LoadOrCreateCert(cfg.StateDir, strings.TrimSuffix(bridge.MDNSHostname(), ".local"))
		if err != nil {
			log.Fatalf("tls: %v", err)
		}
		tlsCfg = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var wg sync.WaitGroup
	var servers []*http.Server
	if cfg.Scan != nil {
		sc, err := scan.New(cfg.Scan.Dir, cfg.Scan.Scanimage)
		if err != nil {
			log.Fatalf("scan: %v", err)
		}
		ln, err := net.Listen("tcp", cfg.Scan.Listen)
		if err != nil {
			log.Fatalf("scan: listen: %v", err)
		}
		srv := &http.Server{Handler: sc, ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, srv)
		go srv.Serve(ln)
		log.Printf("scan service on %s, files in %s", ln.Addr(), cfg.Scan.Dir)
	}
	for _, up := range cfg.Upstreams {
		ln, err := net.Listen("tcp", up.Listen)
		if err != nil {
			log.Fatalf("listen: %v", err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		relay := bridge.NewRelay(up, port, cfg.TLS, hc)
		relay.Theme = cfg.Theme
		relay.Debug = cfg.Debug
		relay.Advertises = advertisedHere[up.Key()]
		relay.Interfaces = ifaceNames
		srv := &http.Server{Handler: relay, ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, srv)
		if cfg.TLS {
			plain, secure := bridge.SplitTLS(ln, tlsCfg)
			go srv.Serve(secure)
			go srv.Serve(plain)
		} else {
			go srv.Serve(ln)
		}
		log.Printf("mirroring %s on port %d (tls=%v)", up.URL, port, cfg.TLS)

		if up.Advertised() {
			a := &bridge.Advertiser{Upstream: up, Client: hc, Ifaces: ifaces, Port: port, TLS: cfg.TLS}
			wg.Add(1)
			go func() { defer wg.Done(); a.Run(ctx) }()
		}
	}
	<-ctx.Done()
	wg.Wait() // goodbye packets sent
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		srv.Shutdown(sctx)
	}
}

func runProbe(cfg *bridge.Config, hc *http.Client) int {
	rc := 0
	for _, up := range cfg.Upstreams {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		queues, err := up.Queues(ctx, hc)
		if err != nil {
			fmt.Printf("%s: FAILED: %v\n", up.URL, err)
			rc = 1
		}
		if err == nil && len(queues) == 0 {
			fmt.Printf("%s: no shared printers\n", up.URL)
			rc = 1
		}
		_, port, _ := net.SplitHostPort(up.Listen)
		for _, q := range queues {
			info, err := up.Probe(ctx, hc, q)
			if err != nil {
				fmt.Printf("%s%s: FAILED: %v\n", up.URL, q, err)
				rc = 1
				continue
			}
			fmt.Printf("%s%s: %s (%s)\n", up.URL, q, info.Name, info.MakeModel)
			if !info.AirPrintReady() {
				fmt.Printf("  WARNING: neither image/urf nor application/pdf supported; not usable from Apple devices\n")
				rc = 1
			}
			if up.Advertised() {
				info.UUID = up.LocalUUID(info.UUID) // as the advertiser announces it
			}
			for _, t := range bridge.TXT(info, up.LocalPath(q), cfg.TLS, net.JoinHostPort(bridge.MDNSHostname(), port)) {
				fmt.Printf("  %s\n", t)
			}
		}
		cancel()
	}
	return rc
}

// cupsAccess edits the local cupsd.conf: "printbridge cups-access
// open|lock|status". Run as root on the print server.
func cupsAccess(args []string) int {
	fs := flag.NewFlagSet("cups-access", flag.ExitOnError)
	path := fs.String("conf", "/etc/cups/cupsd.conf", "cupsd.conf to edit")
	allow := fs.String("allow", "", "comma separated networks to let in, e.g. @LOCAL,10.8.0.0/24")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: printbridge cups-access [-conf FILE] [-allow NETS] open|lock|status")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	conf, err := os.ReadFile(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	updated := conf
	switch fs.Arg(0) {
	case "status":
		fmt.Println(map[bool]string{true: "locked: administration needs a login", false: "open: no login needed"}[cupsconf.Locked(conf)])
		return 0
	case "open":
		updated = cupsconf.Apply(conf, false)
	case "lock":
		updated = cupsconf.Apply(conf, true)
	default:
		fs.Usage()
		return 2
	}
	if *allow != "" {
		updated = cupsconf.Allow(updated, strings.Split(*allow, ","))
	}
	if string(updated) == string(conf) {
		fmt.Println("already set; nothing changed")
		return 0
	}
	if _, err := os.Stat(*path + ".orig"); err != nil { // keep the first original only
		if err := os.WriteFile(*path+".orig", conf, 0o640); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if err := os.WriteFile(*path, updated, 0o640); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("%s updated (original kept as %s.orig). Apply with: systemctl restart cups\n", *path, *path)
	return 0
}
