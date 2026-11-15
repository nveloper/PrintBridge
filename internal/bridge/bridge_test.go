package bridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
}

func (f *fakePrinter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		w.Header().Set("Content-Type", "image/png")
		io.WriteString(w, "PNG:"+r.URL.Path)
		return
	}
	var m goipp.Message
	if err := m.Decode(r.Body); err != nil {
		f.t.Errorf("upstream decode: %v", err)
	}
	f.gotHost = r.Host
	f.gotChunked = r.ContentLength < 0
	f.gotURI = attrMap(m.Operation)["printer-uri"][0]
	f.gotDoc, _ = io.ReadAll(r.Body)

	resp := goipp.NewResponse(m.Version, goipp.StatusOk, m.RequestID)
	resp.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
	switch goipp.Op(m.Code) {
	case goipp.OpGetPrinterAttributes:
		pa := &resp.Printer
		pa.Add(goipp.MakeAttr("printer-uri-supported", goipp.TagURI,
			goipp.String("ipp://cups-host:631/printers/Test"), goipp.String("ipps://cups-host:631/printers/Test")))
		pa.Add(goipp.MakeAttribute("printer-info", goipp.TagText, goipp.String("Test Printer")))
		pa.Add(goipp.MakeAttribute("printer-make-and-model", goipp.TagText, goipp.String("Epson L3200 Series")))
		pa.Add(goipp.MakeAttribute("printer-uuid", goipp.TagURI, goipp.String("urn:uuid:1234")))
		pa.Add(goipp.MakeAttribute("printer-icons", goipp.TagURI, goipp.String("http://cups-host:631/icons/Test.png")))
		pa.Add(goipp.MakeAttribute("printer-more-info", goipp.TagURI, goipp.String("https://example.com/elsewhere")))
		pa.Add(goipp.MakeAttribute("color-supported", goipp.TagBoolean, goipp.Boolean(true)))
		pa.Add(goipp.MakeAttribute("copies-supported", goipp.TagRange, goipp.Range{Lower: 1, Upper: 99}))
		pa.Add(goipp.MakeAttr("sides-supported", goipp.TagKeyword, goipp.String("one-sided")))
		pa.Add(goipp.MakeAttr("document-format-supported", goipp.TagMimeType,
			goipp.String("application/vnd.cups-raw"), goipp.String("image/urf"), goipp.String("application/pdf")))
		pa.Add(goipp.MakeAttr("urf-supported", goipp.TagKeyword, goipp.String("W8"), goipp.String("SRGB24"), goipp.String("RS360")))
	case goipp.OpPrintJob:
		resp.Job.Add(goipp.MakeAttribute("job-uri", goipp.TagURI, goipp.String("ipp://cups-host:631/jobs/7")))
		resp.Job.Add(goipp.MakeAttribute("job-id", goipp.TagInteger, goipp.Integer(7)))
	}
	b, _ := resp.EncodeBytes()
	w.Header().Set("Content-Type", goipp.ContentType)
	w.Write(b)
}

func setup(t *testing.T, tlsOK bool) (*fakePrinter, *Printer, *httptest.Server) {
	fp := &fakePrinter{t: t}
	up := httptest.NewServer(fp)
	t.Cleanup(up.Close)
	p := &Printer{ID: "l3206", Upstream: "ipp://" + up.Listener.Addr().String() + "/printers/Test"}
	if err := p.init(); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Listen: ":631", TLS: tlsOK, Printers: []*Printer{p}}
	hc := NewUpstreamClient()
	if _, err := p.Probe(context.Background(), hc); err != nil {
		t.Fatal(err)
	}
	rs := httptest.NewServer(NewRelay(cfg, hc))
	t.Cleanup(rs.Close)
	return fp, p, rs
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
		fp, p, rs := setup(t, true)
		doc := bytes.Repeat([]byte("UNIRAST\x00 page data "), 50000) // ~1 MB
		rm, _ := ippPost(t, rs.URL+"/l3206/printers/Test", "relay.local:631", goipp.OpPrintJob,
			"ipps://relay.local:631/l3206/printers/Test", doc, chunked)

		if fp.gotURI != p.upstream.String() {
			t.Errorf("upstream printer-uri = %q, want %q", fp.gotURI, p.upstream)
		}
		if fp.gotHost != p.upstream.Host {
			t.Errorf("upstream Host = %q, want %q", fp.gotHost, p.upstream.Host)
		}
		if !bytes.Equal(fp.gotDoc, doc) {
			t.Errorf("document corrupted: got %d bytes, want %d", len(fp.gotDoc), len(doc))
		}
		if fp.gotChunked != chunked {
			t.Errorf("upstream chunked = %v, want %v", fp.gotChunked, chunked)
		}
		if got := attrMap(rm.Job)["job-uri"][0]; got != "ipp://relay.local:631/l3206/jobs/7" {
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
	rm, _ := ippPost(t, rs.URL+"/l3206/printers/Test", "192.168.5.9", goipp.OpGetPrinterAttributes,
		"ipp://192.168.5.9/l3206/printers/Test", nil, false)
	a := attrMap(rm.Printer)
	want := []string{"ipp://192.168.5.9:631/l3206/printers/Test", "ipp://192.168.5.9:631/l3206/printers/Test"} // ipps downgraded: TLS off
	if got := a["printer-uri-supported"]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("printer-uri-supported = %q", got)
	}
	if got := a["printer-icons"][0]; got != "http://192.168.5.9:631/l3206/icons/Test.png" {
		t.Errorf("printer-icons = %q", got)
	}
	if got := a["printer-more-info"][0]; got != "https://example.com/elsewhere" {
		t.Errorf("foreign URI was rewritten: %q", got)
	}
	if got := a["printer-uuid"][0]; got != "urn:uuid:1234" {
		t.Errorf("printer-uuid = %q", got)
	}
}

func TestAccessControl(t *testing.T) {
	fp, _, rs := setup(t, true)
	fp.gotURI = ""
	rm, _ := ippPost(t, rs.URL+"/l3206/admin/", "relay:631", goipp.Op(0x4003) /* CUPS-Add-Modify-Printer */, "ipp://relay:631/l3206/printers/Test", nil, false)
	if goipp.Status(rm.Code) != goipp.StatusErrorOperationNotSupported {
		t.Errorf("admin op status = %s", goipp.Status(rm.Code))
	}
	if fp.gotURI != "" {
		t.Error("admin operation reached the upstream")
	}
	for path, want := range map[string]int{
		"/l3206/icons/Test.png": 200,
		"/l3206/admin":          403,
		"/l3206/printers/Test":  403,
		"/other/icons/x.png":    404,
		"/l3206x/icons/x.png":   404,
	} {
		resp, err := http.Get(rs.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, resp.StatusCode, want)
		}
		if want == 200 && string(b) != "PNG:/icons/Test.png" {
			t.Errorf("GET %s body = %q", path, b)
		}
	}
}

func TestTXT(t *testing.T) {
	_, p, _ := setup(t, true)
	info, err := p.Probe(context.Background(), NewUpstreamClient())
	if err != nil {
		t.Fatal(err)
	}
	txt := p.TXT(info, true)
	if txt[0] != "txtvers=1" {
		t.Errorf("first key = %q", txt[0])
	}
	got := map[string]string{}
	for _, e := range txt {
		k, v, _ := strings.Cut(e, "=")
		got[k] = v
	}
	for k, v := range map[string]string{
		"rp": "l3206/printers/Test", "ty": "Epson L3200 Series", "pdl": "application/pdf,image/urf",
		"URF": "W8,SRGB24,RS360", "UUID": "1234", "Color": "T", "Duplex": "F", "Copies": "T", "TLS": "1.2",
	} {
		if got[k] != v {
			t.Errorf("TXT %s = %q, want %q", k, got[k], v)
		}
	}
	if !p.knowsHost("CUPS-Host") {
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
