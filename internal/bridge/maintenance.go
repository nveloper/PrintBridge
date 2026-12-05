package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/OpenPrinting/goipp"
)

// Epson print head maintenance: the nozzle check pattern and a head
// cleaning, which CUPS's ESC/P-R driver does not offer. The commands are
// Epson "remote mode" sequences, byte for byte as Gutenprint's escputil
// sends them. They go to the queue as a raw job, so they wait their turn
// behind print jobs instead of interrupting them.

const apiMaintenance = "/.printbridge/api/maintenance"

// epsonCommand builds a job that runs one remote mode command (with
// two zero arguments: all colours, default strength).
func epsonCommand(cmd string) []byte {
	var b bytes.Buffer
	// Leave IEEE 1284.4 packet mode and reset, as escputil does first.
	b.WriteString("\x00\x00\x00\x1b\x01@EJL 1284.4\n@EJL     \n\x1b@")
	// Enter remote mode, the command, its argument length and
	// arguments, then leave remote mode.
	b.WriteString("\x1b@\x1b(R\x08\x00\x00REMOTE1")
	b.WriteString(cmd)
	b.WriteString("\x02\x00\x00\x00")
	b.WriteString("\x1b\x00\x00\x00\x1b\x00")
	return b.Bytes()
}

var maintenanceActions = map[string]struct{ cmd, title string }{
	"nozzle-check": {"NC", "Nozzle check"},
	"head-clean":   {"CH", "Head cleaning"},
}

// isEpson tells whether the head maintenance applies to a printer.
func isEpson(makeModel string) bool {
	return strings.Contains(strings.ToUpper(makeModel), "EPSON")
}

func (r *Relay) serveMaintenance(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if req.Header.Get("X-PrintBridge") == "" { // not sendable cross-site
		http.Error(w, "missing X-PrintBridge header", http.StatusForbidden)
		return
	}
	if r.Advertises {
		http.Error(w, "printer maintenance is done on the print server", http.StatusForbidden)
		return
	}
	var q struct{ Queue, Action string }
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096)).Decode(&q); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	act, ok := maintenanceActions[q.Action]
	if !ok {
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	queues, err := r.up.Queues(req.Context(), r.Client)
	if err != nil {
		http.Error(w, "print server unreachable", http.StatusBadGateway)
		return
	}
	if !contains(queues, q.Queue) {
		http.Error(w, "no such printer", http.StatusNotFound)
		return
	}
	info, err := r.up.Probe(req.Context(), r.Client, q.Queue)
	if err != nil {
		http.Error(w, "print server unreachable", http.StatusBadGateway)
		return
	}
	if !isEpson(info.MakeModel) {
		http.Error(w, "only for Epson printers", http.StatusBadRequest)
		return
	}
	// Cleaning uses ink: it needs the same login as administration.
	code, hdr, err := r.adminCheck(req)
	if err == nil && code == http.StatusOK {
		code, hdr, err = r.rawJob(req, q.Queue, "PrintBridge "+strings.ToLower(act.title), epsonCommand(act.cmd))
	}
	switch {
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadGateway)
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		if v := hdr.Get("WWW-Authenticate"); v != "" {
			w.Header().Set("WWW-Authenticate", v)
		}
		http.Error(w, "login required", http.StatusUnauthorized)
	case code != http.StatusOK:
		http.Error(w, fmt.Sprintf("print server answered %d", code), http.StatusBadGateway)
	default:
		log.Printf("[%s] %s: %s sent by %s", r.up.base.Host, q.Queue, strings.ToLower(act.title), req.RemoteAddr)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`+"\n")
	}
}

// rawJob submits data to the queue unfiltered (as "lp -o raw" does).
func (r *Relay) rawJob(req *http.Request, queue, name string, data []byte) (int, http.Header, error) {
	m := goipp.NewRequest(goipp.DefaultVersion, goipp.OpPrintJob, 1)
	m.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
	m.Operation.Add(goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")))
	m.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(r.up.base.String()+queue)))
	m.Operation.Add(goipp.MakeAttribute("requesting-user-name", goipp.TagName, goipp.String("printbridge")))
	m.Operation.Add(goipp.MakeAttribute("job-name", goipp.TagName, goipp.String(name)))
	m.Operation.Add(goipp.MakeAttribute("document-format", goipp.TagMimeType, goipp.String("application/vnd.cups-raw")))
	head, err := m.EncodeBytes()
	if err != nil {
		return 0, nil, err
	}
	up, err := http.NewRequestWithContext(req.Context(), http.MethodPost, r.up.httpBase()+queue, bytes.NewReader(append(head, data...)))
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
		return 0, nil, fmt.Errorf("print server refused the job: %s", s)
	}
	return http.StatusOK, nil, nil
}
