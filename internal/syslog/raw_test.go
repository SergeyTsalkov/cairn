package syslog

import (
	"testing"
	"time"
)

func TestSplitJoinRaw(t *testing.T) {
	p := &Parser{Location: time.UTC}
	for _, in := range []string{
		"<38>Dec  1 08:00:01 web-01 sshd[1234]: Accepted publickey for deploy",
		"<38>Dec  1 08:00:01 web-01 sshd[1234]: trailing newline is framing\n",
		"<38>Dec  1 08:00:01 web-01 sshd[1234]: CRLF and NUL\r\n\x00",
		"<34>1 2003-10-11T22:14:15.003Z host su - ID47 [a b=\"c\"] \xEF\xBB\xBFwith BOM",
		`<165>1 2003-10-11T22:14:15.003Z host app - - [x@1 q="\]"]`, // no message
		"<13>no timestamp at all",
		"<13>Dec  1 08:00:01 host app: bad \xff utf8 and \x00 NUL",
		"<0>",
	} {
		m, err := p.Parse([]byte(in))
		if err != nil {
			t.Fatalf("Parse(%q): %v", in, err)
		}
		msg := Clean(m.Message)
		header, full := SplitRaw([]byte(in), msg)
		if full != nil {
			t.Errorf("%q: message %q is not the tail; header/message split failed", in, msg)
		}
		want := Clean(string(trimFraming([]byte(in))))
		if got := JoinRaw(header, msg, full); got != want {
			t.Errorf("round trip:\n got %q\nwant %q", got, want)
		}
	}
}

func TestSplitRawFallback(t *testing.T) {
	header, full := SplitRaw([]byte("<13>original text"), "something else")
	if header != "" || full == nil || *full != "<13>original text" {
		t.Fatalf("fallback: header=%q full=%v", header, full)
	}
	if got := JoinRaw(header, "something else", full); got != "<13>original text" {
		t.Errorf("JoinRaw fallback = %q", got)
	}
}

func trimFraming(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r' || b[len(b)-1] == 0) {
		b = b[:len(b)-1]
	}
	return b
}
