// Package cupsconf edits the access rules in cupsd.conf: whether
// administration needs a login, and which networks may connect.
package cupsconf

import "strings"

// Web interface locations that are administration.
var adminLocations = map[string]bool{"/admin": true, "/admin/conf": true, "/admin/log": true}

// Operations that create, delete or reconfigure queues. A <Limit>
// naming any of them is the administration limit.
var adminOps = []string{
	"CUPS-Add-Modify-Printer", "CUPS-Delete-Printer",
	"CUPS-Add-Modify-Class", "CUPS-Delete-Class", "CUPS-Set-Default",
}

const authLines = "AuthType Default\nRequire user @SYSTEM"

type block struct {
	kind string // "location", "policy", "limit"
	arg  string // path, policy name, or operation list
}

// walk calls f for every line with the enclosing blocks (innermost
// last) and the line's lower-cased first word. f returns the lines to
// emit in its place.
func walk(conf []byte, f func(stack []block, word, line string) []string) []byte {
	var out []string
	var stack []block
	lines := strings.Split(string(conf), "\n")
	for _, line := range lines {
		t := strings.TrimSpace(line)
		word := strings.ToLower(strings.SplitN(t, " ", 2)[0])
		switch {
		case strings.HasPrefix(word, "</"):
			out = append(out, f(stack, word, line)...)
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		case strings.HasPrefix(word, "<"):
			arg := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(t, strings.SplitN(t, " ", 2)[0])), ">")
			stack = append(stack, block{strings.Trim(word, "<>"), strings.TrimSpace(arg)})
		}
		out = append(out, f(stack, word, line)...)
	}
	return []byte(strings.Join(out, "\n"))
}

// managed reports whether we own the auth lines of the innermost
// block, and whether that block is administration.
func managed(stack []block) (ok, admin bool) {
	if len(stack) == 0 {
		return false, false
	}
	b := stack[len(stack)-1]
	switch b.kind {
	case "location":
		// /admin itself is never locked: CUPS sends everyday
		// operations such as Pause-Printer to that path too, so a
		// login there would block them. What is administration is
		// decided per operation, below, and by /admin/conf.
		return adminLocations[b.arg], b.arg != "/admin"
	case "limit":
		if len(stack) < 2 || stack[len(stack)-2].kind != "policy" || !strings.EqualFold(stack[len(stack)-2].arg, "default") {
			return false, false
		}
		ops := " " + strings.ToLower(b.arg) + " "
		// Fetching other people's documents stays as configured.
		if strings.Contains(ops, " cups-get-document ") {
			return false, false
		}
		for _, op := range adminOps {
			if strings.Contains(ops, " "+strings.ToLower(op)+" ") {
				return true, true
			}
		}
		return true, false
	}
	return false, false
}

// Apply rewrites the login requirements.
//
// Everyday operations (pausing a printer, cancelling any job, test
// pages) and viewing the Administration page never need a login
// afterwards. Administration (adding, deleting and modifying queues,
// changing server settings, reading logs) needs one only when locked
// is true.
func Apply(conf []byte, locked bool) []byte {
	return walk(conf, func(stack []block, word, line string) []string {
		ok, admin := managed(stack)
		if !ok {
			return []string{line}
		}
		switch word {
		case "authtype", "require":
			return nil
		case "<location", "<limit":
			if admin && locked {
				indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))] + "  "
				return append([]string{line}, indentLines(authLines, indent)...)
			}
		}
		return []string{line}
	})
}

// Locked reports whether administration currently needs a login.
func Locked(conf []byte) bool {
	locked := false
	walk(conf, func(stack []block, word, line string) []string {
		if len(stack) > 0 && stack[len(stack)-1] == (block{"location", "/admin/conf"}) && word == "require" {
			locked = true
		}
		return nil
	})
	return locked
}

// Allow lets the given networks (CIDR, or CUPS names like @LOCAL)
// reach the server and its administration pages.
func Allow(conf []byte, nets []string) []byte {
	var have map[string]bool
	hasOrder := false
	return walk(conf, func(stack []block, word, line string) []string {
		if len(stack) == 0 {
			return []string{line}
		}
		b := stack[len(stack)-1]
		if b.kind != "location" || (b.arg != "/" && !adminLocations[b.arg]) {
			return []string{line}
		}
		switch word {
		case "<location":
			have, hasOrder = map[string]bool{}, false
		case "allow":
			f := strings.Fields(line)
			have[strings.ToLower(f[len(f)-1])] = true
		case "order":
			hasOrder = true
		case "</location>":
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))] + "  "
			var add []string
			if !hasOrder {
				add = append(add, indent+"Order allow,deny")
			}
			for _, n := range nets {
				if !have[strings.ToLower(n)] {
					add = append(add, indent+"Allow "+n)
				}
			}
			return append(add, line)
		}
		return []string{line}
	})
}

func indentLines(s, indent string) []string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = indent + lines[i]
	}
	return lines
}
