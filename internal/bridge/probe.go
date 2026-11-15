package bridge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/OpenPrinting/goipp"
)

// Info is what we need to know about an upstream printer in order to
// advertise it as an AirPrint printer.
type Info struct {
	Name      string // printer-info, else printer-name
	MakeModel string
	Location  string
	UUID      string
	Formats   []string // document-format-supported
	URF       []string // urf-supported
	Kind      []string // printer-kind
	Color     bool
	Duplex    bool
	Copies    bool
	MoreInfo  string // printer-more-info (upstream URI)
}

// Probe sends Get-Printer-Attributes to the upstream queue.
func (p *Printer) Probe(ctx context.Context, hc *http.Client) (*Info, error) {
	req := goipp.NewRequest(goipp.DefaultVersion, goipp.OpGetPrinterAttributes, 1)
	req.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
	req.Operation.Add(goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")))
	req.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(p.upstream.String())))
	req.Operation.Add(goipp.MakeAttribute("requested-attributes", goipp.TagKeyword, goipp.String("all")))
	body, err := req.EncodeBytes()
	if err != nil {
		return nil, err
	}
	hr, err := http.NewRequestWithContext(ctx, "POST", p.httpBase()+p.upstream.RequestURI(), bytes.NewReader(body))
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

	a := attrMap(m.Printer)
	// The upstream may name itself differently from how we reach it
	// (ServerName, mDNS name); remember those for response rewriting.
	for _, s := range a["printer-uri-supported"] {
		if u, err := url.Parse(s); err == nil {
			p.learnHost(u.Hostname())
		}
	}
	info := &Info{
		Name:      first(a["printer-info"], first(a["printer-name"], p.ID)),
		MakeModel: first(a["printer-make-and-model"], "Unknown"),
		Location:  first(a["printer-location"], ""),
		UUID:      strings.TrimPrefix(first(a["printer-uuid"], ""), "urn:uuid:"),
		Formats:   a["document-format-supported"],
		URF:       a["urf-supported"],
		Kind:      a["printer-kind"],
		Color:     first(a["color-supported"], "false") == "true",
		MoreInfo:  first(a["printer-more-info"], ""),
	}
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
// service (Bonjour Printing 1.2 plus the AirPrint keys).
func (p *Printer) TXT(i *Info, tlsOK bool) []string {
	rp := p.ID + p.upstream.Path // resource path, no leading slash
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
	loc := i.Location
	if p.Location != "" {
		loc = p.Location
	}
	kv := map[string]string{
		"txtvers":  "1",
		"qtotal":   "1",
		"priority": "0",
		"rp":       rp,
		"ty":       i.MakeModel,
		"product":  "(" + i.MakeModel + ")",
		"note":     loc,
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
