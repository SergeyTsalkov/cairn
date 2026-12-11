package syslog

import (
	"reflect"
	"testing"
	"time"
)

var chicago, _ = time.LoadLocation("America/Chicago")

func parser(now time.Time) *Parser {
	return &Parser{Location: chicago, Now: func() time.Time { return now }}
}

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParse(t *testing.T) {
	now := ts("2026-12-10T12:00:00-06:00")
	tests := []struct {
		name string
		in   string
		want Message
	}{
		// RFC 5424 section 6.5 examples.
		{"5424 example 1",
			"<34>1 2003-10-11T22:14:15.003Z mymachine.example.com su - ID47 - \xEF\xBB\xBF'su root' failed for lonvick on /dev/pts/8",
			Message{Facility: 4, Severity: 2, Version: 1, Timestamp: ts("2003-10-11T22:14:15.003Z"),
				Hostname: "mymachine.example.com", AppName: "su", MsgID: "ID47",
				Message: "'su root' failed for lonvick on /dev/pts/8"}},
		{"5424 example 2",
			"<165>1 2003-08-24T05:14:15.000003-07:00 192.0.2.1 myproc 8710 - - %% It's time to make the do-nuts.",
			Message{Facility: 20, Severity: 5, Version: 1, Timestamp: ts("2003-08-24T05:14:15.000003-07:00"),
				Hostname: "192.0.2.1", AppName: "myproc", ProcID: "8710",
				Message: "%% It's time to make the do-nuts."}},
		{"5424 structured data, no message",
			`<165>1 2003-10-11T22:14:15.003Z mymachine.example.com evntslog - ID47 [exampleSDID@32473 iut="3" eventSource="Application" eventID="1011"][examplePriority@32473 class="high"]`,
			Message{Facility: 20, Severity: 5, Version: 1, Timestamp: ts("2003-10-11T22:14:15.003Z"),
				Hostname: "mymachine.example.com", AppName: "evntslog", MsgID: "ID47",
				StructuredData: map[string]map[string]string{
					"exampleSDID@32473":     {"iut": "3", "eventSource": "Application", "eventID": "1011"},
					"examplePriority@32473": {"class": "high"},
				}}},
		{"5424 SD escapes and message",
			`<14>1 - host app - - [x@1 q="a \"quoted\" \]bracket\\ value"] hello`,
			Message{Facility: 1, Severity: 6, Version: 1, Hostname: "host", AppName: "app",
				StructuredData: map[string]map[string]string{"x@1": {"q": `a "quoted" ]bracket\ value`}},
				Message:        "hello"}},
		{"5424 all nil",
			"<14>1 - - - - - -",
			Message{Facility: 1, Severity: 6, Version: 1}},

		// RFC 3164 and the dialects seen in the wild.
		{"3164 classic",
			"<34>Oct 11 22:14:15 mymachine su: 'su root' failed for lonvick on /dev/pts/8",
			Message{Facility: 4, Severity: 2, Timestamp: time.Date(2026, 10, 11, 22, 14, 15, 0, chicago),
				Hostname: "mymachine", AppName: "su", Message: "'su root' failed for lonvick on /dev/pts/8"}},
		{"3164 with pid, space-padded day",
			"<38>Dec  1 08:00:01 web-01 sshd[1234]: Accepted publickey for deploy",
			Message{Facility: 4, Severity: 6, Timestamp: time.Date(2026, 12, 1, 8, 0, 1, 0, chicago),
				Hostname: "web-01", AppName: "sshd", ProcID: "1234", Message: "Accepted publickey for deploy"}},
		{"3164 zero-padded day",
			"<13>Dec 01 08:00:01 web-01 app: x",
			Message{Facility: 1, Severity: 5, Timestamp: time.Date(2026, 12, 1, 8, 0, 1, 0, chicago),
				Hostname: "web-01", AppName: "app", Message: "x"}},
		{"3164 no hostname (tag right after timestamp)",
			"<13>Dec 10 11:59:00 kernel: [ 1.234] usb 1-1: new device",
			Message{Facility: 1, Severity: 5, Timestamp: time.Date(2026, 12, 10, 11, 59, 0, 0, chicago),
				AppName: "kernel", Message: "[ 1.234] usb 1-1: new device"}},
		{"3164 no hostname, tag with pid",
			"<13>Dec 10 11:59:00 cron[99]: job done",
			Message{Facility: 1, Severity: 5, Timestamp: time.Date(2026, 12, 10, 11, 59, 0, 0, chicago),
				AppName: "cron", ProcID: "99", Message: "job done"}},
		{"3164 with RFC 3339 timestamp (rsyslog)",
			"<30>2026-12-10T17:59:00.123456+00:00 db-01 systemd[1]: Started Session 4.",
			Message{Facility: 3, Severity: 6, Timestamp: ts("2026-12-10T17:59:00.123456+00:00"),
				Hostname: "db-01", AppName: "systemd", ProcID: "1", Message: "Started Session 4."}},
		{"3164 with year",
			"<13>Dec 10 2026 11:59:00 fw-edge filter: drop",
			Message{Facility: 1, Severity: 5, Timestamp: time.Date(2026, 12, 10, 11, 59, 0, 0, chicago),
				Hostname: "fw-edge", AppName: "filter", Message: "drop"}},
		{"3164 fractional seconds",
			"<13>Dec 10 11:59:00.250 host app: x",
			Message{Facility: 1, Severity: 5, Timestamp: time.Date(2026, 12, 10, 11, 59, 0, 250e6, chicago),
				Hostname: "host", AppName: "app", Message: "x"}},
		{"no timestamp: everything is message, no hostname guess",
			"<13>something happened here",
			Message{Facility: 1, Severity: 5, Message: "something happened here"}},
		{"no timestamp but a tag",
			"<13>myapp: something happened",
			Message{Facility: 1, Severity: 5, AppName: "myapp", Message: "something happened"}},
		{"PRI only",
			"<0>",
			Message{}},
		{"trailing newline and NUL trimmed",
			"<13>Dec 10 11:59:00 host app: x\r\n\x00",
			Message{Facility: 1, Severity: 5, Timestamp: time.Date(2026, 12, 10, 11, 59, 0, 0, chicago),
				Hostname: "host", AppName: "app", Message: "x"}},
		{"looks like 5424 but isn't: falls back to legacy",
			"<13>1 apple a day",
			Message{Facility: 1, Severity: 5, Message: "1 apple a day"}},
		{"max PRI",
			"<191>x",
			Message{Facility: 23, Severity: 7, Message: "x"}},
	}
	p := parser(now)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := p.Parse([]byte(tt.in))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if !got.Timestamp.Equal(tt.want.Timestamp) {
				t.Errorf("Timestamp = %v, want %v", got.Timestamp, tt.want.Timestamp)
			}
			got.Timestamp, tt.want.Timestamp = time.Time{}, time.Time{}
			if !reflect.DeepEqual(*got, tt.want) {
				t.Errorf("\n got %+v\nwant %+v", *got, tt.want)
			}
		})
	}
}

func TestNotSyslog(t *testing.T) {
	p := parser(time.Now())
	for _, in := range []string{
		"", "hello", "GET / HTTP/1.1", "<>x", "<192>x", "<1a>x", "<1234>x", "\x16\x03\x01\x02\x00", "<13",
	} {
		if _, err := p.Parse([]byte(in)); err != ErrNotSyslog {
			t.Errorf("Parse(%q): err = %v, want ErrNotSyslog", in, err)
		}
	}
}

func TestYearRollover(t *testing.T) {
	// A "Dec 31" message received on Jan 1 belongs to last year...
	p := parser(time.Date(2027, 1, 1, 0, 0, 5, 0, chicago))
	m, _ := p.Parse([]byte("<13>Dec 31 23:59:58 host app: x"))
	if m.Timestamp.Year() != 2026 {
		t.Errorf("Dec 31 received Jan 1: year %d, want 2026", m.Timestamp.Year())
	}
	// ...and a "Jan 1" message from a fast clock received Dec 31 is next year's.
	p = parser(time.Date(2026, 12, 31, 23, 59, 50, 0, chicago))
	m, _ = p.Parse([]byte("<13>Jan  1 00:00:02 host app: x"))
	if m.Timestamp.Year() != 2027 {
		t.Errorf("Jan 1 received Dec 31: year %d, want 2027", m.Timestamp.Year())
	}
}

func TestClean(t *testing.T) {
	if got := Clean("ok\x00 bad\xff\xfe end"); got != "ok bad� end" {
		t.Errorf("Clean = %q", got)
	}
	if got := Clean("plain"); got != "plain" {
		t.Errorf("Clean(plain) = %q", got)
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"<34>1 2003-10-11T22:14:15.003Z host su - ID47 [a b=\"c\"] msg",
		"<38>Dec  1 08:00:01 web-01 sshd[1234]: Accepted",
		"<13>x", "<0>",
	} {
		f.Add([]byte(s))
	}
	p := parser(time.Now())
	f.Fuzz(func(t *testing.T, b []byte) {
		p.Parse(b) // must not panic
	})
}
