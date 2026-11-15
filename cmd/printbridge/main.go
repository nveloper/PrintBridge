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

	"github.com/staticdodoubleg/printbridge/internal/bridge"
	"github.com/staticdodoubleg/printbridge/internal/scan"
)

func main() {
	cfgPath := flag.String("config", "/etc/printbridge/config.toml", "configuration file")
	probe := flag.Bool("probe", false, "query the upstream printers, print what would be advertised, and exit")
	flag.Parse()
	log.SetFlags(0) // journald adds timestamps

	cfg, err := bridge.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	hc := bridge.NewUpstreamClient()

	if *probe {
		os.Exit(runProbe(cfg, hc))
	}

	ifaces, err := bridge.Interfaces(cfg.Interfaces)
	if err != nil {
		log.Fatalf("config: %v", err)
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
			for _, t := range bridge.TXT(info, q, cfg.TLS, net.JoinHostPort(bridge.MDNSHostname(), port)) {
				fmt.Printf("  %s\n", t)
			}
		}
		cancel()
	}
	return rc
}
