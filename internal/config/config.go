// Package config loads the shared TOML config file used by all Cairn binaries.
package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"cairn/internal/cloudflare"
	"cairn/internal/netfilter"
)

type Config struct {
	Database Database `toml:"database"`
	Webapp   Webapp   `toml:"webapp"`
	Receiver Receiver `toml:"receiver"`
	Intakes  Intakes  `toml:"intakes"`
	Backup   Backup   `toml:"backup"`
}

// Backup configures settings backups: accounts, logins, systems, groups,
// intakes, saved searches and alerts (not logs), uploaded to an
// S3-compatible bucket such as Cloudflare R2 or AWS S3. Off unless Bucket
// is set. Cairn never deletes old backups; set a lifecycle rule on the
// bucket for that.
type Backup struct {
	// IntervalMinutes is how often to back up: 60 by default, at least 5.
	IntervalMinutes int `toml:"interval_minutes"`
	// Endpoint is the S3 API address: for R2,
	// "https://<account id>.r2.cloudflarestorage.com"; for AWS,
	// "https://s3.<region>.amazonaws.com".
	Endpoint string `toml:"endpoint"`
	// Region is the bucket's region: "auto" for R2 (the default).
	Region          string `toml:"region"`
	Bucket          string `toml:"bucket"`
	AccessKeyID     string `toml:"access_key_id"`
	SecretAccessKey string `toml:"secret_access_key"`
	// Prefix starts every backup's name. Default "cairn/settings/".
	Prefix string `toml:"prefix"`
}

// Enabled reports whether backups are configured.
func (b Backup) Enabled() bool { return b.Bucket != "" }

// Every is the backup interval.
func (b Backup) Every() time.Duration {
	return time.Duration(b.IntervalMinutes) * time.Minute
}

type Intakes struct {
	// RetentionMonths are the retention lengths intakes can be given, in
	// months. Each length in use splits every month's logs into its own
	// partition, which searches then read, so keep the list short. Removing
	// a length doesn't change intakes already using it. Default [1, 2, 4].
	RetentionMonths []int `toml:"retention_months"`
}

// Offers reports whether months is one of the listed retention lengths.
func (i Intakes) Offers(months int) bool {
	for _, m := range i.RetentionMonths {
		if m == months {
			return true
		}
	}
	return false
}

// Longest is the longest listed retention length, the default for new intakes.
func (i Intakes) Longest() int {
	return i.RetentionMonths[len(i.RetentionMonths)-1]
}

type Receiver struct {
	// Bind is the address intakes listen on. Default "0.0.0.0" (all IPv4);
	// use "::" for IPv4 and IPv6.
	Bind string `toml:"bind"`
	// LegacyTimezone interprets RFC 3164 timestamps, which carry no timezone.
	// An IANA name like "America/Chicago", or "Local" (the default) for the
	// server's timezone.
	LegacyTimezone string `toml:"legacy_timezone"`
}

// Location returns the timezone for legacy timestamps.
func (r Receiver) Location() (*time.Location, error) {
	return time.LoadLocation(r.LegacyTimezone)
}

type Database struct {
	Host     string `toml:"host"`
	Port     int    `toml:"port"`
	User     string `toml:"user"`
	Password string `toml:"password"`
	DB       string `toml:"db"`
	SSLMode  string `toml:"sslmode"`
}

type Webapp struct {
	// Listen is the address the HTTP server binds to, e.g. "127.0.0.1:8080".
	Listen string `toml:"listen"`
	// SessionKey is a base64-encoded 32-byte key used to encrypt session cookies.
	// Generate one with `cairnctl gen-key`. Changing it logs everyone out.
	SessionKey string `toml:"session_key"`
	// SessionHours is how long a login lasts without activity.
	SessionHours int `toml:"session_hours"`
	// TLSCert and TLSKey are PEM files (e.g. a Cloudflare origin certificate).
	// When both are set the webapp serves HTTPS; otherwise plain HTTP.
	TLSCert string `toml:"tls_cert"`
	TLSKey  string `toml:"tls_key"`
	// ReceiverHost is the hostname or IP systems send syslog to, shown on the
	// Add Systems and intake pages. Empty: the host the webapp was reached at
	// (often right, but not behind Cloudflare, which doesn't pass syslog).
	ReceiverHost string `toml:"receiver_host"`
	// IntakePorts is the range new intakes made in the web app get their port
	// from, e.g. "15514-15999". Open it in the firewall once. Default 15514-15999.
	IntakePorts string `toml:"intake_ports"`
	// PublicURL is the address people reach the webapp at, e.g.
	// "https://logs.example.com". Alert posts link to the matching events
	// with it; empty, they carry no link.
	PublicURL string `toml:"public_url"`
	// BehindCloudflare refuses connections from anything but Cloudflare's IPs
	// (plus AllowedIPs), and takes the client IP from CF-Connecting-IP.
	BehindCloudflare bool `toml:"behind_cloudflare"`
	// AllowedIPs are extra IPs/CIDRs allowed to connect. In Cloudflare mode
	// they're added to Cloudflare's ranges; otherwise, if non-empty, only these
	// may connect.
	AllowedIPs []string `toml:"allowed_ips"`
}

// Load reads and validates the config file at path, filling in defaults.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b, path)
}

// Parse validates config bytes; name is used in error messages.
func Parse(b []byte, name string) (*Config, error) {
	var c Config
	dec := toml.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // catch typos like "sesion_key"
	if err := dec.Decode(&c); err != nil {
		var sm *toml.StrictMissingError
		if errors.As(err, &sm) {
			// Not sm.String(): it quotes the lines around each mistake, which
			// can hold passwords and keys.
			var unknown []string
			for _, e := range sm.Errors {
				line, _ := e.Position()
				unknown = append(unknown, fmt.Sprintf("%s (line %d)", strings.Join(e.Key(), "."), line))
			}
			return nil, fmt.Errorf("%s: unknown setting: %s", name, strings.Join(unknown, ", "))
		}
		var de *toml.DecodeError
		if errors.As(err, &de) {
			line, _ := de.Position()
			return nil, fmt.Errorf("%s: line %d: %w", name, line, err)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	d := &c.Database
	var missing []string
	if d.Host == "" {
		missing = append(missing, "database.host")
	}
	if d.User == "" {
		missing = append(missing, "database.user")
	}
	if d.DB == "" {
		missing = append(missing, "database.db")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%s is missing required settings: %v", name, missing)
	}
	if d.Port == 0 {
		d.Port = 5432
	}
	if d.SSLMode == "" {
		d.SSLMode = "disable"
	}

	w := &c.Webapp
	if w.Listen == "" {
		w.Listen = "127.0.0.1:8080"
	}
	if w.SessionHours == 0 {
		w.SessionHours = 24 * 7
	}
	if (w.TLSCert == "") != (w.TLSKey == "") {
		return nil, fmt.Errorf("%s: webapp.tls_cert and webapp.tls_key must be set together", name)
	}
	if w.PublicURL != "" {
		u, err := url.Parse(w.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("%s: webapp.public_url must be a full URL like https://logs.example.com, got %q", name, w.PublicURL)
		}
	}
	if w.IntakePorts == "" {
		w.IntakePorts = "15514-15999"
	}
	if _, _, err := w.IntakePortRange(); err != nil {
		return nil, fmt.Errorf("%s: webapp.intake_ports: %w", name, err)
	}
	if _, err := netfilter.Parse(w.AllowedIPs); err != nil {
		return nil, fmt.Errorf("%s: webapp.allowed_ips: %w", name, err)
	}

	r := &c.Receiver
	if r.Bind == "" {
		r.Bind = "0.0.0.0"
	}
	if r.LegacyTimezone == "" {
		r.LegacyTimezone = "Local"
	}
	if _, err := r.Location(); err != nil {
		return nil, fmt.Errorf("%s: receiver.legacy_timezone: %w", name, err)
	}

	in := &c.Intakes
	if in.RetentionMonths == nil {
		in.RetentionMonths = []int{1, 2, 4}
	}
	if len(in.RetentionMonths) == 0 {
		return nil, fmt.Errorf("%s: intakes.retention_months needs at least one length", name)
	}
	seen := map[int]bool{}
	for _, m := range in.RetentionMonths {
		if m < 1 || m > 120 {
			return nil, fmt.Errorf("%s: intakes.retention_months: %d isn't between 1 and 120", name, m)
		}
		if seen[m] {
			return nil, fmt.Errorf("%s: intakes.retention_months lists %d twice", name, m)
		}
		seen[m] = true
	}
	in.RetentionMonths = append([]int(nil), in.RetentionMonths...)
	sort.Ints(in.RetentionMonths)

	bk := &c.Backup
	if bk.IntervalMinutes == 0 {
		bk.IntervalMinutes = 60
	}
	if bk.IntervalMinutes < 5 {
		return nil, fmt.Errorf("%s: backup.interval_minutes must be at least 5, got %d", name, bk.IntervalMinutes)
	}
	if bk.Region == "" {
		bk.Region = "auto"
	}
	if bk.Prefix == "" {
		bk.Prefix = "cairn/settings/"
	}
	if bk.Enabled() {
		var missing []string
		for k, v := range map[string]string{"backup.endpoint": bk.Endpoint, "backup.access_key_id": bk.AccessKeyID, "backup.secret_access_key": bk.SecretAccessKey} {
			if v == "" {
				missing = append(missing, k)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return nil, fmt.Errorf("%s: backup.bucket is set, so these are needed too: %v", name, missing)
		}
		if err := CheckAccessKey(bk.AccessKeyID, bk.SecretAccessKey); err != nil {
			return nil, fmt.Errorf("%s: backup.access_key_id: %w", name, err)
		}
		if u, err := url.Parse(bk.Endpoint); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("%s: backup.endpoint must be a URL like https://<account id>.r2.cloudflarestorage.com, got %q", name, bk.Endpoint)
		}
	}
	return &c, nil
}

// DSN returns a postgres:// connection URL. Using URL form avoids quoting
// problems with spaces or quotes in passwords.
func (d Database) DSN() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(d.User, d.Password),
		Path:   "/" + d.DB,
	}
	q := url.Values{"sslmode": {d.SSLMode}}
	if len(d.Host) > 0 && d.Host[0] == '/' {
		// Unix socket directory.
		q.Set("host", d.Host)
		q.Set("port", fmt.Sprint(d.Port))
	} else {
		u.Host = fmt.Sprintf("%s:%d", d.Host, d.Port)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// SessionKeyBytes decodes and validates the session key.
func (w Webapp) SessionKeyBytes() ([]byte, error) {
	if w.SessionKey == "" {
		return nil, fmt.Errorf("webapp.session_key is not set (generate one with `cairnctl gen-key`)")
	}
	k, err := base64.StdEncoding.DecodeString(w.SessionKey)
	if err != nil {
		return nil, fmt.Errorf("webapp.session_key is not valid base64: %w", err)
	}
	if len(k) != 32 {
		return nil, fmt.Errorf("webapp.session_key must decode to 32 bytes, got %d", len(k))
	}
	return k, nil
}

func (w Webapp) SessionDuration() time.Duration {
	return time.Duration(w.SessionHours) * time.Hour
}

func (w Webapp) TLS() bool { return w.TLSCert != "" }

// SecureCookies is true whenever browsers reach us over HTTPS: either we
// terminate TLS, or Cloudflare does.
func (w Webapp) SecureCookies() bool { return w.TLS() || w.BehindCloudflare }

// ConnectionAllowlist returns the IPs allowed to connect, or nil for "anyone".
func (w Webapp) ConnectionAllowlist() (*netfilter.Allowlist, error) {
	entries := append([]string{}, w.AllowedIPs...)
	if w.BehindCloudflare {
		entries = append(entries, cloudflare.Ranges()...)
	}
	if len(entries) == 0 {
		return nil, nil
	}
	return netfilter.Parse(entries)
}

// TrustedProxies are the peers whose CF-Connecting-IP header is believed.
// Only Cloudflare's own ranges qualify, never AllowedIPs.
func (w Webapp) TrustedProxies() []string {
	if !w.BehindCloudflare {
		return nil
	}
	return cloudflare.Ranges()
}

// IntakePortRange parses IntakePorts, e.g. "15514-15999" or a single port.
func (w Webapp) IntakePortRange() (lo, hi int, err error) {
	a, b, ok := strings.Cut(strings.TrimSpace(w.IntakePorts), "-")
	if !ok {
		b = a
	}
	lo, err1 := strconv.Atoi(strings.TrimSpace(a))
	hi, err2 := strconv.Atoi(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || lo < 1 || hi > 65535 || lo > hi {
		return 0, 0, fmt.Errorf("want a port range like 15514-15999, got %q", w.IntakePorts)
	}
	return lo, hi, nil
}
