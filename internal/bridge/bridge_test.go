package bridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenPrinting/goipp"
)

// fakePrinter is a minimal upstream IPP queue at /printers/Test that
// names itself "cups-host" in the URIs it hands out.
type fakePrinter struct {
	t          *testing.T
	gotURI     string
	gotDoc     []byte
	gotHost    string
	gotChunked bool
	gotReferer string
	conf       string // cupsd.conf
	info       string // printer-info once modified
}

func (f *fakePrinter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), goipp.ContentType) {
		f.gotHost = r.Host
		f.gotReferer = r.Header.Get("Referer")
		switch {
		case r.URL.Path == "/admin/conf/cupsd.conf":
			// Like CUPS: readable and writable until locked, then
			// only with credentials.
			if strings.Contains(f.conf, "Require") && r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Basic realm="CUPS"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Method == "PUT" {
				b, _ := io.ReadAll(r.Body)
				f.conf = string(b)
				w.WriteHeader(http.StatusCreated)
				return
			}
			io.WriteString(w, f.conf)
		case strings.HasSuffix(r.URL.Path, ".png"):
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, "PNG:"+r.URL.Path)
		case r.Method == "POST": // admin form
			b, _ := io.ReadAll(r.Body)
			f.gotDoc = b
			w.Header().Set("Location", "https://"+r.Host+"/printers/Test")
			w.WriteHeader(http.StatusSeeOther)
		default:
			w.Header()["Content-Type"] = nil // CUPS CGI pages can arrive unlabelled
			if r.URL.Path != "/unlabelled" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
			}
			w.Header().Add("Set-Cookie", "org.cups.sid=abc; path=/; httponly; secure")
			io.WriteString(w, `<div class="cups-header">
      <ul>
	<li><a href="https://openprinting.github.io/cups/" target="_blank">OpenPrinting CUPS</a></li>
	<li><a href="/">Home</a></li></ul></div>`)
			io.WriteString(w, `<a href="/admin">Admin</a> <a href="http://`+r.Host+`/jobs">Jobs</a></body>`)
		}
		return
	}
	var m goipp.Message
	if err := m.Decode(r.Body); err != nil {
		f.t.Errorf("upstream decode: %v", err)
	}
	f.gotHost = r.Host
	f.gotChunked = r.ContentLength < 0
	if u := attrMap(m.Operation)["printer-uri"]; len(u) > 0 {
		f.gotURI = u[0]
	}
	f.gotDoc, _ = io.ReadAll(r.Body)

	resp := goipp.NewResponse(m.Version, goipp.StatusOk, m.RequestID)
	resp.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
	switch goipp.Op(m.Code) {
	case 0x4002: // CUPS-Get-Printers
		for _, q := range []struct{ name, shared string }{{"Test", "true"}, {"Private", "false"}} {
			var g goipp.Attributes
			g.Add(goipp.MakeAttribute("printer-uri-supported", goipp.TagURI, goipp.String("ipp://cups-host:631/printers/"+q.name)))
			g.Add(goipp.MakeAttribute("printer-is-shared", goipp.TagBoolean, goipp.Boolean(q.shared == "true")))
			resp.Groups = append(resp.Groups, goipp.Group{Tag: goipp.TagPrinterGroup, Attrs: g})
		}
		resp.Groups = append(goipp.Groups{{Tag: goipp.TagOperationGroup, Attrs: resp.Operation}}, resp.Groups...)
	case goipp.OpGetPrinterAttributes:
		pa := &resp.Printer
		pa.Add(goipp.MakeAttr("printer-uri-supported", goipp.TagURI,
			goipp.String("ipp://cups-host:631/printers/Test"), goipp.String("ipps://cups-host:631/printers/Test")))
		info := "Test Printer"
		if f.info != "" {
			info = f.info
		}
		pa.Add(goipp.MakeAttribute("printer-info", goipp.TagText, goipp.String(info)))
		pa.Add(goipp.MakeAttribute("printer-make-and-model", goipp.TagText, goipp.String("Epson L3200 Series")))
		pa.Add(goipp.MakeAttribute("printer-name", goipp.TagName, goipp.String("Test")))
		pa.Add(goipp.MakeAttribute("printer-uuid", goipp.TagURI, goipp.String("urn:uuid:1234")))
		pa.Add(goipp.MakeAttribute("printer-icons", goipp.TagURI, goipp.String("http://cups-host:631/icons/Test.png")))
		pa.Add(goipp.MakeAttribute("printer-more-info", goipp.TagURI, goipp.String("https://example.com/elsewhere")))
		pa.Add(goipp.MakeAttribute("color-supported", goipp.TagBoolean, goipp.Boolean(true)))
		pa.Add(goipp.MakeAttribute("copies-supported", goipp.TagRange, goipp.Range{Lower: 1, Upper: 99}))
		pa.Add(goipp.MakeAttr("sides-supported", goipp.TagKeyword, goipp.String("one-sided")))
		pa.Add(goipp.MakeAttr("document-format-supported", goipp.TagMimeType,
			goipp.String("application/vnd.cups-raw"), goipp.String("image/urf"), goipp.String("application/pdf")))
		pa.Add(goipp.MakeAttr("urf-supported", goipp.TagKeyword, goipp.String("W8"), goipp.String("SRGB24"), goipp.String("RS360")))
	case 0x4003: // CUPS-Add-Modify-Printer
		if strings.Contains(f.conf, "Require") && r.Header.Get("Authorization") == "" {
			resp.Code = goipp.Code(goipp.StatusErrorNotAuthenticated)
			break
		}
		f.info = attrMap(m.Printer)["printer-info"][0]
	case goipp.OpPrintJob:
		resp.Job.Add(goipp.MakeAttribute("job-uri", goipp.TagURI, goipp.String("ipp://cups-host:631/jobs/7")))
		resp.Job.Add(goipp.MakeAttribute("job-id", goipp.TagInteger, goipp.Integer(7)))
	}
	b, _ := resp.EncodeBytes()
	w.Header().Set("Content-Type", goipp.ContentType)
	w.Write(b)
}

func setup(t *testing.T, tlsOK bool) (*fakePrinter, *Upstream, *httptest.Server) {
	fp := &fakePrinter{t: t}
	us := httptest.NewServer(fp)
	t.Cleanup(us.Close)
	up := &Upstream{URL: "ipp://" + us.Listener.Addr().String()}
	if err := up.init(); err != nil {
		t.Fatal(err)
	}
	hc := NewUpstreamClient()
	if _, err := up.Probe(context.Background(), hc, "/printers/Test"); err != nil {
		t.Fatal(err)
	}
	rs := httptest.NewServer(NewRelay(up, 631, tlsOK, hc))
	t.Cleanup(rs.Close)
	return fp, up, rs
}

func ippPost(t *testing.T, url, host string, op goipp.Op, printerURI string, doc []byte, chunked bool) (*goipp.Message, []byte) {
	m := goipp.NewRequest(goipp.DefaultVersion, op, 42)
	m.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
	m.Operation.Add(goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")))
	m.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(printerURI)))
	b, _ := m.EncodeBytes()
	var body io.Reader = bytes.NewReader(append(b, doc...))
	if chunked {
		body = io.MultiReader(body) // hides the length from net/http
	}
	req, _ := http.NewRequest("POST", url, body)
	req.Host = host
	req.Header.Set("Content-Type", goipp.ContentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %s", resp.Status)
	}
	var rm goipp.Message
	if err := rm.Decode(resp.Body); err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(resp.Body)
	return &rm, rest
}

func TestPrintJobRelay(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		fp, up, rs := setup(t, true)
		doc := bytes.Repeat([]byte("UNIRAST\x00 page data "), 50000) // ~1 MB
		rm, _ := ippPost(t, rs.URL+"/printers/Test", "relay.local:631", goipp.OpPrintJob,
			"ipps://relay.local:631/printers/Test", doc, chunked)

		if want := up.base.String() + "/printers/Test"; fp.gotURI != want {
			t.Errorf("upstream printer-uri = %q, want %q", fp.gotURI, want)
		}
		if fp.gotHost != up.base.Host {
			t.Errorf("upstream Host = %q, want %q", fp.gotHost, up.base.Host)
		}
		if !bytes.Equal(fp.gotDoc, doc) {
			t.Errorf("document corrupted: got %d bytes, want %d", len(fp.gotDoc), len(doc))
		}
		if fp.gotChunked != chunked {
			t.Errorf("upstream chunked = %v, want %v", fp.gotChunked, chunked)
		}
		if got := attrMap(rm.Job)["job-uri"][0]; got != "ipp://relay.local:631/jobs/7" {
			t.Errorf("job-uri = %q", got)
		}
		if rm.RequestID != 42 {
			t.Errorf("request id = %d", rm.RequestID)
		}
	}
}

func TestPrinterAttributesRewrite(t *testing.T) {
	_, _, rs := setup(t, false)
	// Host header without a port: the listen port must be filled in.
	rm, _ := ippPost(t, rs.URL+"/printers/Test", "192.168.5.9", goipp.OpGetPrinterAttributes,
		"ipp://192.168.5.9/printers/Test", nil, false)
	a := attrMap(rm.Printer)
	want := []string{"ipp://192.168.5.9:631/printers/Test", "ipp://192.168.5.9:631/printers/Test"} // ipps downgraded: TLS off
	if got := a["printer-uri-supported"]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("printer-uri-supported = %q", got)
	}
	if got := a["printer-icons"][0]; got != "http://192.168.5.9:631/icons/Test.png" {
		t.Errorf("printer-icons = %q", got)
	}
	if got := a["printer-more-info"][0]; got != "https://example.com/elsewhere" {
		t.Errorf("foreign URI was rewritten: %q", got)
	}
	if got := a["printer-uuid"][0]; got != "urn:uuid:1234" {
		t.Errorf("printer-uuid = %q", got)
	}
}

func TestWebInterface(t *testing.T) {
	fp, up, rs := setup(t, false)
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(method, path, body string) (*http.Response, string) {
		req, _ := http.NewRequest(method, rs.URL+path, strings.NewReader(body))
		req.Host = "relay.local:631"
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Referer", "http://relay.local:631/admin")
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	resp, page := get("GET", "/printers/Test", "")
	if want := `<a href="/admin">Admin</a> <a href="http://relay.local:631/jobs">Jobs</a>`; !strings.Contains(page, want) {
		t.Errorf("page = %q", page)
	}
	if !strings.Contains(page, "OpenPrinting CUPS") {
		t.Errorf("unthemed page was rebranded: %q", page)
	}
	if c := resp.Header.Get("Set-Cookie"); strings.Contains(c, "secure") || !strings.Contains(c, "org.cups.sid=abc") {
		t.Errorf("cookie = %q", c)
	}
	if fp.gotHost != up.base.Host {
		t.Errorf("upstream Host = %q", fp.gotHost)
	}
	if want := "http://" + up.base.Host + "/admin"; fp.gotReferer != want {
		t.Errorf("upstream Referer = %q, want %q", fp.gotReferer, want)
	}

	resp, page = get("GET", "/unlabelled", "")
	if !strings.Contains(page, `href="http://relay.local:631/jobs"`) || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Errorf("unlabelled page not treated as HTML: %q %q", resp.Header.Get("Content-Type"), page)
	}

	resp, _ = get("POST", "/admin", "op=add-printer")
	if string(fp.gotDoc) != "op=add-printer" {
		t.Errorf("form body = %q", fp.gotDoc)
	}
	if loc := resp.Header.Get("Location"); resp.StatusCode != 303 || loc != "http://relay.local:631/printers/Test" {
		t.Errorf("redirect = %d %q", resp.StatusCode, loc)
	}

	if _, body := get("GET", "/icons/Test.png", ""); body != "PNG:/icons/Test.png" {
		t.Errorf("icon = %q", body)
	}

	// With TLS available, browsers on plain HTTP are sent to https.
	_, _, rs2 := setup(t, true)
	req, _ := http.NewRequest("GET", rs2.URL+"/admin?x=1", nil)
	req.Host = "relay.local"
	req.Header.Set("Accept", "text/html,*/*")
	resp2, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if loc := resp2.Header.Get("Location"); resp2.StatusCode != 307 || loc != "https://relay.local:631/admin?x=1" {
		t.Errorf("https redirect = %d %q", resp2.StatusCode, loc)
	}
}

func TestQueuesAndTXT(t *testing.T) {
	_, up, _ := setup(t, true)
	hc := NewUpstreamClient()
	queues, err := up.Queues(context.Background(), hc)
	if err != nil || len(queues) != 1 || queues[0] != "/printers/Test" {
		t.Fatalf("queues = %v, %v", queues, err)
	}
	info, err := up.Probe(context.Background(), hc, queues[0])
	if err != nil {
		t.Fatal(err)
	}
	txt := TXT(info, queues[0], true, "relay.local:631")
	if txt[0] != "txtvers=1" {
		t.Errorf("first key = %q", txt[0])
	}
	got := map[string]string{}
	for _, e := range txt {
		k, v, _ := strings.Cut(e, "=")
		got[k] = v
	}
	for k, v := range map[string]string{
		"rp": "printers/Test", "ty": "Epson L3200 Series", "pdl": "application/pdf,image/urf",
		"URF": "W8,SRGB24,RS360", "UUID": "1234", "Color": "T", "Duplex": "F", "Copies": "T", "TLS": "1.2",
		"adminurl": "https://relay.local:631/printers/Test",
	} {
		if got[k] != v {
			t.Errorf("TXT %s = %q, want %q", k, got[k], v)
		}
	}
	if !up.knowsHost("CUPS-Host") {
		t.Error("upstream self-name not learned")
	}
}

func TestSplitTLS(t *testing.T) {
	cert, err := LoadOrCreateCert(t.TempDir(), "relay")
	if err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	plain, secure := SplitTLS(ln, &tls.Config{Certificates: []tls.Certificate{cert}})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			io.WriteString(w, "tls")
		} else {
			io.WriteString(w, "plain")
		}
	})}
	go srv.Serve(plain)
	go srv.Serve(secure)
	defer srv.Close()
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	for scheme, want := range map[string]string{"http": "plain", "https": "tls"} {
		resp, err := hc.Get(scheme + "://" + ln.Addr().String() + "/")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != want {
			t.Errorf("%s: got %q", scheme, b)
		}
	}
}

func TestTheme(t *testing.T) {
	fp, up, _ := setup(t, false)
	for _, themed := range []bool{true, false} {
		relay := NewRelay(up, 631, false, NewUpstreamClient())
		relay.Theme = themed
		rs := httptest.NewServer(relay)
		fp.gotHost = ""
		resp, err := http.Get(rs.URL + "/cups.css")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		defer rs.Close()
		if got := bytes.Equal(b, themeCSS); got != themed {
			t.Errorf("theme=%v: built-in stylesheet served = %v", themed, got)
		}
		if reached := fp.gotHost != ""; reached == themed {
			t.Errorf("theme=%v: upstream reached = %v", themed, reached)
		}

		req, _ := http.NewRequest("GET", rs.URL+"/printers/", nil)
		req.Header.Set("Accept", "text/html")
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		branded := strings.Contains(string(b), `<li>`+brandLink+`</li>`) && !strings.Contains(string(b), "OpenPrinting")
		if branded != themed {
			t.Errorf("theme=%v: rebranded = %v: %s", themed, branded, b)
		}
		if !strings.Contains(string(b), `<li><a href="/">Home</a></li>`) {
			t.Errorf("navigation damaged: %s", b)
		}

		resp, err = http.Get(rs.URL + "/.printbridge/fonts/google-sans-flex/google-sans-flex-latin-wght-normal.woff2")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if ok := resp.StatusCode == 200 && resp.Header.Get("Content-Type") == "font/woff2"; ok != themed {
			t.Errorf("theme=%v: font served = %v (%d %s)", themed, ok, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}
}

func TestScanMount(t *testing.T) {
	fp, up, _ := setup(t, false)
	scanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "scan:"+r.Method+" "+r.URL.Path+" "+r.Header.Get("X-PrintBridge"))
	}))
	defer scanSrv.Close()
	up.ScanURL = scanSrv.URL
	if err := up.init(); err != nil {
		t.Fatal(err)
	}
	rs := httptest.NewServer(NewRelay(up, 631, false, NewUpstreamClient()))
	defer rs.Close()

	fp.gotHost = ""
	req, _ := http.NewRequest("DELETE", rs.URL+"/scan/files/a.pdf", nil)
	req.Header.Set("X-PrintBridge", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "scan:DELETE /scan/files/a.pdf 1" || fp.gotHost != "" {
		t.Errorf("scan request: %q (print server reached: %v)", b, fp.gotHost != "")
	}

	// Paths that merely start with "scan" still go to the print server.
	resp, _ = http.Get(rs.URL + "/scanner.png")
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "PNG:/scanner.png" {
		t.Errorf("/scanner.png = %q", b)
	}

	req, _ = http.NewRequest("GET", rs.URL+"/printers/", nil)
	req.Header.Set("Accept", "text/html")
	resp, _ = http.DefaultClient.Do(req)
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `<li><a href="/">Home</a></li><li><a href="/scan/">Scan</a></li></ul>`) {
		t.Errorf("Scan link not added to the navigation: %s", b)
	}
}

func TestAccessLock(t *testing.T) {
	fp, _, rs := setup(t, false)
	fp.conf = "<Location /admin/conf>\n  Order allow,deny\n</Location>\n"
	call := func(method, body string, hdr map[string]string) (int, string, http.Header) {
		req, _ := http.NewRequest(method, rs.URL+"/.printbridge/access", strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(b)), resp.Header
	}
	own := map[string]string{"X-PrintBridge": "1"}

	if code, body, _ := call("GET", "", nil); code != 200 || body != `{"locked":false}` {
		t.Errorf("initial state = %d %s", code, body)
	}
	if code, _, _ := call("POST", `{"locked":true}`, nil); code != 403 {
		t.Errorf("cross-site style POST = %d", code)
	}
	if code, body, _ := call("POST", `{"locked":true}`, own); code != 200 || body != `{"locked":true}` {
		t.Errorf("lock = %d %s", code, body)
	}
	if !strings.Contains(fp.conf, "<Location /admin/conf>\n  AuthType Default\n  Require user @SYSTEM\n") {
		t.Errorf("config after lock: %q", fp.conf)
	}
	if code, body, _ := call("GET", "", nil); code != 200 || body != `{"locked":true}` {
		t.Errorf("locked state = %d %s", code, body)
	}
	// Unlocking needs a login; the challenge reaches the browser.
	code, _, hdr := call("POST", `{"locked":false}`, own)
	if code != 401 || hdr.Get("WWW-Authenticate") != `Basic realm="CUPS"` {
		t.Errorf("unlock without login = %d %q", code, hdr.Get("WWW-Authenticate"))
	}
	if !strings.Contains(fp.conf, "Require") {
		t.Error("unlocked without credentials")
	}
	own["Authorization"] = "Basic YWRtaW46cHc="
	if code, body, _ := call("POST", `{"locked":false}`, own); code != 200 || body != `{"locked":false}` || strings.Contains(fp.conf, "Require") {
		t.Errorf("unlock with login = %d %s; config %q", code, body, fp.conf)
	}

	// The switch is added to the Administration page only.
	for path, want := range map[string]bool{"/admin": true, "/admin/": true, "/printers/": false} {
		req, _ := http.NewRequest("GET", rs.URL+path, nil)
		req.Header.Set("Accept", "text/html")
		resp, _ := http.DefaultClient.Do(req)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if got := strings.Contains(string(b), "/.printbridge/access.js"); got != want {
			t.Errorf("%s: switch script present = %v", path, got)
		}
	}
}

func TestLanInterfaces(t *testing.T) {
	lan := net.FlagUp | net.FlagBroadcast | net.FlagMulticast
	all := []net.Interface{
		{Name: "lo", Flags: net.FlagUp | net.FlagLoopback | net.FlagMulticast},
		{Name: "ens18", Flags: lan},
		{Name: "eth1", Flags: lan},               // no address
		{Name: "eth2", Flags: lan &^ net.FlagUp}, // down
		{Name: "wg0", Flags: net.FlagUp | net.FlagPointToPoint},
		{Name: "tun0", Flags: net.FlagUp | net.FlagPointToPoint | net.FlagMulticast},
		{Name: "tap0", Flags: lan},
		{Name: "docker0", Flags: lan},
		{Name: "veth12ab", Flags: lan},
		{Name: "vmbr0", Flags: lan},
	}
	got := lanInterfaces(all, func(i net.Interface) bool { return i.Name != "eth1" })
	var names []string
	for _, i := range got {
		names = append(names, i.Name)
	}
	if strings.Join(names, ",") != "ens18,vmbr0" {
		t.Errorf("got %v, want [ens18 vmbr0]", names)
	}
}

func TestAdvertisedName(t *testing.T) {
	_, up, _ := setup(t, true)
	hc := NewUpstreamClient()
	info, err := up.Probe(context.Background(), hc, "/printers/Test")
	if err != nil {
		t.Fatal(err)
	}
	orig := info.Name
	for _, key := range []string{"Test", "printers/Test", "/printers/Test/"} {
		u := &Upstream{URL: up.URL, Names: map[string]string{key: " 원격 프린터 "}}
		if err := u.init(); err != nil {
			t.Fatal(err)
		}
		info, err := u.Probe(context.Background(), hc, "/printers/Test")
		if err != nil {
			t.Fatal(err)
		}
		if info.Name != "원격 프린터" || info.MakeModel == "" {
			t.Errorf("key %q: name %q (was %q)", key, info.Name, orig)
		}
		txt := strings.Join(TXT(info, "/printers/Test", true, "relay.local:631"), "|") + "|"
		if !strings.Contains(txt, "|ty=원격 프린터|") || !strings.Contains(txt, "product=(Epson L3200 Series)") {
			t.Errorf("TXT: %s", txt)
		}
	}
	bad := &Upstream{URL: up.URL, Names: map[string]string{"Test": " "}}
	if bad.init() == nil {
		t.Error("blank name accepted")
	}
}

func TestFavicon(t *testing.T) {
	page := []byte(`<head><LINK REL="SHORTCUT ICON" HREF="/apple-touch-icon.png" TYPE="image/png"></head>`)
	if got := string(iconLinkRe.ReplaceAll(page, []byte(iconLink))); got != "<head>"+iconLink+"</head>" {
		t.Errorf("icon link: %s", got)
	}
	rec := httptest.NewRecorder()
	themeHandler.ServeHTTP(rec, httptest.NewRequest("GET", themePrefix+"icons/favicon.svg", nil))
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "svg") {
		t.Errorf("favicon: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestAliasInIPPResponse(t *testing.T) {
	_, up, rs := setup(t, true)
	up.Names = map[string]string{"/printers/Test": "거실 프린터"}
	rm, _ := ippPost(t, rs.URL+"/printers/Test", "relay.local:631", goipp.OpGetPrinterAttributes,
		"ipp://relay.local:631/printers/Test", nil, false)
	got := map[string]string{}
	for _, a := range rm.Printer {
		got[a.Name] = a.Values[0].V.String()
	}
	if got["printer-info"] != "거실 프린터" || got["printer-make-and-model"] != "거실 프린터" {
		t.Errorf("attributes: %v", got)
	}
	// Other queues keep their own name.
	up.Names = map[string]string{"/printers/Other": "x"}
	rm, _ = ippPost(t, rs.URL+"/printers/Test", "relay.local:631", goipp.OpGetPrinterAttributes,
		"ipp://relay.local:631/printers/Test", nil, false)
	for _, a := range rm.Printer {
		if a.Name == "printer-info" && a.Values[0].V.String() != "Test Printer" {
			t.Errorf("unaliased queue renamed: %v", a.Values)
		}
	}
}

func TestFixedIconPaths(t *testing.T) {
	r := NewRelay(&Upstream{}, 631, false, nil)
	r.Theme = true
	for _, p := range []string{"/apple-touch-icon.png", "/favicon.ico", themePrefix + "icons/favicon-32.png"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
}

func postName(t *testing.T, url, queue, name, auth string) (int, string) {
	req, _ := http.NewRequest("POST", url+apiName, strings.NewReader(`{"queue":"`+queue+`","name":"`+name+`"}`))
	req.Header.Set("X-PrintBridge", "1")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func getStatus(t *testing.T, url string) homeStatus {
	resp, err := http.Get(url + apiStatus)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st homeStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestHomeRelayNames(t *testing.T) {
	fp, up, _ := setup(t, false)
	store, err := OpenNameStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	up.Store = store
	relay := NewRelay(up, 631, false, NewUpstreamClient())
	relay.Advertises, relay.Interfaces = true, []string{"ens18"}
	rs := httptest.NewServer(relay)
	defer rs.Close()

	st := getStatus(t, rs.URL)
	if st.Role != "relay" || len(st.Printers) != 1 || st.Printers[0].Name != "Test Printer" || st.Printers[0].Alias != "" {
		t.Fatalf("status: %+v", st)
	}
	changed := store.Changed()
	if code, b := postName(t, rs.URL, "/printers/Test", " 거실 프린터 ", ""); code != 200 {
		t.Fatalf("set: %d %s", code, b)
	}
	select {
	case <-changed:
	default:
		t.Error("advertiser not woken")
	}
	st = getStatus(t, rs.URL)
	if p := st.Printers[0]; p.Name != "거실 프린터" || p.Alias != "거실 프린터" || p.CupsName != "Test Printer" {
		t.Errorf("after set: %+v", p)
	}
	if fp.info != "" {
		t.Error("relay changed the print server's name")
	}
	// Survives a restart.
	again, _ := OpenNameStore(filepath.Dir(store.path))
	if again.get(up.Key(), "/printers/Test") != "거실 프린터" {
		t.Error("name not persisted")
	}
	if code, _ := postName(t, rs.URL, "/printers/Nope", "x", ""); code != 404 {
		t.Errorf("unknown queue: %d", code)
	}
	if code, _ := postName(t, rs.URL, "/printers/Test", strings.Repeat("가", 22), ""); code != 400 {
		t.Errorf("66-byte name: %d", code)
	}
	// Locked: a login is needed.
	fp.conf = "<Location /admin>\n  Require user @SYSTEM\n</Location>\n"
	if code, _ := postName(t, rs.URL, "/printers/Test", "x", ""); code != 401 {
		t.Errorf("locked without login: %d", code)
	}
	if code, _ := postName(t, rs.URL, "/printers/Test", "", "Basic YWRtaW46cHc="); code != 200 {
		t.Errorf("locked with login: %d", code)
	}
	if st = getStatus(t, rs.URL); st.Printers[0].Name != "Test Printer" {
		t.Errorf("reset: %+v", st.Printers[0])
	}
}

func TestHomeServerNames(t *testing.T) {
	fp, _, rs := setup(t, false) // CUPS announces: names go to CUPS
	if st := getStatus(t, rs.URL); st.Role != "server" {
		t.Fatalf("role %q", st.Role)
	}
	if code, b := postName(t, rs.URL, "/printers/Test", "Office", ""); code != 200 || fp.info != "Office" {
		t.Fatalf("set: %d %s, info %q", code, b, fp.info)
	}
	if code, _ := postName(t, rs.URL, "/printers/Test", "", ""); code != 400 {
		t.Errorf("empty name: %d", code)
	}
	fp.conf = "Require user @SYSTEM"
	if code, _ := postName(t, rs.URL, "/printers/Test", "x", ""); code != 401 {
		t.Errorf("locked: %d", code)
	}
}

func TestHomePage(t *testing.T) {
	_, up, _ := setup(t, false)
	relay := NewRelay(up, 631, false, NewUpstreamClient())
	relay.Theme = true
	rec := httptest.NewRecorder()
	relay.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "/.printbridge/api/status") {
		t.Errorf("home: %d", rec.Code)
	}
	nav := navHTML("/printers/Test", false)
	if !strings.Contains(nav, `<a class="active" href="/printers/">`) || strings.Contains(nav, "/scan/") || strings.Contains(nav, `class="active" href="/"`) {
		t.Errorf("nav: %s", nav)
	}
}

func TestRelayUUID(t *testing.T) {
	_, up, _ := setup(t, false)
	own := up.LocalUUID("1234")
	if own == "" || own == "1234" || own != up.LocalUUID("1234") || len(own) != 36 || own[14] != '5' {
		t.Fatalf("LocalUUID = %q", own)
	}
	relay := NewRelay(up, 631, false, NewUpstreamClient())
	relay.Advertises = true
	rs := httptest.NewServer(relay)
	defer rs.Close()
	rm, _ := ippPost(t, rs.URL+"/printers/Test", "relay.local:631", goipp.OpGetPrinterAttributes,
		"ipp://relay.local:631/printers/Test", nil, false)
	if got := attrMap(rm.Printer)["printer-uuid"]; len(got) != 1 || got[0] != "urn:uuid:"+own {
		t.Errorf("printer-uuid = %v, want %s", got, own)
	}
	// The print server's own pages keep the real one.
	_, _, plain := setup(t, false)
	rm, _ = ippPost(t, plain.URL+"/printers/Test", "relay.local:631", goipp.OpGetPrinterAttributes,
		"ipp://relay.local:631/printers/Test", nil, false)
	if got := attrMap(rm.Printer)["printer-uuid"]; got[0] != "urn:uuid:1234" {
		t.Errorf("server printer-uuid = %v", got)
	}
}

func TestHiddenQueueNames(t *testing.T) {
	fp, up, _ := setup(t, false)
	up.Hide = true
	hc := NewUpstreamClient()
	if _, err := up.Queues(context.Background(), hc); err != nil {
		t.Fatal(err)
	}
	// Without an alias the print server's description names it.
	if got := up.LocalPath("/printers/Test"); got != "/printers/Test_Printer" {
		t.Errorf("local path without alias = %q", got)
	}
	up.Names = map[string]string{"/printers/Test": "Vault Print"}
	if got := up.LocalPath("/printers/Test"); got != "/printers/Vault_Print" {
		t.Fatalf("local path = %q", got)
	}
	for in, want := range map[string]string{
		"/printers/vault_print": "/printers/Test", "/icons/Vault_Print.png": "/icons/Test.png",
		"/printers/Other": "/printers/Other", "/admin": "/admin",
	} {
		if got := up.UpstreamPath(in); got != want {
			t.Errorf("UpstreamPath(%s) = %s, want %s", in, got, want)
		}
	}

	relay := NewRelay(up, 631, false, hc)
	relay.Advertises = true
	rs := httptest.NewServer(relay)
	defer rs.Close()
	rm, _ := ippPost(t, rs.URL+"/printers/Vault_Print", "relay.local:631", goipp.OpGetPrinterAttributes,
		"ipp://relay.local:631/printers/Vault_Print", nil, false)
	if want := up.base.String() + "/printers/Test"; fp.gotURI != want {
		t.Errorf("upstream got %s, want %s", fp.gotURI, want)
	}
	for _, a := range rm.Printer {
		for _, v := range a.Values {
			if strings.Contains(v.V.String(), "Test") && !strings.Contains(v.V.String(), "Test Printer") {
				t.Errorf("%s leaks the queue name: %s", a.Name, v.V)
			}
		}
	}
	got := attrMap(rm.Printer)
	if got["printer-name"][0] != "Vault_Print" || got["printer-icons"][0] != "http://relay.local:631/icons/Vault_Print.png" {
		t.Errorf("printer-name %v, icons %v", got["printer-name"], got["printer-icons"])
	}
	txt := strings.Join(TXT(&Info{MakeModel: "x"}, up.LocalPath("/printers/Test"), false, "relay.local:631"), " ")
	if !strings.Contains(txt, "rp=printers/Vault_Print") || strings.Contains(txt, "Test") {
		t.Errorf("TXT: %s", txt)
	}

	page := up.hideHTML([]byte(`<a href="/printers/Test">Test</a> <input name="PRINTER_NAME" value="Test"> TestPrinter Tests`))
	if string(page) != `<a href="/printers/Vault_Print">Vault_Print</a> <input name="PRINTER_NAME" value="Vault_Print"> TestPrinter Tests` {
		t.Errorf("page: %s", page)
	}
	q := url.Values{"PRINTER_NAME": {"Vault_Print"}, "OP": {"start-printer"}, "uri": {"/printers/Vault_Print"}}
	if !up.revealQuery(q) || q.Get("PRINTER_NAME") != "Test" || q.Get("uri") != "/printers/Test" || q.Get("OP") != "start-printer" {
		t.Errorf("query: %v", q)
	}
}

func TestMaintenance(t *testing.T) {
	fp, _, rs := setup(t, false) // the print server's own pages
	post := func(url, action string) int {
		req, _ := http.NewRequest("POST", url+apiMaintenance, strings.NewReader(`{"queue":"/printers/Test","action":"`+action+`"}`))
		req.Header.Set("X-PrintBridge", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if st := getStatus(t, rs.URL); !st.Printers[0].Maintenance {
		t.Error("maintenance not offered for an Epson printer")
	}
	if code := post(rs.URL, "nozzle-check"); code != 200 || !bytes.Equal(fp.gotDoc, epsonCommand("NC")) {
		t.Fatalf("nozzle check: %d, sent %q", code, fp.gotDoc)
	}
	if !bytes.Contains(fp.gotDoc, []byte("REMOTE1NC\x02\x00\x00\x00\x1b\x00\x00\x00\x1b\x00")) {
		t.Errorf("command bytes: %q", fp.gotDoc)
	}
	if code := post(rs.URL, "head-clean"); code != 200 || !bytes.Contains(fp.gotDoc, []byte("REMOTE1CH\x02\x00")) {
		t.Errorf("head clean: %d", code)
	}
	if code := post(rs.URL, "power-clean"); code != 400 {
		t.Errorf("unknown action: %d", code)
	}
	fp.conf = "Require user @SYSTEM"
	fp.gotDoc = nil
	if code := post(rs.URL, "head-clean"); code != 401 || len(fp.gotDoc) != 0 {
		t.Errorf("locked: %d, sent %q", code, fp.gotDoc)
	}

	_, up, _ := setup(t, false)
	relay := NewRelay(up, 631, false, NewUpstreamClient())
	relay.Advertises = true
	rr := httptest.NewServer(relay)
	defer rr.Close()
	if code := post(rr.URL, "nozzle-check"); code != 403 {
		t.Errorf("from a relay: %d", code)
	}
	if st := getStatus(t, rr.URL); st.Printers[0].Maintenance {
		t.Error("maintenance offered on a relay")
	}
}
