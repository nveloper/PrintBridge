package bridge

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/OpenPrinting/goipp"

	"github.com/nveloper/printbridge/internal/cupsconf"
)

const (
	// maxIPPHeader bounds the attribute part of an IPP message (the
	// document data that follows it is streamed and not limited).
	maxIPPHeader = 16 << 20
	// maxHTML bounds web pages that get their links rewritten.
	maxHTML = 8 << 20
)

// themeCSS is served instead of the upstream's /cups.css, the one
// stylesheet every CUPS web page links to.
//
//go:embed theme/cups.css
var themeCSS []byte

// themePrefix is where the theme's own files (fonts) are served. No
// CUPS path starts with a dot, so it cannot shadow anything upstream.
const themePrefix = "/.printbridge/"

//go:embed theme/fonts theme/icons
var themeFiles embed.FS

var themeHandler = func() http.Handler {
	sub, err := fs.Sub(themeFiles, "theme")
	if err != nil {
		panic(err)
	}
	return http.StripPrefix(themePrefix, http.FileServerFS(sub))
}()

const brandLink = `<a href="/"><span class="pb-mark"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M7 9V4.5A1.5 1.5 0 0 1 8.5 3h7A1.5 1.5 0 0 1 17 4.5V9"/><path d="M7 17H5a2 2 0 0 1-2-2v-4a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2v4a2 2 0 0 1-2 2h-2"/><rect x="7" y="14" width="10" height="7" rx="1"/><path d="M10 17.5h4"/><path d="M17.5 12h.01"/></svg></span>PrintBridge</a>`

// CUPS pages name its own icon; the themed pages use ours.
var iconLinkRe = regexp.MustCompile(`(?i)<link\s+rel="?shortcut icon"?[^>]*>`)

const iconLink = `<link rel="icon" href="/.printbridge/icons/favicon.svg" type="image/svg+xml"><link rel="icon" href="/.printbridge/icons/favicon-32.png" type="image/png" sizes="32x32"><link rel="apple-touch-icon" href="/.printbridge/icons/apple-touch-icon.png">`

// The Administration page gets a switch for the administration lock.
//
//go:embed access.js
var accessJS []byte

const (
	accessPath   = "/.printbridge/access"
	accessScript = `<script src="/.printbridge/access.js"></script>`
	cupsdConf    = "/admin/conf/cupsd.conf"
)

var bodyEndRe = regexp.MustCompile(`(?i)</body>`)

// Relay is the HTTP handler mirroring one upstream server: IPP as well
// as its web interface.
type Relay struct {
	up     *Upstream
	port   string // listen port, used when a client omits it in Host
	tlsOK  bool
	Theme  bool
	Client *http.Client
	scan   http.Handler // reverse proxy to the scan service, or nil
	// Advertises tells whether this machine announces the upstream's
	// printers (a relay) or leaves that to CUPS (the print server).
	Advertises bool
	Interfaces []string // where it announces them, for the home page
	Debug      bool     // log every IPP exchange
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

func NewRelay(up *Upstream, port int, tlsOK bool, hc *http.Client) *Relay {
	r := &Relay{up: up, port: strconv.Itoa(port), tlsOK: tlsOK, Client: hc}
	if up.scan != nil {
		// The scan service uses root-relative paths under /scan/
		// only, so it needs no rewriting.
		p := httputil.NewSingleHostReverseProxy(up.scan)
		p.Transport = hc.Transport
		p.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("[%s] scan service: %v", up.base.Host, err)
			http.Error(w, "scan service unreachable", http.StatusBadGateway)
		}
		r.scan = p
	}
	return r
}

// Headers that describe one hop and must not be forwarded.
// Accept-Encoding is dropped so that pages arrive uncompressed and can
// be rewritten.
var hopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade", "Expect", "Accept-Encoding",
}

func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// The authority the client used for us; everything the upstream
	// says about its own address is translated to this.
	host := req.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(strings.Trim(host, "[]"), r.port)
	}
	isIPP := req.Method == http.MethodPost && strings.HasPrefix(req.Header.Get("Content-Type"), goipp.ContentType)

	// Browsers go to TLS, as CUPS itself insists on for its admin
	// pages; its session cookie is only valid there.
	if r.tlsOK && req.TLS == nil && req.Method == http.MethodGet && strings.Contains(req.Header.Get("Accept"), "text/html") {
		http.Redirect(w, req, "https://"+host+req.URL.RequestURI(), http.StatusTemporaryRedirect)
		return
	}

	if r.Theme && req.URL.Path == "/cups.css" && (req.Method == http.MethodGet || req.Method == http.MethodHead) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "max-age=300")
		http.ServeContent(w, req, "", time.Time{}, bytes.NewReader(themeCSS))
		return
	}
	switch req.URL.Path {
	case accessPath:
		r.serveAccess(w, req)
		return
	case apiStatus:
		r.serveStatus(w, req)
		return
	case apiName:
		r.serveName(w, req)
		return
	case apiMaintenance:
		r.serveMaintenance(w, req)
		return
	case accessPath + ".js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "max-age=300")
		http.ServeContent(w, req, "", time.Time{}, bytes.NewReader(accessJS))
		return
	}
	// PrintBridge's home page in place of the CUPS start page.
	if r.Theme && req.URL.Path == "/" && (req.Method == http.MethodGet || req.Method == http.MethodHead) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, req, "", time.Time{}, bytes.NewReader(homeHTML))
		return
	}
	// Browsers and iOS ask for these at fixed paths, where CUPS has its own.
	if r.Theme && (req.URL.Path == "/favicon.ico" || req.URL.Path == "/apple-touch-icon.png") {
		icon := "icons/apple-touch-icon.png"
		if req.URL.Path == "/favicon.ico" {
			icon = "icons/favicon-32.png"
		}
		req.URL.Path = themePrefix + icon
	}
	if r.Theme && strings.HasPrefix(req.URL.Path, themePrefix) {
		w.Header().Set("Cache-Control", "max-age=604800")
		themeHandler.ServeHTTP(w, req)
		return
	}

	if r.scan != nil && (req.URL.Path == "/scan" || strings.HasPrefix(req.URL.Path, "/scan/")) {
		r.scan.ServeHTTP(w, req)
		return
	}

	// Local queue names back to the print server's (see hide.go).
	if r.up.Hide {
		req.URL.Path, req.URL.RawPath = r.up.UpstreamPath(req.URL.Path), ""
		if q := req.URL.Query(); r.up.revealQuery(q) {
			req.URL.RawQuery = q.Encode()
		}
		if !isIPP && req.Method == http.MethodPost && strings.HasPrefix(req.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			b, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 1<<20))
			if err != nil {
				http.Error(w, "form too large", http.StatusRequestEntityTooLarge)
				return
			}
			if f, err := url.ParseQuery(string(b)); err == nil && r.up.revealQuery(f) {
				b = []byte(f.Encode())
			}
			req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
		}
	}

	body, length := io.Reader(req.Body), req.ContentLength
	var op goipp.Op
	var alias, printerURI string
	if isIPP {
		// Attributes are decoded and re-encoded; the document that
		// follows them is streamed through untouched.
		hdr := &io.LimitedReader{R: req.Body, N: maxIPPHeader}
		var msg goipp.Message
		if err := msg.Decode(hdr); err != nil {
			if r.Debug {
				log.Printf("debug: %s %s: malformed IPP request: %v", req.RemoteAddr, req.URL.Path, err)
			}
			http.Error(w, "malformed IPP request", http.StatusBadRequest)
			return
		}
		op = goipp.Op(msg.Code)
		alias = r.up.aliasFor(&msg)
		r.up.revealNames(&msg)
		if v := attrMap(msg.Operation)["printer-uri"]; len(v) > 0 {
			printerURI = v[0]
		}
		rewriteURIs(&msg, r.up.toUpstream)
		head, err := msg.EncodeBytes()
		if err != nil {
			http.Error(w, "cannot re-encode IPP request", http.StatusBadRequest)
			return
		}
		body = io.MultiReader(bytes.NewReader(head), req.Body)
		if length >= 0 {
			length += int64(len(head)) - (maxIPPHeader - hdr.N)
		}
	}
	if length == 0 {
		body = nil
	}

	up, err := http.NewRequestWithContext(req.Context(), req.Method, r.up.httpBase()+req.URL.RequestURI(), body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	up.ContentLength = length // -1: chunked
	up.Header = req.Header.Clone()
	for _, h := range hopHeaders {
		up.Header.Del(h)
	}
	// CUPS validates these against its own address.
	local := map[bool]string{false: "http://", true: "https://"}[req.TLS != nil] + host
	for _, h := range []string{"Origin", "Referer"} {
		if v := up.Header.Get(h); strings.HasPrefix(v, local) {
			up.Header.Set(h, r.up.httpBase()+strings.TrimPrefix(v, local))
		}
	}

	resp, err := r.Client.Do(up)
	if err != nil {
		log.Printf("[%s] %s %s: upstream error: %v", r.up.base.Host, req.Method, req.URL.Path, err)
		http.Error(w, "print server unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	out := w.Header()
	for k, v := range resp.Header {
		out[k] = v
	}
	for _, h := range hopHeaders {
		out.Del(h)
	}
	if loc := out.Get("Location"); loc != "" {
		out.Set("Location", r.up.toLocal(loc, host, r.tlsOK))
	}
	if !r.tlsOK {
		// The upstream link may be TLS while ours is not.
		for i, c := range out["Set-Cookie"] {
			out["Set-Cookie"][i] = stripSecure(c)
		}
	}

	ctype := resp.Header.Get("Content-Type")
	upBody := io.Reader(resp.Body)
	if ctype == "" && req.Method != http.MethodHead {
		// CUPS does not always label its CGI pages; look at the body
		// so they still get their links rewritten.
		br := bufio.NewReaderSize(resp.Body, 512)
		head, _ := br.Peek(512)
		upBody = br
		if len(head) > 0 {
			ctype = http.DetectContentType(head)
			out.Set("Content-Type", ctype)
		}
	}
	switch {
	case strings.HasPrefix(ctype, goipp.ContentType):
		rhdr := &io.LimitedReader{R: resp.Body, N: maxIPPHeader}
		var rmsg goipp.Message
		if err := rmsg.Decode(rhdr); err != nil {
			log.Printf("[%s] %s: malformed upstream response: %v", r.up.base.Host, op, err)
			http.Error(w, "malformed upstream response", http.StatusBadGateway)
			return
		}
		rewriteURIs(&rmsg, func(s string) string { return r.up.toLocal(s, host, r.tlsOK) })
		if alias != "" {
			renamePrinter(&rmsg, alias)
		}
		if r.Advertises {
			r.up.relocateUUIDs(&rmsg)
		}
		r.up.hideNames(&rmsg)
		rhead, err := rmsg.EncodeBytes()
		if err != nil {
			http.Error(w, "cannot re-encode upstream response", http.StatusBadGateway)
			return
		}
		out.Del("Content-Length")
		if resp.ContentLength >= 0 {
			out.Set("Content-Length", strconv.FormatInt(resp.ContentLength+int64(len(rhead))-(maxIPPHeader-rhdr.N), 10))
		}
		w.WriteHeader(resp.StatusCode)
		w.Write(rhead)
		io.Copy(w, resp.Body)
		if op == goipp.OpPrintJob || op == goipp.OpCreateJob || op == goipp.OpSendDocument {
			log.Printf("[%s] %s from %s: %s", r.up.base.Host, op, req.RemoteAddr, goipp.Status(rmsg.Code))
		}
		if r.Debug {
			a := attrMap(rmsg.Printer)
			log.Printf("debug: %s %s tls=%v path=%s printer-uri=%s alias=%q -> HTTP %d %s; info=%q model=%q uuid=%q",
				req.RemoteAddr, op, req.TLS != nil, req.URL.Path, printerURI, alias, resp.StatusCode, goipp.Status(rmsg.Code),
				first(a["printer-info"], ""), first(a["printer-make-and-model"], ""), first(a["printer-uuid"], ""))
		}

	case strings.HasPrefix(ctype, "text/html") && req.Method != http.MethodHead:
		page, err := io.ReadAll(io.LimitReader(upBody, maxHTML+1))
		if err != nil || len(page) > maxHTML {
			http.Error(w, "upstream page too large", http.StatusBadGateway)
			return
		}
		page = r.rewriteHTML(page, host)
		if r.up.Hide {
			page = r.up.hideHTML(page)
		}
		if r.Theme {
			nav := strings.ReplaceAll(navHTML(req.URL.Path, r.scan != nil), "$", "$$")
			page = navRe.ReplaceAll(page, []byte("${1}"+nav+"${2}"))
			page = iconLinkRe.ReplaceAll(page, []byte(iconLink))
		} else if r.scan != nil {
			page = navEndRe.ReplaceAll(page, []byte(`${1}<li><a href="/scan/">Scan</a></li>${2}`))
		}
		if p := strings.TrimSuffix(req.URL.Path, "/"); p == "/admin" && resp.StatusCode == http.StatusOK {
			page = bodyEndRe.ReplaceAll(page, []byte(accessScript+"</body>"))
		}
		out.Set("Content-Length", strconv.Itoa(len(page)))
		w.WriteHeader(resp.StatusCode)
		w.Write(page)

	default:
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, upBody)
	}
}

// rewriteHTML replaces the upstream's own address in absolute links.
// CUPS pages mostly use root-relative links, which need no change.
func (r *Relay) rewriteHTML(page []byte, host string) []byte {
	port := r.up.base.Port()
	for _, h := range r.up.knownHosts() {
		if strings.Contains(h, ":") {
			h = "[" + h + "]"
		}
		// Only the host:port form is unambiguous enough to replace.
		page = bytes.ReplaceAll(page, []byte("//"+h+":"+port), []byte("//"+host))
	}
	return page
}

func stripSecure(cookie string) string {
	parts := strings.Split(cookie, ";")
	kept := parts[:0]
	for _, p := range parts {
		if !strings.EqualFold(strings.TrimSpace(p), "secure") {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, ";")
}

// serveAccess reads and changes the administration lock by editing the
// upstream's cupsd.conf through CUPS's own configuration endpoint. The
// caller's credentials are passed along, so CUPS decides who may do
// this: anyone while administration is open, administrators once it is
// locked.
func (r *Relay) serveAccess(w http.ResponseWriter, req *http.Request) {
	conf := func(method string, body []byte) (int, []byte, http.Header, error) {
		up, err := http.NewRequestWithContext(req.Context(), method, r.up.httpBase()+cupsdConf, bytes.NewReader(body))
		if err != nil {
			return 0, nil, nil, err
		}
		if a := req.Header.Get("Authorization"); a != "" {
			up.Header.Set("Authorization", a)
		}
		resp, err := r.Client.Do(up)
		if err != nil {
			return 0, nil, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b, resp.Header, err
	}
	fail := func(code int, hdr http.Header, msg string) {
		if code == http.StatusUnauthorized {
			if v := hdr.Get("WWW-Authenticate"); v != "" {
				w.Header().Set("WWW-Authenticate", v) // the browser asks and retries
			}
			http.Error(w, "login required", http.StatusUnauthorized)
			return
		}
		http.Error(w, msg, http.StatusBadGateway)
	}
	reply := func(locked bool) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintf(w, `{"locked":%v}`+"\n", locked)
	}

	switch req.Method {
	case http.MethodGet:
		code, body, _, err := conf(http.MethodGet, nil)
		switch {
		case err != nil:
			fail(0, nil, "print server unreachable")
		case code == http.StatusOK:
			reply(cupsconf.Locked(body))
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			reply(true) // cannot even read it: locked
		default:
			fail(code, nil, fmt.Sprintf("print server answered %d", code))
		}

	case http.MethodPost:
		if req.Header.Get("X-PrintBridge") == "" { // not sendable cross-site
			http.Error(w, "missing X-PrintBridge header", http.StatusForbidden)
			return
		}
		var q struct{ Locked bool }
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1024)).Decode(&q); err != nil {
			http.Error(w, "malformed request", http.StatusBadRequest)
			return
		}
		code, body, hdr, err := conf(http.MethodGet, nil)
		if err != nil || code != http.StatusOK {
			fail(code, hdr, fmt.Sprintf("cannot read the print server configuration (%d)", code))
			return
		}
		updated := cupsconf.Apply(body, q.Locked)
		if !bytes.Equal(updated, body) {
			code, _, hdr, err = conf(http.MethodPut, updated)
			if err != nil || code/100 != 2 {
				fail(code, hdr, fmt.Sprintf("cannot write the print server configuration (%d)", code))
				return
			}
			log.Printf("[%s] administration lock set to %v by %s", r.up.base.Host, q.Locked, req.RemoteAddr)
		}
		reply(q.Locked)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
