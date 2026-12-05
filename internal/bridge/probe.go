package bridge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/OpenPrinting/goipp"
)

// Info is what we need to know about an upstream printer in order to
// advertise it as an AirPrint printer.
type Info struct {
	Name      string // alias on this network, else CupsName
	CupsName  string // printer-info, else printer-name
	Alias     string // name set for this network, if any
	State     int    // printer-state: 3 idle, 4 processing, 5 stopped
	Message   string // printer-state-message
	Jobs      int    // queued-job-count
	MakeModel string
	Location  string
	UUID      string
	Formats   []string // document-format-supported
	URF       []string // urf-supported
	Kind      []string // printer-kind
	Color     bool
	Duplex    bool
	Copies    bool
}

// ippCall sends one IPP request (attributes only) to the upstream.
func (u *Upstream) ippCall(ctx context.Context, hc *http.Client, path string, req *goipp.Message) (*goipp.Message, error) {
	req.Operation = append(goipp.Attributes{
		goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")),
		goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")),
	}, req.Operation...)
	body, err := req.EncodeBytes()
	if err != nil {
		return nil, err
	}
	hr, err := http.NewRequestWithContext(ctx, "POST", u.httpBase()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", goipp.ContentType)
	resp, err := hc.Do(hr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream HTTP status %s", resp.Status)
	}
	var m goipp.Message
	if err := m.Decode(io.LimitReader(resp.Body, maxIPPHeader)); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	if st := goipp.Status(m.Code); st >= 0x0100 {
		return nil, fmt.Errorf("upstream IPP status %s", st)
	}
	return &m, nil
}

// Queues returns the resource paths of the printers to advertise: the
// configured ones, or else every queue CUPS reports as shared.
func (u *Upstream) Queues(ctx context.Context, hc *http.Client) ([]string, error) {
	if len(u.Printers) > 0 {
		u.rememberQueues(u.Printers)
		return u.Printers, nil
	}
	const opCupsGetPrinters = 0x4002
	req := goipp.NewRequest(goipp.DefaultVersion, opCupsGetPrinters, 1)
	req.Operation.Add(goipp.MakeAttr("requested-attributes", goipp.TagKeyword,
		goipp.String("printer-uri-supported"), goipp.String("printer-is-shared")))
	m, err := u.ippCall(ctx, hc, "/", req)
	if err != nil {
		return nil, fmt.Errorf("listing queues: %w", err)
	}
	var out []string
	for _, g := range m.AttrGroups() {
		if g.Tag != goipp.TagPrinterGroup {
			continue
		}
		a := attrMap(g.Attrs)
		if first(a["printer-is-shared"], "true") != "true" {
			continue
		}
		if p, err := url.Parse(first(a["printer-uri-supported"], "")); err == nil && p.Path != "" {
			u.learnHost(p.Hostname())
			out = append(out, p.Path)
		}
	}
	sort.Strings(out)
	u.rememberQueues(out)
	return out, nil
}

// Probe sends Get-Printer-Attributes for the queue at path.
func (u *Upstream) Probe(ctx context.Context, hc *http.Client, path string) (*Info, error) {
	req := goipp.NewRequest(goipp.DefaultVersion, goipp.OpGetPrinterAttributes, 1)
	req.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(u.base.String()+path)))
	req.Operation.Add(goipp.MakeAttribute("requested-attributes", goipp.TagKeyword, goipp.String("all")))
	m, err := u.ippCall(ctx, hc, path, req)
	if err != nil {
		return nil, err
	}

	a := attrMap(m.Printer)
	// The upstream may name itself differently from how we reach it
	// (ServerName, mDNS name); remember those for response rewriting.
	for _, s := range a["printer-uri-supported"] {
		if p, err := url.Parse(s); err == nil {
			u.learnHost(p.Hostname())
		}
	}
	info := &Info{
		Name:      first(a["printer-info"], first(a["printer-name"], path)),
		MakeModel: first(a["printer-make-and-model"], "Unknown"),
		Location:  first(a["printer-location"], ""),
		UUID:      strings.TrimPrefix(first(a["printer-uuid"], ""), "urn:uuid:"),
		Formats:   a["document-format-supported"],
		URF:       a["urf-supported"],
		Kind:      a["printer-kind"],
		Color:     first(a["color-supported"], "false") == "true",
		Message:   first(a["printer-state-message"], ""),
	}
	info.State, _ = strconv.Atoi(first(a["printer-state"], "3"))
	info.Jobs, _ = strconv.Atoi(first(a["queued-job-count"], "0"))
	for _, s := range a["sides-supported"] {
		if strings.HasPrefix(s, "two-sided") {
			info.Duplex = true
		}
	}
	for _, at := range m.Printer {
		if at.Name == "copies-supported" && len(at.Values) > 0 {
			if r, ok := at.Values[0].V.(goipp.Range); ok && r.Upper > 1 {
				info.Copies = true
			}
		}
	}
	info.CupsName = info.Name
	u.rememberInfo(path, info.CupsName)
	if n := u.Alias(path); n != "" {
		info.Name, info.Alias = n, n // the name advertised here
	}
	return info, nil
}

func attrMap(attrs goipp.Attributes) map[string][]string {
	m := make(map[string][]string, len(attrs))
	for _, a := range attrs {
		for _, v := range a.Values {
			m[a.Name] = append(m[a.Name], v.V.String())
		}
	}
	return m
}

func first(v []string, def string) string {
	if len(v) > 0 && v[0] != "" {
		return v[0]
	}
	return def
}

// Formats advertised in the pdl key, most useful first. The TXT value is
// capped at 255 bytes, so CUPS's full list cannot be passed through.
var pdlOrder = []string{
	"application/pdf", "image/urf", "image/jpeg", "image/png",
	"image/pwg-raster", "application/postscript", "application/octet-stream",
}

// AirPrintReady reports whether Apple clients can print to the queue:
// they need Apple Raster (image/urf) or PDF.
func (i *Info) AirPrintReady() bool {
	return has(i.Formats, "image/urf") || has(i.Formats, "application/pdf")
}

func has(l []string, s string) bool {
	for _, v := range l {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

// TXT builds the DNS-SD TXT record for the _ipp._tcp / _ipps._tcp
// service (Bonjour Printing 1.2 plus the AirPrint keys). adminHost is
// the relay's own host:port, used for the printer web page link.
func TXT(i *Info, path string, tlsOK bool, adminHost string) []string {
	rp := strings.TrimPrefix(path, "/")
	scheme := "http"
	if tlsOK {
		scheme = "https"
	}
	var pdl []string
	for _, f := range pdlOrder {
		if has(i.Formats, f) {
			pdl = append(pdl, f)
		}
	}
	urf := i.URF
	if len(urf) == 0 && has(i.Formats, "image/urf") {
		// Older CUPS accepts image/urf without reporting
		// urf-supported; it advertises this value itself.
		urf = []string{"DM3"}
	}
	kind := i.Kind
	if len(kind) == 0 {
		kind = []string{"document", "photo"}
	}
	kv := map[string]string{
		"txtvers":  "1",
		"qtotal":   "1",
		"priority": "0",
		"rp":       rp,
		"ty":       first([]string{i.Alias}, i.MakeModel), // iOS shows this as the printer once chosen
		"product":  "(" + i.MakeModel + ")",
		"note":     i.Location,
		"adminurl": scheme + "://" + adminHost + path,
		"pdl":      joinMax(pdl, 240),
		"kind":     joinMax(kind, 240),
		"Color":    tf(i.Color),
		"Duplex":   tf(i.Duplex),
		"Copies":   tf(i.Copies),
		"PaperMax": "legal-A4",
	}
	if len(urf) > 0 {
		kv["URF"] = joinMax(urf, 240)
	}
	if i.UUID != "" {
		kv["UUID"] = i.UUID
	}
	if tlsOK {
		kv["TLS"] = "1.2"
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		if k != "txtvers" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	txt := []string{"txtvers=1"} // must come first
	for _, k := range keys {
		e := k + "=" + kv[k]
		if len(e) > 255 {
			e = e[:255]
		}
		txt = append(txt, e)
	}
	return txt
}

func tf(b bool) string {
	if b {
		return "T"
	}
	return "F"
}

// joinMax joins with commas, dropping trailing items that do not fit.
func joinMax(l []string, max int) string {
	var b strings.Builder
	for _, s := range l {
		if b.Len()+len(s)+1 > max {
			break
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s)
	}
	return b.String()
}
