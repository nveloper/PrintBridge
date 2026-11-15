package bridge

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"embed"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/OpenPrinting/goipp"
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

//go:embed theme/fonts
var themeFiles embed.FS

var themeHandler = func() http.Handler {
	sub, err := fs.Sub(themeFiles, "theme")
	if err != nil {
		panic(err)
	}
	return http.StripPrefix(themePrefix, http.FileServerFS(sub))
}()

// The first entry of the CUPS navigation bar is the product name,
// linking to the CUPS project site.
var brandRe = regexp.MustCompile(`(?is)(class="cups-header">\s*<ul>\s*<li>)\s*<a\b[^>]*>[^<]*</a>`)

const brandLink = `<a href="/">PrintBridge</a>`

// With a scan service configured, its page joins the navigation bar.
var navEndRe = regexp.MustCompile(`(?is)(class="cups-header">.*?)(</ul>)`)

const scanLink = `<li><a href="/scan/">Scan</a></li>`

// Relay is the HTTP handler mirroring one upstream server: IPP as well
// as its web interface.
type Relay struct {
	up     *Upstream
	port   string // listen port, used when a client omits it in Host
	tlsOK  bool
	Theme  bool
	Client *http.Client
	scan   http.Handler // reverse proxy to the scan service, or nil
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
	if r.Theme && strings.HasPrefix(req.URL.Path, themePrefix) {
		w.Header().Set("Cache-Control", "max-age=604800")
		themeHandler.ServeHTTP(w, req)
		return
	}

	if r.scan != nil && (req.URL.Path == "/scan" || strings.HasPrefix(req.URL.Path, "/scan/")) {
		r.scan.ServeHTTP(w, req)
		return
	}

	body, length := io.Reader(req.Body), req.ContentLength
	var op goipp.Op
	if isIPP {
		// Attributes are decoded and re-encoded; the document that
		// follows them is streamed through untouched.
		hdr := &io.LimitedReader{R: req.Body, N: maxIPPHeader}
		var msg goipp.Message
		if err := msg.Decode(hdr); err != nil {
			http.Error(w, "malformed IPP request", http.StatusBadRequest)
			return
		}
		op = goipp.Op(msg.Code)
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

	case strings.HasPrefix(ctype, "text/html") && req.Method != http.MethodHead:
		page, err := io.ReadAll(io.LimitReader(upBody, maxHTML+1))
		if err != nil || len(page) > maxHTML {
			http.Error(w, "upstream page too large", http.StatusBadGateway)
			return
		}
		page = r.rewriteHTML(page, host)
		if r.Theme {
			page = brandRe.ReplaceAll(page, []byte("${1}"+brandLink))
		}
		if r.scan != nil {
			page = navEndRe.ReplaceAll(page, []byte("${1}"+scanLink+"${2}"))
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
