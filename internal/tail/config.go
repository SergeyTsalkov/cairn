// Package tail follows log files and sends their new lines to a syslog
// server: the core of cairn-tail.
//
// Files are checked on a timer rather than with filesystem notifications,
// which keeps it portable and free of per-OS limits. How far each file has
// been read is kept in a state file, by device and inode, so restarts resume
// where they left off and a renamed (rotated) file is recognized as the
// same file.
package tail

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cairn/internal/conffile"
	"cairn/internal/syslog"
)

// DefaultConfig is the config file read when none is given.
const DefaultConfig = "cairn-tail.toml"

type Config struct {
	// Hostname is sent with every line; default the machine's name.
	Hostname string `toml:"hostname"`
	// Facility and Severity are sent with every line; default "user", "info".
	Facility string `toml:"facility"`
	Severity string `toml:"severity"`
	// IntervalSeconds is how often files are checked, like 1 (the default)
	// or 0.25: 0.1 to 10. It's how soon a new line is noticed, so the
	// limit keeps logs close to real time.
	IntervalSeconds *float64 `toml:"interval_seconds"`
	// StateFile records how far each file has been read. Default
	// cairn-tail.state beside the config file; a relative path is too.
	StateFile string `toml:"state_file"`
	// ExcludeLines are regular expressions; matching lines aren't sent.
	ExcludeLines []string    `toml:"exclude_lines"`
	Destination  Destination `toml:"destination"`
	Files        []FileSpec  `toml:"files"`

	facility, severity int
	excludeLines       []*regexp.Regexp
	interval           time.Duration
}

type Destination struct {
	Host string `toml:"host"`
	Port int    `toml:"port"`
	// Protocol is "udp" (the default) or "tcp".
	Protocol string `toml:"protocol"`
}

func (d Destination) addr() string { return net.JoinHostPort(d.Host, strconv.Itoa(d.Port)) }

// FileSpec is one [[files]] entry: a file, a folder, or a pattern with
// wildcards matching either.
type FileSpec struct {
	Path string `toml:"path"`
	// Match limits a folder to file names matching these patterns, like
	// "apache*.log". Without it, a folder's files are all followed except
	// rotated and compressed ones (app.log.1, app.log-20261213, *.gz).
	Match []string `toml:"match"`
	// Recursive includes a folder's subfolders, also ones created later.
	// Default true.
	Recursive *bool `toml:"recursive"`
	// Exclude are regular expressions; files whose path matches are skipped.
	Exclude []string `toml:"exclude"`
	// Tag is sent as the program name; default each file's own name.
	Tag string `toml:"tag"`

	exclude []*regexp.Regexp
}

func (s FileSpec) recursive() bool { return s.Recursive == nil || *s.Recursive }

// Load reads and checks a config file. Relative paths in it are relative to
// the file's folder, so the same config works however it's started.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return Parse(b, path, filepath.Dir(abs))
}

// Parse checks config bytes; name is used in errors, and relative paths are
// resolved against dir.
func Parse(b []byte, name, dir string) (*Config, error) {
	var c Config
	if err := conffile.Decode(b, name, &c); err != nil {
		return nil, err
	}
	if err := c.check(dir); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &c, nil
}

func (c *Config) check(dir string) error {
	d := &c.Destination
	switch {
	case d.Host == "":
		return errors.New("destination.host is required")
	case d.Port < 1 || d.Port > 65535:
		return errors.New("destination.port must be a port number, 1 to 65535")
	}
	switch d.Protocol {
	case "":
		d.Protocol = "udp"
	case "tcp", "udp":
	default:
		return fmt.Errorf("destination.protocol must be \"udp\" or \"tcp\", got %q", d.Protocol)
	}

	if c.Hostname == "" {
		h, err := os.Hostname()
		if err != nil {
			return fmt.Errorf("finding this machine's name (set hostname instead): %w", err)
		}
		c.Hostname = h
	}
	c.Hostname = printable(c.Hostname, 255)

	var ok bool
	if c.Facility == "" {
		c.Facility = "user"
	}
	if c.facility, ok = syslog.ParseFacility(c.Facility); !ok {
		return fmt.Errorf("facility %q isn't one; try \"user\" or \"local0\"", c.Facility)
	}
	if c.Severity == "" {
		c.Severity = "info"
	}
	if c.severity, ok = syslog.ParseSeverity(c.Severity); !ok {
		return fmt.Errorf("severity %q isn't one; try \"info\" or \"notice\"", c.Severity)
	}

	secs := 1.0
	if c.IntervalSeconds != nil {
		secs = *c.IntervalSeconds
	}
	if !(secs >= 0.1 && secs <= 10) { // also refuses NaN
		return fmt.Errorf("interval_seconds must be 0.1 to 10, got %g", secs)
	}
	c.interval = time.Duration(secs * float64(time.Second))

	if c.StateFile == "" {
		c.StateFile = "cairn-tail.state"
	}
	c.StateFile = resolve(dir, c.StateFile)

	var err error
	if c.excludeLines, err = compile("exclude_lines", c.ExcludeLines); err != nil {
		return err
	}
	if len(c.Files) == 0 {
		return errors.New("add at least one [[files]] entry")
	}
	for i := range c.Files {
		f := &c.Files[i]
		if f.Path == "" {
			return fmt.Errorf("[[files]] entry %d has no path", i+1)
		}
		f.Path = resolve(dir, f.Path)
		if _, err := filepath.Match(f.Path, ""); err != nil {
			return fmt.Errorf("files path %q: %w", f.Path, err)
		}
		for _, m := range f.Match {
			if strings.Contains(m, "/") {
				return fmt.Errorf("files match %q: give a file name pattern, without folders", m)
			}
			if _, err := filepath.Match(m, ""); err != nil {
				return fmt.Errorf("files match %q: %w", m, err)
			}
		}
		if f.exclude, err = compile("files exclude", f.Exclude); err != nil {
			return err
		}
		f.Tag = printable(f.Tag, 48)
	}
	return nil
}

func resolve(dir, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(dir, p)
}

func compile(what string, exprs []string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, e := range exprs {
		re, err := regexp.Compile(e)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		out = append(out, re)
	}
	return out, nil
}

// printable makes s fit a syslog header field: visible ASCII only (others
// become "_"), at most max bytes.
func printable(s string, max int) string {
	b := []byte(s)
	for i, c := range b {
		if c < 33 || c > 126 {
			b[i] = '_'
		}
	}
	if len(b) > max {
		b = b[:max]
	}
	return string(b)
}
