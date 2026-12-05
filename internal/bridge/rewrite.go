package bridge

import (
	"crypto/sha1"
	"fmt"
	"net/url"
	"strings"

	"github.com/OpenPrinting/goipp"
)

// The relay mirrors the upstream server path for path; only the
// authority differs:
//
//	ipp://relay.local:631/printers/Foo  <->  ipp://10.8.0.1:631/printers/Foo
//
// IPP carries absolute URIs inside the message body (printer-uri,
// job-uri, printer-icons, ...), so both directions must be rewritten or
// clients end up talking to an address they cannot reach.

// toUpstream maps a client-side ipp/ipps URI to the upstream one. Other
// schemes (e.g. an http document-uri) are left alone.
func (u *Upstream) toUpstream(s string) string {
	p, err := url.Parse(s)
	if err != nil || (p.Scheme != "ipp" && p.Scheme != "ipps") {
		return s
	}
	p.Scheme, p.Host = u.base.Scheme, u.base.Host
	p.Path, p.RawPath = u.UpstreamPath(p.Path), ""
	return p.String()
}

// toLocal maps an upstream URI to the one the client must use.
// clientHost is the authority the client addressed us with; tlsOK tells
// whether the relay can serve ipps/https. URIs that do not point at the
// upstream are returned unchanged.
func (u *Upstream) toLocal(s, clientHost string, tlsOK bool) string {
	p, err := url.Parse(s)
	if err != nil || !u.knowsHost(p.Hostname()) {
		return s
	}
	switch p.Scheme {
	case "ipp", "http":
	case "ipps":
		if !tlsOK {
			p.Scheme = "ipp"
		}
	case "https":
		if !tlsOK {
			p.Scheme = "http"
		}
	default:
		return s
	}
	p.Host = clientHost
	p.Path, p.RawPath = u.LocalPath(p.Path), ""
	return p.String()
}

// aliasFor returns the configured name of the queue an IPP request is
// addressed to, or "".
func (u *Upstream) aliasFor(m *goipp.Message) string {
	for _, a := range m.Operation {
		if a.Name == "printer-uri" && len(a.Values) > 0 {
			if p, err := url.Parse(a.Values[0].V.String()); err == nil {
				return u.Alias(u.UpstreamPath("/" + strings.Trim(p.Path, "/")))
			}
		}
	}
	return ""
}

// renamePrinter shows the configured name where clients read a
// printer's name from: printer-info is its Name, and iOS's print
// options show printer-make-and-model as the chosen printer.
func renamePrinter(m *goipp.Message, name string) {
	groups := m.AttrGroups()
	for _, g := range groups {
		if g.Tag != goipp.TagPrinterGroup {
			continue
		}
		for i := range g.Attrs {
			switch g.Attrs[i].Name {
			case "printer-info", "printer-make-and-model":
				g.Attrs[i].Values = goipp.Values{{T: goipp.TagText, V: goipp.String(name)}}
			case "printer-dns-sd-name":
				g.Attrs[i].Values = goipp.Values{{T: goipp.TagName, V: goipp.String(name)}}
			}
		}
	}
	m.Groups = groups
}

// LocalUUID is the identity a relay gives an upstream printer on its own
// network. Clients merge printers that share a UUID and then show what
// they remember of the other one (its name, its model), so the relay's
// copy must not reuse the print server's. Derived from this machine, the
// upstream and the original UUID, it stays the same across restarts.
func (u *Upstream) LocalUUID(orig string) string {
	if orig == "" {
		return ""
	}
	h := sha1.Sum([]byte(MDNSHostname() + "\x00" + u.Key() + "\x00" + strings.ToLower(orig)))
	h[6] = h[6]&0x0f | 0x50 // version 5
	h[8] = h[8]&0x3f | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

// relocateUUIDs replaces printer-uuid values with the relay's own.
func (u *Upstream) relocateUUIDs(m *goipp.Message) {
	groups := m.AttrGroups()
	for _, g := range groups {
		for i := range g.Attrs {
			if g.Attrs[i].Name != "printer-uuid" {
				continue
			}
			for j, v := range g.Attrs[i].Values {
				orig := strings.TrimPrefix(v.V.String(), "urn:uuid:")
				g.Attrs[i].Values[j].V = goipp.String("urn:uuid:" + u.LocalUUID(orig))
			}
		}
	}
	m.Groups = groups
}

// rewriteURIs applies f to every uri-typed value in the message,
// including values nested in collections.
func rewriteURIs(m *goipp.Message, f func(string) string) {
	groups := m.AttrGroups()
	for i := range groups {
		rewriteAttrs(groups[i].Attrs, f)
	}
	m.Groups = groups
}

func rewriteAttrs(attrs goipp.Attributes, f func(string) string) {
	for i := range attrs {
		vals := attrs[i].Values
		for j := range vals {
			switch v := vals[j].V.(type) {
			case goipp.String:
				if vals[j].T == goipp.TagURI {
					vals[j].V = goipp.String(f(string(v)))
				}
			case goipp.Collection:
				rewriteAttrs(goipp.Attributes(v), f)
			}
		}
	}
}
