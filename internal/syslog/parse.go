// Package syslog parses syslog messages: RFC 5424, and the many dialects of
// RFC 3164 ("BSD syslog") that real devices send.
//
// The parser is strict about one thing: a message must start with a valid
// <PRI>. Anything else is noise and is rejected with ErrNotSyslog. Past the
// PRI it is lenient, since legacy senders vary widely; whatever it can't
// identify ends up in Message.
package syslog

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var ErrNotSyslog = errors.New("not a syslog message")

type Message struct {
	Facility int // 0-23
	Severity int // 0 (emergency) - 7 (debug)
	// Version is 1 for RFC 5424, 0 for RFC 3164 / legacy formats.
	Version int
	// Timestamp is the sender's claimed time; zero if absent or unparseable.
	Timestamp time.Time
	Hostname  string
	AppName   string
	ProcID    string
	MsgID     string
	// StructuredData maps SD-ID → param → value (RFC 5424 only); nil if none.
	StructuredData map[string]map[string]string
	Message        string
}

// Parser holds the context needed to interpret legacy timestamps.
type Parser struct {
	// Location is used for RFC 3164 timestamps, which carry no timezone.
	Location *time.Location
	// Now returns the current time; RFC 3164 timestamps carry no year, so the
	// year closest to now is chosen. Defaults to time.Now.
	Now func() time.Time
}

func (p *Parser) loc() *time.Location {
	if p.Location == nil {
		return time.UTC
	}
	return p.Location
}

func (p *Parser) now() time.Time {
	if p.Now == nil {
		return time.Now()
	}
	return p.Now()
}

// Parse parses one message. Trailing newlines and NULs are ignored.
func (p *Parser) Parse(b []byte) (*Message, error) {
	b = bytes.TrimRight(b, "\r\n\x00")
	pri, rest, ok := parsePRI(b)
	if !ok {
		return nil, ErrNotSyslog
	}
	m := &Message{Facility: pri / 8, Severity: pri % 8}
	s := string(rest)
	if looksLike5424(s) && parse5424(s, m) {
		return m, nil
	}
	*m = Message{Facility: pri / 8, Severity: pri % 8}
	p.parse3164(s, m)
	return m, nil
}

// parsePRI reads "<N>" where N is 0-191.
func parsePRI(b []byte) (int, []byte, bool) {
	if len(b) < 3 || b[0] != '<' {
		return 0, nil, false
	}
	end := bytes.IndexByte(b[:min(len(b), 5)], '>')
	if end < 2 {
		return 0, nil, false
	}
	n := 0
	for _, c := range b[1:end] {
		if c < '0' || c > '9' {
			return 0, nil, false
		}
		n = n*10 + int(c-'0')
	}
	if n > 191 {
		return 0, nil, false
	}
	return n, b[end+1:], true
}

// looksLike5424 checks for "VERSION SP" right after the PRI.
func looksLike5424(s string) bool {
	i := 0
	for i < len(s) && i < 3 && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i > 0 && s[0] != '0' && i < len(s) && s[i] == ' '
}

// nextField splits off the next space-delimited field.
func nextField(s string) (field, rest string, ok bool) {
	i := strings.IndexByte(s, ' ')
	if i < 0 {
		return s, "", s != ""
	}
	return s[:i], s[i+1:], i > 0
}

func nilable(f string) string {
	if f == "-" {
		return ""
	}
	return f
}

const bom = "\xEF\xBB\xBF"

// parse5424 fills m from an RFC 5424 message (everything after the PRI).
// It returns false if the header doesn't conform, so the caller can fall
// back to the legacy parser.
func parse5424(s string, m *Message) bool {
	var f [6]string
	var ok bool
	for i := range f {
		if f[i], s, ok = nextField(s); !ok {
			return false
		}
	}
	m.Version, _ = strconv.Atoi(f[0])
	if f[1] != "-" {
		t, err := time.Parse(time.RFC3339Nano, f[1])
		if err != nil {
			return false
		}
		m.Timestamp = t
	}
	m.Hostname, m.AppName, m.ProcID, m.MsgID = nilable(f[2]), nilable(f[3]), nilable(f[4]), nilable(f[5])

	switch {
	case strings.HasPrefix(s, "-"):
		s = s[1:]
	case strings.HasPrefix(s, "["):
		sd, rest, ok := parseSD(s)
		if !ok {
			return false
		}
		m.StructuredData, s = sd, rest
	default:
		return false
	}
	if s != "" {
		if s[0] != ' ' {
			return false
		}
		s = s[1:]
	}
	m.Message = strings.TrimPrefix(s, bom)
	return true
}

// parseSD parses one or more SD-ELEMENTs: [id name="value" ...][id2 ...]
// Values may escape '"', '\' and ']' with a backslash.
func parseSD(s string) (map[string]map[string]string, string, bool) {
	sd := map[string]map[string]string{}
	for strings.HasPrefix(s, "[") {
		s = s[1:]
		end := strings.IndexAny(s, " ]")
		if end <= 0 {
			return nil, "", false
		}
		id := s[:end]
		params := sd[id]
		if params == nil {
			params = map[string]string{}
			sd[id] = params
		}
		s = s[end:]
		for strings.HasPrefix(s, " ") {
			s = s[1:]
			eq := strings.IndexByte(s, '=')
			if eq <= 0 || eq+1 >= len(s) || s[eq+1] != '"' {
				return nil, "", false
			}
			name := s[:eq]
			s = s[eq+2:]
			var val strings.Builder
			closed := false
			for i := 0; i < len(s); i++ {
				c := s[i]
				if c == '\\' && i+1 < len(s) && strings.IndexByte(`"\]`, s[i+1]) >= 0 {
					val.WriteByte(s[i+1])
					i++
					continue
				}
				if c == '"' {
					s = s[i+1:]
					closed = true
					break
				}
				val.WriteByte(c)
			}
			if !closed {
				return nil, "", false
			}
			params[name] = val.String()
		}
		if !strings.HasPrefix(s, "]") {
			return nil, "", false
		}
		s = s[1:]
	}
	return sd, s, true
}

// Legacy timestamp layouts, most common first. "_2" accepts "Dec  1" and "Dec 01".
var legacyLayouts = []struct {
	layout  string
	hasYear bool
}{
	{"Jan _2 15:04:05", false},
	{"Jan _2 2006 15:04:05", true},
}

// fraction consumes optional fractional seconds (".123", ".123456").
func fraction(s string) (time.Duration, string) {
	if len(s) < 2 || s[0] != '.' {
		return 0, s
	}
	i, ns, scale := 1, 0, int(time.Second)
	for i < len(s) && s[i] >= '0' && s[i] <= '9' && i <= 9 {
		scale /= 10
		ns += int(s[i]-'0') * scale
		i++
	}
	if i == 1 {
		return 0, s
	}
	return time.Duration(ns), s[i:]
}

// parse3164 fills m from a legacy message, as best it can:
// [TIMESTAMP SP] [HOSTNAME SP] [TAG[PID]: ] MESSAGE
func (p *Parser) parse3164(s string, m *Message) {
	hadTime := false

	// Timestamp: RFC 3339 (rsyslog and others use it in legacy format) or BSD style.
	if field, rest, ok := nextField(s); ok && len(field) >= 20 && field[4] == '-' {
		if t, err := time.Parse(time.RFC3339Nano, field); err == nil {
			m.Timestamp, s, hadTime = t, rest, true
		}
	}
	if !hadTime {
		for _, l := range legacyLayouts {
			n := len(l.layout)
			if len(s) < n {
				continue
			}
			t, err := time.ParseInLocation(l.layout, s[:n], p.loc())
			if err != nil {
				continue
			}
			frac, rest := fraction(s[n:])
			t = t.Add(frac)
			if !l.hasYear {
				t = p.closestYear(t)
			}
			m.Timestamp, s, hadTime = t, strings.TrimPrefix(rest, " "), true
			break
		}
	}

	// Hostname: only trusted after a timestamp, and only if it doesn't look
	// like a tag ("sshd[12]:" or "kernel:") — many senders omit the hostname.
	if hadTime {
		if field, rest, ok := nextField(s); ok && isHostname(field) && rest != "" {
			m.Hostname, s = field, rest
		}
	}

	// Tag: "app:" or "app[pid]:".
	if app, pid, rest, ok := parseTag(s); ok {
		m.AppName, m.ProcID, s = app, pid, rest
	}
	m.Message = s
}

func isHostname(f string) bool {
	if len(f) > 255 || strings.HasSuffix(f, ":") {
		return false
	}
	for i := 0; i < len(f); i++ {
		c := f[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '-' || c == '_' || c == ':') {
			return false
		}
	}
	return true
}

func parseTag(s string) (app, pid, rest string, ok bool) {
	i := 0
	for i < len(s) && i < 48 {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '_' || c == '-' || c == '.' || c == '/' {
			i++
			continue
		}
		break
	}
	if i == 0 || i >= len(s) {
		return "", "", "", false
	}
	app, s = s[:i], s[i:]
	if s[0] == '[' {
		end := strings.IndexByte(s, ']')
		if end < 2 || end > 129 {
			return "", "", "", false
		}
		pid, s = s[1:end], s[end+1:]
	}
	if !strings.HasPrefix(s, ":") {
		return "", "", "", false
	}
	return app, pid, strings.TrimPrefix(s[1:], " "), true
}

// closestYear picks the year (last, this or next) that puts t nearest to now,
// which handles messages sent just before New Year and received just after.
func (p *Parser) closestYear(t time.Time) time.Time {
	now := p.now().In(t.Location())
	best := t
	bestDiff := time.Duration(1<<63 - 1)
	for _, y := range []int{now.Year() - 1, now.Year(), now.Year() + 1} {
		c := time.Date(y, t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
		d := c.Sub(now)
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			best, bestDiff = c, d
		}
	}
	return best
}

// Clean makes s safe to store as Postgres text: invalid UTF-8 is replaced
// with U+FFFD and NUL bytes (which text can't hold) are removed.
func Clean(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	return s
}
