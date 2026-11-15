package bridge

import (
	"net/url"
	"strings"

	"github.com/OpenPrinting/goipp"
)

// The relay exposes every upstream under a path prefix:
//
//	ipp://relay:631/<id>/printers/Foo  <->  ipp://upstream:631/printers/Foo
//	ipp://relay:631/<id>/jobs/12       <->  ipp://upstream:631/jobs/12
//
// IPP carries absolute URIs inside the message body (printer-uri,
// job-uri, printer-icons, ...), so both directions must be rewritten or
// clients end up talking to an address they cannot reach.

func rewritable(scheme string) bool {
	switch scheme {
	case "ipp", "ipps", "http", "https":
		return true
	}
	return false
}

// toUpstream maps a client-side URI to the upstream one. URIs that do
// not point below /<id>/ are returned unchanged.
func (p *Printer) toUpstream(s string) string {
	u, err := url.Parse(s)
	if err != nil || !rewritable(u.Scheme) {
		return s
	}
	rest, ok := stripPrefix(u.Path, p.ID)
	if !ok {
		return s
	}
	u.Path, u.RawPath = rest, ""
	u.Host = p.upstream.Host
	if strings.HasPrefix(u.Scheme, "ipp") {
		u.Scheme = p.upstream.Scheme
	} else {
		u.Scheme = httpScheme(p.upstream.Scheme)
	}
	return u.String()
}

// toLocal maps an upstream URI to the one the client must use.
// clientHost is the authority the client addressed us with; tlsOK tells
// whether the relay can serve ipps/https.
func (p *Printer) toLocal(s, clientHost string, tlsOK bool) string {
	u, err := url.Parse(s)
	if err != nil || !rewritable(u.Scheme) || !p.knowsHost(u.Hostname()) {
		return s
	}
	u.Host = clientHost
	u.Path, u.RawPath = "/"+p.ID+"/"+strings.TrimPrefix(u.Path, "/"), ""
	if !tlsOK {
		switch u.Scheme {
		case "ipps":
			u.Scheme = "ipp"
		case "https":
			u.Scheme = "http"
		}
	}
	return u.String()
}

// stripPrefix removes "/<id>" from path, reporting whether it was there.
func stripPrefix(path, id string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/"+id)
	if !ok || (rest != "" && rest[0] != '/') {
		return "", false
	}
	if rest == "" {
		rest = "/"
	}
	return rest, true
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
