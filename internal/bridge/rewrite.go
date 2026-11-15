package bridge

import (
	"net/url"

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
	return p.String()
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
