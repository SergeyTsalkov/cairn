package intakes

import "testing"

func TestFilterMatch(t *testing.T) {
	const line = `web-01 sshd: Received disconnect from 10.0.0.1: 100% *done* C:\tmp?`
	for _, c := range []struct {
		pattern string
		regex   bool
		want    bool
	}{
		{"Received disconnect", false, true},
		{"received DISCONNECT", false, true},
		{"sshd*disconnect", false, true},
		{"disconnect*sshd", false, false}, // in order
		{"*sshd*", false, true},
		{"web-??", false, true},
		{"WEB-?? SSHD*from", false, true},
		{"web-01?sshd: ?eceived", false, true},
		{"sshd?Received", false, false}, // ? is exactly one character
		{`\*done\*`, false, true},
		{`\*disconnect`, false, false},
		{`tmp\?`, false, true},
		{`sshd\?`, false, false},
		{`c:\tmp`, false, true}, // other backslashes are plain
		{`C:\\tmp`, false, true},
		{`[a-z]`, false, false}, // only * and ? are special
		{`10.0.0.1`, false, true},
		{`10x0`, false, false},
		{`^\S+ SSHD: `, true, true},
		{`^sshd`, true, false},
		{`(?-i:SSHD)`, true, false}, // case can still be asked for
	} {
		m, err := Compile([]Filter{{Pattern: c.pattern, Regex: c.regex, Active: true}})
		if err != nil {
			t.Errorf("%q: %v", c.pattern, err)
		} else if got := m.Match(line); got != c.want {
			t.Errorf("%q (regex %v): matched %v", c.pattern, c.regex, got)
		}
	}
	if m, err := Compile([]Filter{{Pattern: "sshd"}}); m != nil || err != nil {
		t.Errorf("inactive filter compiled: %v %v", m, err)
	}
	m, _ := Compile([]Filter{{Pattern: "a?c*e", Active: true}})
	if !m.Match("h p: xabc\nde") {
		t.Error("wildcards don't cross line breaks")
	}
}

func TestFilterCheck(t *testing.T) {
	for _, f := range []Filter{
		{Pattern: "*"}, {Pattern: "**"}, {Pattern: "?"}, {Pattern: "* *"}, {Pattern: "*?*"},
		{Pattern: ".*", Regex: true}, {Pattern: "sshd|", Regex: true}, {Pattern: `\S`, Regex: true}, {Pattern: "x*", Regex: true},
		{Pattern: "(unclosed", Regex: true}, {Pattern: `\Qunclosed`, Regex: true},
	} {
		if f.check() == "" {
			t.Errorf("%q (regex %v) accepted", f.Pattern, f.Regex)
		}
	}
	for _, f := range []Filter{
		{Pattern: "cron"}, {Pattern: "a*b?c"}, {Pattern: `\*`}, {Pattern: "(unclosed"},
		{Pattern: "sshd|cron", Regex: true}, {Pattern: "^.{0,10}$", Regex: true}, {Pattern: "^.{500,}$", Regex: true},
	} {
		if msg := f.check(); msg != "" {
			t.Errorf("%q (regex %v) refused: %s", f.Pattern, f.Regex, msg)
		}
	}
}
