package cupsconf

import (
	"os"
	"strings"
	"testing"
)

// The stock Debian/Ubuntu cupsd.conf, trimmed of comments.
const stock = `LogLevel warn
Listen localhost:631
DefaultAuthType Basic
WebInterface Yes
<Location />
  Order allow,deny
</Location>
<Location /admin>
  AuthType Default
  Require user @SYSTEM
  Order allow,deny
</Location>
<Location /admin/conf>
  AuthType Default
  Require user @SYSTEM
  Order allow,deny
</Location>
<Location /admin/log>
  AuthType Default
  Require user @SYSTEM
  Order allow,deny
</Location>
<Policy default>
  JobPrivateAccess default
  <Limit Create-Job Print-Job Print-URI Validate-Job>
    Order deny,allow
  </Limit>
  <Limit Send-Document Hold-Job Release-Job Restart-Job Purge-Jobs CUPS-Move-Job>
    Require user @OWNER @SYSTEM
    Order deny,allow
  </Limit>
  <Limit CUPS-Get-Document>
    AuthType Default
    Require user @OWNER @SYSTEM
    Order deny,allow
  </Limit>
  <Limit CUPS-Add-Modify-Printer CUPS-Delete-Printer CUPS-Add-Modify-Class CUPS-Delete-Class CUPS-Set-Default CUPS-Get-Devices>
    AuthType Default
    Require user @SYSTEM
    Order deny,allow
  </Limit>
  <Limit Pause-Printer Resume-Printer Cancel-Jobs CUPS-Accept-Jobs CUPS-Reject-Jobs>
    AuthType Default
    Require user @SYSTEM
    Order deny,allow
  </Limit>
  <Limit Cancel-Job CUPS-Authenticate-Job>
    Require user @OWNER @SYSTEM
    Order deny,allow
  </Limit>
  <Limit All>
    Order deny,allow
  </Limit>
</Policy>
<Policy authenticated>
  <Limit Create-Job Print-Job Print-URI Validate-Job>
    AuthType Default
    Order deny,allow
  </Limit>
</Policy>
`

// section returns the body of the block whose opening line contains key.
func section(conf, key string) string {
	i := strings.Index(conf, key)
	if i < 0 {
		return "MISSING " + key
	}
	rest := conf[i:]
	return rest[:strings.Index(rest, "</")]
}

func hasAuth(s string) bool { return strings.Contains(s, "Require") || strings.Contains(s, "AuthType") }

func TestApply(t *testing.T) {
	open := string(Apply([]byte(stock), false))
	lock := string(Apply([]byte(stock), true))

	for _, c := range []struct {
		key        string
		open, lock bool // login needed?
	}{
		{"<Location /admin>", false, false}, // everyday operations go through this path
		{"<Location /admin/conf>", false, true},
		{"<Location /admin/log>", false, true},
		{"<Limit CUPS-Add-Modify-Printer", false, true},
		{"<Limit Pause-Printer", false, false},
		{"<Limit Cancel-Job", false, false},
		{"<Limit Send-Document", false, false},
		{"<Limit CUPS-Get-Document>", true, true},                   // untouched
		{"<Policy authenticated>\n  <Limit Create-Job", true, true}, // other policies untouched
	} {
		if got := hasAuth(section(open, c.key)); got != c.open {
			t.Errorf("open: %s needs login = %v, want %v", c.key, got, c.open)
		}
		if got := hasAuth(section(lock, c.key)); got != c.lock {
			t.Errorf("locked: %s needs login = %v, want %v", c.key, got, c.lock)
		}
	}
	if Locked([]byte(open)) || !Locked([]byte(lock)) || !Locked([]byte(stock)) {
		t.Errorf("Locked: open=%v lock=%v stock=%v", Locked([]byte(open)), Locked([]byte(lock)), Locked([]byte(stock)))
	}
	if !strings.Contains(lock, "<Location /admin/conf>\n  AuthType Default\n  Require user @SYSTEM\n  Order allow,deny\n</Location>") {
		t.Errorf("locked /admin/conf block malformed:\n%s", section(lock, "<Location /admin/conf>"))
	}
	// Switching back and forth is stable and loses nothing else.
	if again := string(Apply([]byte(open), true)); again != lock {
		t.Error("open -> lock differs from stock -> lock")
	}
	if again := string(Apply([]byte(lock), false)); again != open {
		t.Error("lock -> open differs from stock -> open")
	}
	if strings.Count(open, "\n") != strings.Count(stock, "\n")-12 {
		t.Errorf("open removed %d lines, want 12", strings.Count(stock, "\n")-strings.Count(open, "\n"))
	}
}

func TestAllow(t *testing.T) {
	got := string(Allow([]byte(stock), []string{"@LOCAL", "10.8.0.0/24"}))
	for _, loc := range []string{"<Location />", "<Location /admin>", "<Location /admin/conf>", "<Location /admin/log>"} {
		s := section(got, loc)
		if !strings.Contains(s, "  Allow @LOCAL\n  Allow 10.8.0.0/24\n") {
			t.Errorf("%s: %q", loc, s)
		}
	}
	if again := string(Allow([]byte(got), []string{"@local", "10.8.0.0/24"})); again != got {
		t.Error("Allow is not idempotent")
	}
	if strings.Contains(section(got, "<Policy default>"), "Allow") {
		t.Error("Allow leaked into a policy")
	}
}

func TestRealConfig(t *testing.T) {
	conf, err := os.ReadFile("/etc/cups/cupsd.conf")
	if err != nil {
		t.Skip("no local cupsd.conf")
	}
	open := Apply(conf, false)
	if Locked(open) {
		t.Error("real config still locked after opening")
	}
	if !Locked(Apply(open, true)) {
		t.Error("real config not locked after locking")
	}
}
