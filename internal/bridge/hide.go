package bridge

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/OpenPrinting/goipp"
)

// On a relay the print server's queue names stay out of sight: each
// queue is published under a local name (its alias on this network, or
// failing that the print server's description), and paths, IPP
// attributes and pages are translated in both directions. Clients on
// the relay's network then see a printer of its own and never one they
// may remember from the print server's network.

// slug turns a printer name into a queue name usable in a URL path.
func slug(name string) string {
	var b strings.Builder
	under := false
	for _, r := range strings.TrimSpace(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '.' {
			b.WriteRune(r)
			under = false
		} else if !under {
			b.WriteByte('_')
			under = true
		}
	}
	return strings.Trim(b.String(), "_.")
}

// rememberQueues records the queue paths last listed by the print
// server; the name mapping is built from them.
func (u *Upstream) rememberQueues(qs []string) {
	u.mu.Lock()
	u.queues = append([]string(nil), qs...)
	u.mu.Unlock()
}

func (u *Upstream) knownQueues() []string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.queues
}

func (u *Upstream) rememberInfo(q, name string) {
	u.mu.Lock()
	if u.infos == nil {
		u.infos = map[string]string{}
	}
	u.infos[q] = name
	u.mu.Unlock()
}

// infoName is the print server's description of a queue, as last seen.
func (u *Upstream) infoName(q string) string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.infos[q]
}

// localNames maps upstream queue names (the last path element) to local
// ones and back. Empty when nothing is hidden.
func (u *Upstream) localNames() (toLocal, toUp map[string]string) {
	toLocal, toUp = map[string]string{}, map[string]string{}
	if !u.Hide {
		return
	}
	for _, q := range u.knownQueues() {
		up := q[strings.LastIndex(q, "/")+1:]
		name := u.Alias(q)
		if name == "" {
			name = u.infoName(q)
		}
		local := slug(name)
		if local == "" {
			local = "Printer"
		}
		for base, i := local, 2; ; i++ { // two queues, one name: number them
			if _, taken := toUp[strings.ToLower(local)]; !taken {
				break
			}
			local = base + "_" + strconv.Itoa(i)
		}
		toLocal[up] = local
		toUp[strings.ToLower(local)] = up
	}
	return
}

// mapPath translates a queue path (/printers/X, /classes/X, /icons/X.png,
// with anything after it) with m, matching case-insensitively.
func mapPath(p string, m map[string]string) string {
	if len(m) == 0 {
		return p
	}
	parts := strings.SplitN(p, "/", 4) // "", kind, name, rest
	if len(parts) < 3 {
		return p
	}
	name, ext := parts[2], ""
	switch parts[1] {
	case "printers", "classes":
	case "icons":
		name, ext = strings.TrimSuffix(name, ".png"), ".png"
		if !strings.HasSuffix(parts[2], ".png") {
			return p
		}
	default:
		return p
	}
	for k, v := range m {
		if strings.EqualFold(k, name) {
			parts[2] = v + ext
			return strings.Join(parts, "/")
		}
	}
	return p
}

// LocalPath is the path a client of this machine uses for an upstream
// queue path.
func (u *Upstream) LocalPath(p string) string {
	toLocal, _ := u.localNames()
	return mapPath(p, toLocal)
}

// UpstreamPath is the print server's path for a local one.
func (u *Upstream) UpstreamPath(p string) string {
	_, toUp := u.localNames()
	return mapPath(p, toUp)
}

// hideNames translates queue names inside an IPP response:
// printer-name, and member names of classes.
func (u *Upstream) hideNames(m *goipp.Message) {
	toLocal, _ := u.localNames()
	if len(toLocal) == 0 {
		return
	}
	groups := m.AttrGroups()
	for _, g := range groups {
		for i := range g.Attrs {
			switch g.Attrs[i].Name {
			case "printer-name", "member-names", "job-printer-name":
			default:
				continue
			}
			for j, v := range g.Attrs[i].Values {
				if l, ok := lookupFold(toLocal, v.V.String()); ok {
					g.Attrs[i].Values[j].V = goipp.String(l)
				}
			}
		}
	}
	m.Groups = groups
}

// revealNames translates local queue names in an IPP request back.
func (u *Upstream) revealNames(m *goipp.Message) {
	_, toUp := u.localNames()
	if len(toUp) == 0 {
		return
	}
	groups := m.AttrGroups()
	for _, g := range groups {
		for i := range g.Attrs {
			if g.Attrs[i].Name != "printer-name" && g.Attrs[i].Name != "member-names" {
				continue
			}
			for j, v := range g.Attrs[i].Values {
				if up, ok := toUp[strings.ToLower(v.V.String())]; ok {
					g.Attrs[i].Values[j].V = goipp.String(up)
				}
			}
		}
	}
	m.Groups = groups
}

func lookupFold(m map[string]string, k string) (string, bool) {
	for mk, v := range m {
		if strings.EqualFold(mk, k) {
			return v, true
		}
	}
	return "", false
}

// revealQuery translates local queue names in query or form values.
func (u *Upstream) revealQuery(v url.Values) bool {
	_, toUp := u.localNames()
	changed := false
	for k, vals := range v {
		for i, s := range vals {
			if up, ok := toUp[strings.ToLower(s)]; ok {
				v[k][i] = up
				changed = true
			} else if p := mapPath(s, toUp); p != s {
				v[k][i] = p
				changed = true
			}
		}
	}
	return changed
}

// hideHTML replaces the queue names in a CUPS page: in paths, and as
// words in the text, form values included (revealQuery undoes those).
func (u *Upstream) hideHTML(page []byte) []byte {
	toLocal, _ := u.localNames()
	for up, local := range toLocal {
		re := regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_.-])` + regexp.QuoteMeta(up) + `($|[^A-Za-z0-9_-])`)
		page = re.ReplaceAll(page, []byte("${1}"+strings.ReplaceAll(local, "$", "$$")+"${2}"))
	}
	return page
}
