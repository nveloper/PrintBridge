package scan

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed page.html
var page []byte

// Server is the scan service's HTTP handler. Everything lives under
// /scan/ so that a PrintBridge relay can mount it next to CUPS.
type Server struct {
	Dir string // where scans are kept
	Bin string // scanimage binary

	scanning sync.Mutex // one scan at a time: the scanner is one device

	mu      sync.Mutex
	devices []Device
	devErr  error
	devTime time.Time
}

// How long the device list is reused; listing scanners takes seconds.
const deviceTTL = 5 * time.Minute

// Longest a single scan may take (high resolution on a slow SBC).
const scanTimeout = 10 * time.Minute

var formats = map[string]string{"pdf": "pdf", "jpeg": "jpg", "png": "png"}

// Paper sizes in mm. "max" is the whole scan area.
var papers = map[string][2]float64{
	"a4": {210, 297}, "a5": {148, 210}, "letter": {215.9, 279.4}, "photo": {100, 150},
}

var fileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.(pdf|jpg|png)$`)

func New(dir, bin string) (*Server, error) {
	if bin == "" {
		bin = "scanimage"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return nil, fmt.Errorf("%s not found; install sane-utils", bin)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Server{Dir: dir, Bin: bin}, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Changes must come from our own page: a custom header cannot be
	// sent cross-site without a CORS preflight, which we never grant.
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-PrintBridge") == "" {
		http.Error(w, "missing X-PrintBridge header", http.StatusForbidden)
		return
	}
	switch p := r.URL.Path; {
	case p == "/scan":
		http.Redirect(w, r, "/scan/", http.StatusMovedPermanently)
	case p == "/scan/" && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(page)
	case p == "/scan/api/state" && r.Method == http.MethodGet:
		s.state(w, r)
	case p == "/scan/api/scan" && r.Method == http.MethodPost:
		s.scan(w, r)
	case strings.HasPrefix(p, "/scan/files/"):
		s.file(w, r, strings.TrimPrefix(p, "/scan/files/"))
	default:
		http.NotFound(w, r)
	}
}

type fileInfo struct {
	Name string    `json:"name"`
	Size int64     `json:"size"`
	Time time.Time `json:"time"`
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	devs, err := s.getDevices(r.Context(), r.URL.Query().Has("refresh"))
	resp := struct {
		Devices []Device   `json:"devices"`
		Error   string     `json:"error,omitempty"`
		Files   []fileInfo `json:"files"`
	}{Devices: devs, Files: s.files()}
	if err != nil {
		resp.Error = err.Error()
	}
	if resp.Devices == nil {
		resp.Devices = []Device{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) getDevices(ctx context.Context, refresh bool) ([]Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !refresh && !s.devTime.IsZero() && time.Since(s.devTime) < deviceTTL {
		return s.devices, s.devErr
	}
	// Probing while a scan runs would fail with "device busy" and
	// could disturb the scan; keep what we have.
	if !s.scanning.TryLock() {
		return s.devices, s.devErr
	}
	defer s.scanning.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	s.devices, s.devErr = listDevices(ctx, s.Bin)
	s.devTime = time.Now()
	if s.devErr != nil {
		log.Printf("[scan] listing scanners failed: %v", s.devErr)
	}
	return s.devices, s.devErr
}

func (s *Server) files() []fileInfo {
	out := []fileInfo{}
	entries, _ := os.ReadDir(s.Dir)
	for _, e := range entries {
		if !e.Type().IsRegular() || !fileRe.MatchString(e.Name()) {
			continue
		}
		if fi, err := e.Info(); err == nil {
			out = append(out, fileInfo{e.Name(), fi.Size(), fi.ModTime()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}

func (s *Server) scan(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Device     string `json:"device"`
		Mode       string `json:"mode"`
		Source     string `json:"source"`
		Resolution int    `json:"resolution"`
		Paper      string `json:"paper"`
		Format     string `json:"format"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&q); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request")
		return
	}
	devs, _ := s.getDevices(r.Context(), false)
	i := slices.IndexFunc(devs, func(d Device) bool { return d.ID == q.Device })
	if i < 0 {
		writeErr(w, http.StatusBadRequest, "unknown scanner")
		return
	}
	d := devs[i]
	ext, ok := formats[q.Format]
	if !ok {
		writeErr(w, http.StatusBadRequest, "unknown format")
		return
	}

	// Every value is checked against what the scanner itself listed.
	args := []string{"-d", d.ID, "--format=" + q.Format}
	if len(d.Modes) > 0 {
		if !slices.Contains(d.Modes, q.Mode) {
			writeErr(w, http.StatusBadRequest, "unknown mode")
			return
		}
		args = append(args, "--mode", q.Mode)
	}
	if len(d.Sources) > 0 {
		if !slices.Contains(d.Sources, q.Source) {
			writeErr(w, http.StatusBadRequest, "unknown source")
			return
		}
		args = append(args, "--source", q.Source)
	}
	if len(d.Resolutions) > 0 {
		if !slices.Contains(d.Resolutions, q.Resolution) {
			writeErr(w, http.StatusBadRequest, "unknown resolution")
			return
		}
		args = append(args, "--resolution", strconv.Itoa(q.Resolution))
	}
	if d.MaxX > 0 {
		x, y := d.MaxX, d.MaxY
		if q.Paper != "max" {
			size, ok := papers[q.Paper]
			if !ok {
				writeErr(w, http.StatusBadRequest, "unknown paper size")
				return
			}
			x, y = min(size[0], x), min(size[1], y)
		}
		args = append(args, "-l", "0", "-t", "0",
			"-x", strconv.FormatFloat(x, 'f', 1, 64), "-y", strconv.FormatFloat(y, 'f', 1, 64))
	}

	if !s.scanning.TryLock() {
		writeErr(w, http.StatusConflict, "the scanner is busy")
		return
	}
	defer s.scanning.Unlock()

	stem := "scan-" + time.Now().Format("20060102-150405")
	name := stem + "." + ext
	for n := 2; ; n++ { // two scans within a second must not overwrite
		if _, err := os.Stat(filepath.Join(s.Dir, name)); err != nil {
			break
		}
		name = fmt.Sprintf("%s-%d.%s", stem, n, ext)
	}
	tmp := filepath.Join(s.Dir, "."+name+".part")
	args = append(args, "-o", tmp)
	// Not tied to the request: a dropped connection (phone asleep,
	// VPN hiccup) should not abort a scan halfway down the page.
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	start := time.Now()
	if _, err := run(ctx, s.Bin, args...); err != nil {
		os.Remove(tmp)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = errors.New("scan timed out")
		}
		log.Printf("[scan] %s failed: %v", d.ID, err)
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if err := os.Rename(tmp, filepath.Join(s.Dir, name)); err != nil {
		os.Remove(tmp)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	log.Printf("[scan] %s (%s, %ddpi) in %s", name, q.Mode, q.Resolution, time.Since(start).Round(time.Second))
	writeJSON(w, http.StatusOK, map[string]string{"file": name})
}

func (s *Server) file(w http.ResponseWriter, r *http.Request, name string) {
	if !fileRe.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.Dir, name)
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !r.URL.Query().Has("inline") {
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		}
		http.ServeFile(w, r, path)
	case http.MethodDelete:
		if err := os.Remove(path); err != nil {
			http.NotFound(w, r)
			return
		}
		log.Printf("[scan] %s deleted", name)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
