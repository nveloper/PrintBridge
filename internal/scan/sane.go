// Package scan is a small web scanning service on top of SANE's
// scanimage: pick a scanner and settings in the browser, scan, and
// download the result.
package scan

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Device is a scanner and the settings it accepts.
type Device struct {
	ID          string   `json:"id"`   // SANE device name, e.g. "epsonds:libusb:001:004"
	Name        string   `json:"name"` // vendor and model
	Modes       []string `json:"modes"`
	Resolutions []int    `json:"resolutions"`
	Sources     []string `json:"sources"`
	// Size of the scan area in mm; 0 if the scanner does not let it
	// be chosen.
	MaxX float64 `json:"maxX"`
	MaxY float64 `json:"maxY"`

	def map[string]string // current (default) value per option
}

// Resolutions offered when the scanner accepts any value in a range.
var stdResolutions = []int{75, 100, 150, 200, 300, 400, 600, 1200}

// listDevices asks SANE which scanners exist and what each can do.
func listDevices(ctx context.Context, bin string) ([]Device, error) {
	out, err := run(ctx, bin, "-f", "%d\t%v %m%n")
	if err != nil {
		return nil, err
	}
	var devs []Device
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		id, name, ok := strings.Cut(line, "\t")
		if !ok || id == "" {
			continue
		}
		d := Device{ID: id, Name: strings.TrimSpace(name)}
		opts, err := run(ctx, bin, "-d", id, "-A")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		d.parseOptions(opts)
		devs = append(devs, d)
	}
	return devs, nil
}

// parseOptions reads the option list printed by "scanimage -A", whose
// lines look like
//
//	--mode Lineart|Gray|Color [Color]
//	--resolution 75..1200dpi (in steps of 1) [75]
//	-x 0..215.9mm [215.9]
func (d *Device) parseOptions(out string) {
	d.def = map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		name, rest, ok := strings.Cut(line, " ")
		if !ok || !strings.HasPrefix(name, "-") {
			continue
		}
		i := strings.LastIndex(rest, "[")
		if i < 0 || !strings.HasSuffix(rest, "]") {
			continue
		}
		def := rest[i+1 : len(rest)-1]
		if def == "inactive" {
			continue
		}
		spec := strings.TrimSpace(rest[:i])
		if j := strings.Index(spec, " ("); j >= 0 { // "(in steps of 1)"
			spec = spec[:j]
		}
		d.def[name] = def
		switch name {
		case "--mode":
			d.Modes = strings.Split(spec, "|")
		case "--source":
			d.Sources = strings.Split(spec, "|")
		case "--resolution":
			if lo, hi, ok := parseRange(spec); ok {
				for _, r := range stdResolutions {
					if float64(r) >= lo && float64(r) <= hi {
						d.Resolutions = append(d.Resolutions, r)
					}
				}
			} else {
				for _, v := range strings.Split(spec, "|") {
					if r, err := strconv.Atoi(strings.TrimRight(v, "dpi")); err == nil {
						d.Resolutions = append(d.Resolutions, r)
					}
				}
			}
		case "-x":
			_, d.MaxX, _ = parseRange(spec)
		case "-y":
			_, d.MaxY, _ = parseRange(spec)
		}
	}
	if d.MaxX == 0 || d.MaxY == 0 {
		d.MaxX, d.MaxY = 0, 0
	}
}

// parseRange reads "0..215.9mm".
func parseRange(spec string) (lo, hi float64, ok bool) {
	a, b, found := strings.Cut(spec, "..")
	if !found {
		return 0, 0, false
	}
	b = strings.TrimRight(b, "abcdefghijklmnopqrstuvwxyz%")
	lo, err1 := strconv.ParseFloat(a, 64)
	hi, err2 := strconv.ParseFloat(b, 64)
	return lo, hi, err1 == nil && err2 == nil
}

func run(ctx context.Context, bin string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", saneError(err, stderr.String())
	}
	return stdout.String(), nil
}

// saneError prefers what scanimage said over the bare exit status.
func saneError(err error, stderr string) error {
	if msg := strings.TrimSpace(stderr); msg != "" {
		lines := strings.Split(msg, "\n")
		return fmt.Errorf("%s", strings.TrimPrefix(lines[len(lines)-1], "scanimage: "))
	}
	return err
}
