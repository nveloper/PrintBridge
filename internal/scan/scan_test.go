package scan

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeScanimage stands in for SANE: it lists one scanner, prints its
// options, and "scans" by writing its own arguments to the output file.
const fakeScanimage = `#!/bin/sh
case "$1" in
-f) printf 'epsonds:libusb:001:004\tEPSON L3200 Series\n'; exit 0 ;;
esac
if [ "$3" = "-A" ]; then
cat <<'OUT'
All options specific to device 'epsonds:libusb:001:004':
  Standard:
    --source Flatbed [Flatbed]
    --mode Lineart|Gray|Color [Color]
    --depth 1|8 [inactive]
    --resolution 75|150|300|600|1200dpi [75]
  Geometry:
    -l 0..215.9mm [0]
    -t 0..297.18mm [0]
    -x 0..215.9mm [215.9]
    -y 0..297.18mm [297.18]
OUT
exit 0
fi
out=
prev=
for a in "$@"; do [ "$prev" = "-o" ] && out=$a; prev=$a; done
case "$*" in *1200*) echo "scanimage: sane_start: Document feeder jammed" >&2; exit 1 ;; esac
echo "$*" > "$out"
`

func setup(t *testing.T) (*Server, *httptest.Server) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "scanimage")
	if err := os.WriteFile(bin, []byte(fakeScanimage), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := New(filepath.Join(dir, "scans"), bin)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, ts
}

func do(t *testing.T, method, url, body string, hdr bool) (int, string) {
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if hdr {
		req.Header.Set("X-PrintBridge", "1")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestDevices(t *testing.T) {
	_, ts := setup(t)
	_, body := do(t, "GET", ts.URL+"/scan/api/state", "", false)
	var st struct {
		Devices []Device
		Files   []fileInfo
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err, body)
	}
	if len(st.Devices) != 1 {
		t.Fatalf("devices = %s", body)
	}
	d := st.Devices[0]
	if d.ID != "epsonds:libusb:001:004" || d.Name != "EPSON L3200 Series" {
		t.Errorf("device = %+v", d)
	}
	if strings.Join(d.Modes, ",") != "Lineart,Gray,Color" || strings.Join(d.Sources, ",") != "Flatbed" {
		t.Errorf("modes/sources = %v %v", d.Modes, d.Sources)
	}
	if len(d.Resolutions) != 5 || d.Resolutions[4] != 1200 {
		t.Errorf("resolutions = %v", d.Resolutions)
	}
	if d.MaxX != 215.9 || d.MaxY != 297.18 {
		t.Errorf("area = %v x %v", d.MaxX, d.MaxY)
	}
}

func TestScanDownloadDelete(t *testing.T) {
	s, ts := setup(t)
	req := `{"device":"epsonds:libusb:001:004","mode":"Gray","source":"Flatbed","resolution":300,"paper":"a4","format":"pdf"}`

	if code, _ := do(t, "POST", ts.URL+"/scan/api/scan", req, false); code != 403 {
		t.Errorf("scan without header = %d", code)
	}
	code, body := do(t, "POST", ts.URL+"/scan/api/scan", req, true)
	var res struct{ File, Error string }
	json.Unmarshal([]byte(body), &res)
	if code != 200 || !fileRe.MatchString(res.File) || !strings.HasSuffix(res.File, ".pdf") {
		t.Fatalf("scan = %d %s", code, body)
	}
	// A second scan in the same second gets its own name.
	_, body2 := do(t, "POST", ts.URL+"/scan/api/scan", req, true)
	if body2 == body {
		t.Errorf("second scan overwrote the first: %s", body2)
	}

	code, got := do(t, "GET", ts.URL+"/scan/files/"+res.File, "", false)
	want := "-d epsonds:libusb:001:004 --format=pdf --mode Gray --source Flatbed --resolution 300 -l 0 -t 0 -x 210.0 -y 297.0 -o "
	if code != 200 || !strings.HasPrefix(got, want) {
		t.Errorf("download = %d %q", code, got)
	}
	if entries, _ := os.ReadDir(s.Dir); len(entries) != 2 {
		t.Errorf("leftover files: %v", entries)
	}

	for _, bad := range []string{
		`{"device":"other","mode":"Gray","source":"Flatbed","resolution":300,"paper":"a4","format":"pdf"}`,
		`{"device":"epsonds:libusb:001:004","mode":"Gray --help","source":"Flatbed","resolution":300,"paper":"a4","format":"pdf"}`,
		`{"device":"epsonds:libusb:001:004","mode":"Gray","source":"Flatbed","resolution":301,"paper":"a4","format":"pdf"}`,
		`{"device":"epsonds:libusb:001:004","mode":"Gray","source":"Flatbed","resolution":300,"paper":"a4","format":"exe"}`,
		`{"device":"epsonds:libusb:001:004","mode":"Gray","source":"Flatbed","resolution":300,"paper":"a0","format":"pdf"}`,
	} {
		if code, body := do(t, "POST", ts.URL+"/scan/api/scan", bad, true); code != 400 {
			t.Errorf("%s = %d %s", bad, code, body)
		}
	}

	// scanimage's own message reaches the user; no partial file stays.
	code, body = do(t, "POST", ts.URL+"/scan/api/scan", strings.Replace(req, "300", "1200", 1), true)
	if code != 502 || !strings.Contains(body, "Document feeder jammed") {
		t.Errorf("failed scan = %d %s", code, body)
	}
	if entries, _ := os.ReadDir(s.Dir); len(entries) != 2 {
		t.Errorf("partial file left behind: %v", entries)
	}

	for _, name := range []string{"..%2f..%2fscanimage", ".hidden.pdf", "x.txt"} {
		if code, _ := do(t, "GET", ts.URL+"/scan/files/"+name, "", false); code != 404 {
			t.Errorf("GET %s = %d", name, code)
		}
	}
	if code, _ := do(t, "DELETE", ts.URL+"/scan/files/"+res.File, "", false); code != 403 {
		t.Errorf("delete without header = %d", code)
	}
	if code, _ := do(t, "DELETE", ts.URL+"/scan/files/"+res.File, "", true); code != 204 {
		t.Errorf("delete = %d", code)
	}
	if code, _ := do(t, "GET", ts.URL+"/scan/files/"+res.File, "", false); code != 404 {
		t.Errorf("deleted file still served: %d", code)
	}
	if code, page := do(t, "GET", ts.URL+"/scan/", "", false); code != 200 || !bytes.Contains([]byte(page), []byte(`href="/scan/"`)) {
		t.Errorf("page = %d", code)
	}
}
