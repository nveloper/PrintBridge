package bridge

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/OpenPrinting/goipp"
)

// PrintBridge's own pages: the home page, which replaces the CUPS start
// page, and the JSON API behind it. CUPS's pages stay where they are
// and keep doing the printer administration.

//go:embed home.html
var homeHTML []byte

const (
	apiStatus = "/.printbridge/api/status"
	apiName   = "/.printbridge/api/name"
)

// The CUPS navigation bar is replaced with PrintBridge's.
var navRe = regexp.MustCompile(`(?is)(<div class="cups-header">\s*<ul>).*?(</ul>)`)

// Without the theme, CUPS's own bar only gains the Scan entry.
var navEndRe = regexp.MustCompile(`(?is)(class="cups-header">.*?)(</ul>)`)

// navItems are the entries after the product name; Scan only appears
// with a scan service.
var navItems = []struct{ href, label string }{
	{"/", "Home"}, {"/printers/", "Printers"}, {"/jobs/", "Jobs"}, {"/scan/", "Scan"}, {"/admin", "Administration"},
}

// navHTML renders the navigation entries for a page at path.
func navHTML(path string, scan bool) string {
	var b strings.Builder
	b.WriteString("<li>" + brandLink + "</li>")
	for _, it := range navItems {
		if it.href == "/scan/" && !scan {
			continue
		}
		active := path == it.href || (it.href != "/" && strings.HasPrefix(path, strings.TrimSuffix(it.href, "/")))
		cls := ""
		if active {
			cls = ` class="active"`
		}
		fmt.Fprintf(&b, `<li><a%s href="%s">%s</a></li>`, cls, it.href, html.EscapeString(it.label))
	}
	return b.String()
}

type printerStatus struct {
	Queue    string `json:"queue"`
	Name     string `json:"name"`     // as announced on this network
	CupsName string `json:"cupsName"` // the print server's own
	Alias    string `json:"alias"`    // set here; "" follows CupsName
	Model    string `json:"model"`
	Location string `json:"location"`
	State    string `json:"state"` // idle, printing, stopped
	Message  string `json:"message"`
	Jobs     int    `json:"jobs"`
	AirPrint bool   `json:"airprint"`
	// Maintenance: head cleaning and nozzle check can be sent from here
	// (Epson printers, on the print server).
	Maintenance bool `json:"maintenance"`
}

type homeStatus struct {
	Role       string          `json:"role"` // relay or server
	Host       string          `json:"host"` // this machine's mDNS name
	Upstream   string          `json:"upstream"`
	Interfaces []string        `json:"interfaces"`
	Scan       bool            `json:"scan"`
	Error      string          `json:"error,omitempty"`
	Printers   []printerStatus `json:"printers"`
}

func (r *Relay) serveStatus(w http.ResponseWriter, req *http.Request) {
	st := homeStatus{
		Role: "server", Host: MDNSHostname(), Upstream: r.up.base.Host,
		Interfaces: r.Interfaces, Scan: r.scan != nil, Printers: []printerStatus{},
	}
	if r.Advertises {
		st.Role = "relay"
	}
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	queues, err := r.up.Queues(ctx, r.Client)
	if err != nil {
		st.Error = err.Error()
	}
	for _, q := range queues {
		info, err := r.up.Probe(ctx, r.Client, q)
		if err != nil {
			st.Error = fmt.Sprintf("%s: %v", q, err)
			continue
		}
		state := map[int]string{4: "printing", 5: "stopped"}[info.State]
		if state == "" {
			state = "idle"
		}
		st.Printers = append(st.Printers, printerStatus{
			Queue: r.up.LocalPath(q), Name: info.Name, CupsName: info.CupsName, Alias: r.up.Alias(q),
			Model: info.MakeModel, Location: info.Location, State: state, Message: info.Message,
			Jobs: info.Jobs, AirPrint: info.AirPrintReady(),
			Maintenance: !r.Advertises && isEpson(info.MakeModel),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(st)
}

// serveName sets the name a queue is announced under on this network.
// On a relay that is a name of its own, kept in the name store; on the
// print server, where CUPS announces, it is the queue's description in
// CUPS. Either way CUPS decides whether the caller may: the request
// needs the same login as the CUPS administration pages.
func (r *Relay) serveName(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if req.Header.Get("X-PrintBridge") == "" { // not sendable cross-site
		http.Error(w, "missing X-PrintBridge header", http.StatusForbidden)
		return
	}
	var q struct{ Queue, Name string }
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096)).Decode(&q); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	name, err := checkName(q.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	queues, err := r.up.Queues(req.Context(), r.Client)
	if err != nil {
		http.Error(w, "print server unreachable", http.StatusBadGateway)
		return
	}
	q.Queue = r.up.UpstreamPath(q.Queue)
	if !contains(queues, q.Queue) {
		http.Error(w, "no such printer", http.StatusNotFound)
		return
	}

	var code int
	var hdr http.Header
	if r.Advertises {
		code, hdr, err = r.adminCheck(req)
		if err == nil && code == http.StatusOK {
			if err = r.up.Store.Set(r.up.Key(), q.Queue, name); err != nil {
				http.Error(w, "cannot save: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
	} else {
		if name == "" {
			http.Error(w, "the print server's name cannot be empty", http.StatusBadRequest)
			return
		}
		code, hdr, err = r.setCupsInfo(req, q.Queue, name)
	}
	switch {
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadGateway)
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		if v := hdr.Get("WWW-Authenticate"); v != "" {
			w.Header().Set("WWW-Authenticate", v) // the browser asks and retries
		}
		http.Error(w, "login required", http.StatusUnauthorized)
	case code != http.StatusOK:
		http.Error(w, fmt.Sprintf("print server answered %d", code), http.StatusBadGateway)
	default:
		log.Printf("[%s] %s: name on this network set to %q by %s", r.up.base.Host, q.Queue, name, req.RemoteAddr)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"name": name})
	}
}

// adminCheck asks CUPS whether the caller may administer it, by reading
// its configuration with the caller's credentials, as the lock switch
// does.
func (r *Relay) adminCheck(req *http.Request) (int, http.Header, error) {
	up, err := http.NewRequestWithContext(req.Context(), http.MethodGet, r.up.httpBase()+cupsdConf, nil)
	if err != nil {
		return 0, nil, err
	}
	if a := req.Header.Get("Authorization"); a != "" {
		up.Header.Set("Authorization", a)
	}
	resp, err := r.Client.Do(up)
	if err != nil {
		return 0, nil, fmt.Errorf("print server unreachable")
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, resp.Header, nil
}

// setCupsInfo changes printer-info of a CUPS queue with
// CUPS-Add-Modify-Printer, as the caller.
func (r *Relay) setCupsInfo(req *http.Request, queue, name string) (int, http.Header, error) {
	const opCupsAddModifyPrinter = 0x4003
	m := goipp.NewRequest(goipp.DefaultVersion, opCupsAddModifyPrinter, 1)
	m.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
	m.Operation.Add(goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")))
	m.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(r.up.base.String()+queue)))
	m.Printer.Add(goipp.MakeAttribute("printer-info", goipp.TagText, goipp.String(name)))
	body, err := m.EncodeBytes()
	if err != nil {
		return 0, nil, err
	}
	up, err := http.NewRequestWithContext(req.Context(), http.MethodPost, r.up.httpBase()+"/admin/", bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	up.Header.Set("Content-Type", goipp.ContentType)
	if a := req.Header.Get("Authorization"); a != "" {
		up.Header.Set("Authorization", a)
	}
	resp, err := r.Client.Do(up)
	if err != nil {
		return 0, nil, fmt.Errorf("print server unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, resp.Header, nil
	}
	var rm goipp.Message
	if err := rm.Decode(resp.Body); err != nil {
		return 0, nil, fmt.Errorf("malformed answer from the print server")
	}
	switch s := goipp.Status(rm.Code); {
	case s == goipp.StatusErrorNotAuthenticated || s == goipp.StatusErrorNotAuthorized || s == goipp.StatusErrorForbidden:
		return http.StatusUnauthorized, resp.Header, nil
	case s >= 0x0400:
		return 0, nil, fmt.Errorf("print server refused: %s", s)
	}
	return http.StatusOK, nil, nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
