package bridge

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/OpenPrinting/goipp"
)

// maxIPPHeader bounds the attribute part of an IPP message (document
// data that follows it is streamed and not limited).
const maxIPPHeader = 16 << 20

// Relay is the HTTP handler that forwards IPP to the upstream queues.
type Relay struct {
	printers map[string]*Printer
	port     string // listen port, used when a client omits it in Host
	tlsOK    bool
	Client   *http.Client
}

// NewUpstreamClient returns the HTTP client used to reach upstreams.
// Certificates are not verified: CUPS and printers use self-signed
// ones, and the link is expected to be a VPN or loopback.
func NewUpstreamClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     60 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func NewRelay(cfg *Config, hc *http.Client) *Relay {
	r := &Relay{printers: map[string]*Printer{}, tlsOK: cfg.TLS, Client: hc}
	for _, p := range cfg.Printers {
		r.printers[p.ID] = p
	}
	_, r.port, _ = net.SplitHostPort(cfg.Listen)
	return r
}

// Static resources a client may fetch from the upstream (icons, ICC
// profiles, localisations). Everything else, notably the CUPS web
// interface, is not relayed.
var staticExt = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".ico": true, ".icc": true, ".strings": true,
}

func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	id, _, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
	p := r.printers[id]
	if p == nil {
		if req.URL.Path == "/" && req.Method == http.MethodGet {
			r.index(w)
			return
		}
		http.NotFound(w, req)
		return
	}
	upPath, _ := stripPrefix(req.URL.Path, p.ID)
	target := p.httpBase() + upPath
	if req.URL.RawQuery != "" {
		target += "?" + req.URL.RawQuery
	}

	switch {
	case req.Method == http.MethodPost && strings.HasPrefix(req.Header.Get("Content-Type"), goipp.ContentType):
		r.serveIPP(w, req, p, target)
	case (req.Method == http.MethodGet || req.Method == http.MethodHead) && staticExt[strings.ToLower(path.Ext(upPath))]:
		r.serveStatic(w, req, target)
	default:
		http.Error(w, "not relayed", http.StatusForbidden)
	}
}

func (r *Relay) index(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "PrintBridge")
	for id, p := range r.printers {
		fmt.Fprintf(w, "/%s%s -> %s\n", id, p.upstream.Path, p.upstream)
	}
}

func (r *Relay) serveStatic(w http.ResponseWriter, req *http.Request, target string) {
	up, err := http.NewRequestWithContext(req.Context(), req.Method, target, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resp, err := r.Client.Do(up)
	if err != nil {
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	copyHeaders(w.Header(), resp.Header, "Content-Type", "Content-Length", "Last-Modified", "ETag", "Cache-Control")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func (r *Relay) serveIPP(w http.ResponseWriter, req *http.Request, p *Printer, target string) {
	// The attributes are decoded and re-encoded; the document that
	// follows them is streamed through untouched.
	hdr := &io.LimitedReader{R: req.Body, N: maxIPPHeader}
	var msg goipp.Message
	if err := msg.Decode(hdr); err != nil {
		http.Error(w, "malformed IPP request", http.StatusBadRequest)
		return
	}
	consumed := maxIPPHeader - hdr.N
	op := goipp.Op(msg.Code)

	// 0x4000+ are vendor operations; on CUPS that is queue and server
	// administration, which has no business crossing the relay.
	if op >= 0x4000 {
		log.Printf("[%s] refused operation %s from %s", p.ID, op, req.RemoteAddr)
		resp := goipp.NewResponse(msg.Version, goipp.StatusErrorOperationNotSupported, msg.RequestID)
		resp.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
		resp.Operation.Add(goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")))
		b, _ := resp.EncodeBytes()
		w.Header().Set("Content-Type", goipp.ContentType)
		w.Write(b)
		return
	}

	rewriteURIs(&msg, p.toUpstream)
	head, err := msg.EncodeBytes()
	if err != nil {
		http.Error(w, "cannot re-encode IPP request", http.StatusBadRequest)
		return
	}
	up, err := http.NewRequestWithContext(req.Context(), http.MethodPost, target,
		io.MultiReader(bytes.NewReader(head), req.Body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	up.ContentLength = -1 // chunked unless the client told us the size
	if req.ContentLength >= 0 {
		up.ContentLength = req.ContentLength - consumed + int64(len(head))
	}
	copyHeaders(up.Header, req.Header, "Content-Type", "Authorization", "User-Agent", "Accept-Language")

	resp, err := r.Client.Do(up)
	if err != nil {
		log.Printf("[%s] %s: upstream error: %v", p.ID, op, err)
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	copyHeaders(w.Header(), resp.Header, "Content-Type", "Content-Language", "WWW-Authenticate", "Cache-Control")

	if !strings.HasPrefix(resp.Header.Get("Content-Type"), goipp.ContentType) {
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
		return
	}
	rhdr := &io.LimitedReader{R: resp.Body, N: maxIPPHeader}
	var rmsg goipp.Message
	if err := rmsg.Decode(rhdr); err != nil {
		log.Printf("[%s] %s: malformed upstream response: %v", p.ID, op, err)
		http.Error(w, "malformed upstream response", http.StatusBadGateway)
		return
	}
	host := req.Host
	if _, _, err := net.SplitHostPort(host); err != nil && r.port != "" {
		host = net.JoinHostPort(strings.Trim(host, "[]"), r.port)
	}
	rewriteURIs(&rmsg, func(s string) string { return p.toLocal(s, host, r.tlsOK) })
	rhead, err := rmsg.EncodeBytes()
	if err != nil {
		http.Error(w, "cannot re-encode upstream response", http.StatusBadGateway)
		return
	}
	if resp.ContentLength >= 0 {
		rconsumed := maxIPPHeader - rhdr.N
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength-rconsumed+int64(len(rhead)), 10))
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(rhead)
	io.Copy(w, resp.Body)

	if op == goipp.OpPrintJob || op == goipp.OpCreateJob || op == goipp.OpSendDocument {
		log.Printf("[%s] %s from %s: %s", p.ID, op, req.RemoteAddr, goipp.Status(rmsg.Code))
	}
}

func copyHeaders(dst, src http.Header, names ...string) {
	for _, n := range names {
		if v := src.Values(n); len(v) > 0 {
			dst[http.CanonicalHeaderKey(n)] = v
		}
	}
}
