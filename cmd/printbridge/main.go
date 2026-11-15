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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/staticdodoubleg/printbridge/internal/bridge"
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
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	cfg.Listen = net.JoinHostPort("", strconv.Itoa(port))

	srv := &http.Server{Handler: bridge.NewRelay(cfg, hc), ReadHeaderTimeout: 30 * time.Second}
	if cfg.TLS {
		host, _ := os.Hostname()
		host, _, _ = strings.Cut(host, ".")
		cert, err := bridge.LoadOrCreateCert(cfg.StateDir, host)
		if err != nil {
			log.Fatalf("tls: %v", err)
		}
		plain, secure := bridge.SplitTLS(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		go srv.Serve(secure)
		go srv.Serve(plain)
	} else {
		go srv.Serve(ln)
	}
	log.Printf("relaying %d printer(s) on port %d (tls=%v)", len(cfg.Printers), port, cfg.TLS)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var wg sync.WaitGroup
	for _, p := range cfg.Printers {
		a := &bridge.Advertiser{Printer: p, Client: hc, Ifaces: ifaces, Port: port, TLS: cfg.TLS}
		wg.Add(1)
		go func() { defer wg.Done(); a.Run(ctx) }()
	}
	<-ctx.Done()
	wg.Wait() // goodbye packets sent
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(sctx)
}

func runProbe(cfg *bridge.Config, hc *http.Client) int {
	rc := 0
	for _, p := range cfg.Printers {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		info, err := p.Probe(ctx, hc)
		cancel()
		if err != nil {
			fmt.Printf("[%s] %s: FAILED: %v\n", p.ID, p.Upstream, err)
			rc = 1
			continue
		}
		fmt.Printf("[%s] %s: %s (%s)\n", p.ID, p.Upstream, info.Name, info.MakeModel)
		if !info.AirPrintReady() {
			fmt.Printf("  WARNING: neither image/urf nor application/pdf supported; not usable from Apple devices\n")
			rc = 1
		}
		for _, t := range p.TXT(info, cfg.TLS) {
			fmt.Printf("  %s\n", t)
		}
	}
	return rc
}
