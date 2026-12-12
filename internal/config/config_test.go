package config

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"
)

const minimal = `
[database]
host = "/tmp"
user = "me"
db = "logs"
`

func TestDefaults(t *testing.T) {
	c, err := Parse([]byte(minimal), "test")
	if err != nil {
		t.Fatal(err)
	}
	if c.Database.Port != 5432 || c.Database.SSLMode != "disable" {
		t.Errorf("database defaults: %+v", c.Database)
	}
	if c.Webapp.Listen != "127.0.0.1:8080" || c.Webapp.SessionHours != 168 {
		t.Errorf("webapp defaults: %+v", c.Webapp)
	}
	if c.Webapp.SecureCookies() || c.Webapp.TrustedProxies() != nil {
		t.Error("plain HTTP mode should not use secure cookies or trust proxies")
	}
	if a, _ := c.Webapp.ConnectionAllowlist(); a != nil {
		t.Error("no allowlist configured, but got one")
	}
	if c.Receiver.Bind != "0.0.0.0" || c.Receiver.LegacyTimezone != "Local" {
		t.Errorf("receiver defaults: %+v", c.Receiver)
	}
	if dsn := c.Database.DSN(); dsn != "postgres://me:@/logs?host=%2Ftmp&port=5432&sslmode=disable" {
		t.Errorf("DSN = %s", dsn)
	}
}

func TestUnknownKeyRejected(t *testing.T) {
	_, err := Parse([]byte(minimal+"\n[webapp]\nsesion_key = \"x\"\n"), "test")
	if err == nil || !strings.Contains(err.Error(), "sesion_key") {
		t.Fatalf("typo not reported: %v", err)
	}
}

func TestMissingRequired(t *testing.T) {
	_, err := Parse([]byte("[database]\nhost = \"x\"\n"), "test")
	if err == nil || !strings.Contains(err.Error(), "database.user") {
		t.Fatalf("got %v", err)
	}
}

func TestTLSPair(t *testing.T) {
	_, err := Parse([]byte(minimal+"\n[webapp]\ntls_cert = \"a.pem\"\n"), "test")
	if err == nil {
		t.Fatal("tls_cert without tls_key accepted")
	}
}

func TestCloudflareMode(t *testing.T) {
	c, err := Parse([]byte(minimal+`
[webapp]
behind_cloudflare = true
allowed_ips = ["127.0.0.1"]
`), "test")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Webapp.SecureCookies() {
		t.Error("Cloudflare mode should use secure cookies")
	}
	a, err := c.Webapp.ConnectionAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	for ip, want := range map[string]bool{"104.16.0.1": true, "127.0.0.1": true, "8.8.8.8": false} {
		if a.Contains(netip.MustParseAddr(ip)) != want {
			t.Errorf("allowlist %s: want %v", ip, want)
		}
	}
	for _, p := range c.Webapp.TrustedProxies() {
		if p == "127.0.0.1" {
			t.Error("allowed_ips must not become trusted proxies")
		}
	}
}

func TestBadAllowedIP(t *testing.T) {
	if _, err := Parse([]byte(minimal+"\n[webapp]\nallowed_ips = [\"nope\"]\n"), "test"); err == nil {
		t.Fatal("invalid allowed_ips entry accepted")
	}
}

func TestBadLegacyTimezone(t *testing.T) {
	if _, err := Parse([]byte(minimal+"\n[receiver]\nlegacy_timezone = \"Mars/Base\"\n"), "test"); err == nil {
		t.Fatal("invalid legacy_timezone accepted")
	}
}

func TestIntakePorts(t *testing.T) {
	c, err := Parse([]byte(minimal), "test")
	if err != nil {
		t.Fatal(err)
	}
	if lo, hi, _ := c.Webapp.IntakePortRange(); lo != 15514 || hi != 15999 {
		t.Errorf("default range %d-%d", lo, hi)
	}
	for in, want := range map[string][2]int{"20000-20099": {20000, 20099}, " 6000 ": {6000, 6000}, "7000 - 7001": {7000, 7001}} {
		c, err := Parse([]byte(minimal+"\n[webapp]\nintake_ports = \""+in+"\"\n"), "test")
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if lo, hi, _ := c.Webapp.IntakePortRange(); lo != want[0] || hi != want[1] {
			t.Errorf("%q: got %d-%d", in, lo, hi)
		}
	}
	for _, bad := range []string{"abc", "2000-1000", "0-10", "60000-70000", "1-2-3"} {
		if _, err := Parse([]byte(minimal+"\n[webapp]\nintake_ports = \""+bad+"\"\n"), "test"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestRetentionMonths(t *testing.T) {
	base := "[database]\nhost = \"h\"\nuser = \"u\"\ndb = \"d\"\n"
	c, err := Parse([]byte(base), "t")
	if err != nil || fmt.Sprint(c.Intakes.RetentionMonths) != "[1 2 4]" || c.Intakes.Longest() != 4 || !c.Intakes.Offers(2) || c.Intakes.Offers(3) {
		t.Fatalf("default: %v %v", c, err)
	}
	c, err = Parse([]byte(base+"[intakes]\nretention_months = [12, 3, 6]\n"), "t")
	if err != nil || fmt.Sprint(c.Intakes.RetentionMonths) != "[3 6 12]" || c.Intakes.Longest() != 12 {
		t.Fatalf("sorted: %v %v", c, err)
	}
	for _, bad := range []string{"[]", "[0]", "[121]", "[2, 2]"} {
		if _, err := Parse([]byte(base+"[intakes]\nretention_months = "+bad+"\n"), "t"); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestBackup(t *testing.T) {
	base := "[database]\nhost = \"h\"\nuser = \"u\"\ndb = \"d\"\n"
	c, err := Parse([]byte(base), "t")
	if err != nil || c.Backup.Enabled() || c.Backup.Every() != time.Hour || c.Backup.Region != "auto" || c.Backup.Prefix != "cairn/settings/" {
		t.Fatalf("defaults: %+v %v", c.Backup, err)
	}
	good := base + "[backup]\nendpoint = \"https://abc.r2.cloudflarestorage.com\"\nbucket = \"b\"\naccess_key_id = \"k\"\nsecret_access_key = \"s\"\ninterval_minutes = 30\n"
	if c, err := Parse([]byte(good), "t"); err != nil || !c.Backup.Enabled() || c.Backup.Every() != 30*time.Minute {
		t.Fatalf("good: %+v %v", c, err)
	}
	for name, cfg := range map[string]string{
		"missing keys": base + "[backup]\nbucket = \"b\"\nendpoint = \"https://x.example\"\n",
		"bad endpoint": base + "[backup]\nbucket = \"b\"\naccess_key_id = \"k\"\nsecret_access_key = \"s\"\nendpoint = \"x.example\"\n",
		"with a path":  base + "[backup]\nbucket = \"b\"\naccess_key_id = \"k\"\nsecret_access_key = \"s\"\nendpoint = \"https://x.example/b\"\n",
		"too often":    base + "[backup]\ninterval_minutes = 1\n",
		"negative":     base + "[backup]\ninterval_minutes = -60\n",
		"old name":     base + "[backup]\ninterval = \"1h\"\n",
	} {
		if _, err := Parse([]byte(cfg), "t"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Config errors end up in logs, so they mustn't quote the file's secrets.
func TestErrorsHideSecrets(t *testing.T) {
	const secret = "hunter2secret"
	db := "[database]\nhost = \"h\"\nuser = \"u\"\ndb = \"d\"\n"
	for name, tc := range map[string]struct{ cfg, want string }{
		"unknown setting": {db + "password = \"" + secret + "\"\n[backup]\ninterval = \"1h\"\n", "unknown setting: backup.interval (line 7)"},
		"two unknown":     {db + "pasword = \"" + secret + "\"\nprot = 1\n", "database.pasword (line 5), database.prot (line 6)"},
		"missing quote":   {db + "password = \"" + secret + "\n", "line 5"},
		"no quotes":       {db + "password = " + secret + "\n", "line 5"},
		"wrong type":      {db + "port = \"" + secret + "\"\n", "line 5"},
		"after the value": {db + "password = \"x\" " + secret + "\n", "line 5"},
		"session key":     {db + "[webapp]\nsession_key = \"" + secret + "\"\n", ""},
	} {
		c, err := Parse([]byte(tc.cfg), "t")
		if name == "session key" && err == nil {
			_, err = c.Webapp.SessionKeyBytes()
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: secret in the error: %v", name, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		t.Logf("%s: %v", name, err)
	}
}

func TestAccessKey(t *testing.T) {
	const pasted = "Zm9v/YmFyYmF6/cXV4+cXV1eA="
	base := "[database]\nhost = \"h\"\nuser = \"u\"\ndb = \"d\"\n[backup]\nendpoint = \"https://x.example\"\nbucket = \"b\"\n"
	for _, tc := range []struct {
		id, secret string
		want       error
	}{
		{"0123456789abcdef0123456789abcdef", "s/e+c=", nil}, // R2; secrets may hold anything
		{"AKIAIOSFODNN7EXAMPLE", "s", nil},
		{"my-minio_user.1", "s", nil},
		{pasted, pasted, ErrKeysSame},
		{"abc", "abc", ErrKeysSame},
		{pasted, "s", ErrBadAccessKey},
		{"abc ", "s", ErrBadAccessKey},
		{"a,b", "s", ErrBadAccessKey},
	} {
		_, err := Parse([]byte(base+"access_key_id = \""+tc.id+"\"\nsecret_access_key = \""+tc.secret+"\"\n"), "t")
		if !errors.Is(err, tc.want) {
			t.Errorf("%q: got %v, want %v", tc.id, err, tc.want)
		}
		if err != nil && (!strings.Contains(err.Error(), "backup.access_key_id") || strings.Contains(err.Error(), pasted)) {
			t.Errorf("%q: message: %v", tc.id, err)
		}
	}
}
