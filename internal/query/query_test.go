package query

import (
	"fmt"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "<empty>"},
		{"   ", "<empty>"},
		{"sshd", `"sshd"`},
		{"access denied", `and("access", "denied")`},
		{`"access denied" 1.2.3.4 -sshd`, `and("access denied", "1.2.3.4", not("sshd"))`},
		{`'single quoted'`, `"single quoted"`},
		{`"say \"hi\""`, `"say \"hi\""`},
		{"a OR b", `or("a", "b")`},
		{"a b OR c", `or(and("a", "b"), "c")`},
		{"a AND b", `and("a", "b")`},
		{"NOT a", `not("a")`},
		{"--a", `not(not("a"))`},
		{"(a OR b) c", `and(or("a", "b"), "c")`},
		{"(a OR (b c))", `or("a", and("b", "c"))`},
		{"-(a OR b)", `not(or("a", "b"))`},
		// Words keep inner hyphens and balanced parentheses.
		{"web-01", `"web-01"`},
		{"pam_unix(cron:session)", `"pam_unix(cron:session)"`},
		{"(pam_unix(cron:session) OR x)", `or("pam_unix(cron:session)", "x")`},
		{"(a b)", `and("a", "b")`},
		{"foo)", `"foo)"`}, // no open group: literal
		{"-", `"-"`},
		{"a - b", `and("a", "-", "b")`},
		// Lowercase or/and/not are words.
		{"or and not", `and("or", "and", "not")`},
		// Fields, with aliases; unknown "fields" are words.
		{"host:web-01", `host:"web-01"`},
		{"hostname:abc message:'login invalid'", `and(host:"abc", message:"login invalid")`},
		{"system:db-* program:sshd", `and(host:"db-*", program:"sshd")`},
		{`HOST:x msg:"a b" app:cron sev:err facility:auth`, `and(host:"x", message:"a b", program:"cron", severity:"err", facility:"auth")`},
		{"error: disk full", `and("error:", "disk", "full")`},
		{"key:value", `"key:value"`},
		{"-host:web-01", `not(host:"web-01")`},
		{`(program:"my app" OR program:cron)`, `or(program:"my app", program:"cron")`},
		{"url:http://x/y?a=b", `"url:http://x/y?a=b"`},
		{"message:a:b", `message:"a:b"`},
	} {
		n, err := Parse(c.in)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.in, err)
			continue
		}
		if got := String(n); got != c.want {
			t.Errorf("Parse(%q) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`"open`, "never closed"},
		{`host:"open`, "never closed"},
		{`""`, "Empty quotes"},
		{"(a", "never closed"},
		{"a)", ""}, // literal "a)": not an error
		{"(a))", ") without a matching ("},
		{"()", "Empty parentheses"},
		{"a OR", "both sides"},
		{"OR a", "both sides"},
		{"a OR OR b", "both sides"},
		{"AND a", "both sides"},
		{"a AND", "both sides"},
		{"NOT", "needs something after"},
		{"a NOT", "needs something after"},
		{"host:", "needs something after"},
		{"severity: x", "needs something after"},
	} {
		_, err := Parse(c.in)
		if c.want == "" {
			if err != nil {
				t.Errorf("Parse(%q): unexpected error %v", c.in, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Parse(%q) error = %v, want %q", c.in, err, c.want)
		}
	}
}

func TestSQL(t *testing.T) {
	compile := func(q string) (string, []any, error) {
		n, err := Parse(q)
		if err != nil {
			t.Fatalf("Parse(%q): %v", q, err)
		}
		var args []any
		arg := func(v any) string { args = append(args, v); return "$" + string(rune('0'+len(args))) }
		hosts := func(p string) ([]int64, error) {
			args = append(args, "hosts:"+p) // record the lookup among the args
			return map[string][]int64{"web-01": {7}, "web-%": {7, 8}}[p], nil
		}
		s, err := SQL(n, arg, hosts)
		return s, args, err
	}
	for _, c := range []struct {
		in, sql string
		args    []any
	}{
		{"disk", "(e.message ILIKE $1 OR e.app_name ILIKE $1)", []any{"%disk%"}},
		{"100%_done", "(e.message ILIKE $1 OR e.app_name ILIKE $1)", []any{`%100\%\_done%`}},
		{`back\slash`, "(e.message ILIKE $1 OR e.app_name ILIKE $1)", []any{`%back\\slash%`}},
		{"message:a*b", "e.message ILIKE $1", []any{"%a*b%"}}, // * is literal in text
		{"program:ssh*", "e.app_name ILIKE $1", []any{"ssh%"}},
		{"program:my_app", "e.app_name ILIKE $1", []any{`my\_app`}},
		{"host:web-01", "e.system_id = $2", []any{"hosts:web-01", int64(7)}},
		{"host:nope", "false", []any{"hosts:nope"}},
		{"host:web-*", "e.system_id = ANY($2)", []any{"hosts:web-%", []int64{7, 8}}},
		{"severity:warning", "e.severity <= 4", nil},
		{"severity:ERROR", "e.severity <= 3", nil},
		{"severity:0", "e.severity <= 0", nil},
		{"severity:debug", "true", nil},
		{"facility:local0", "e.facility = 16", nil},
		{"-a", "NOT coalesce((e.message ILIKE $1 OR e.app_name ILIKE $1), false)", []any{"%a%"}},
		{"a OR -severity:err", "((e.message ILIKE $1 OR e.app_name ILIKE $1) OR NOT coalesce(e.severity <= 3, false))", []any{"%a%"}},
	} {
		sql, args, err := compile(c.in)
		if err != nil {
			t.Errorf("SQL(%q): %v", c.in, err)
			continue
		}
		if sql != c.sql {
			t.Errorf("SQL(%q) =\n  %s\nwant\n  %s", c.in, sql, c.sql)
		}
		if len(args) != len(c.args) {
			t.Errorf("SQL(%q) args = %q, want %q", c.in, args, c.args)
			continue
		}
		for i := range args {
			if fmt.Sprint(args[i]) != fmt.Sprint(c.args[i]) {
				t.Errorf("SQL(%q) args = %q, want %q", c.in, args, c.args)
			}
		}
	}
	for _, q := range []string{"severity:loud", "facility:local9", "sev:8"} {
		if _, _, err := compile(q); err == nil {
			t.Errorf("SQL(%q): no error", q)
		}
	}
}

// Parse must never panic, whatever it's given.
func FuzzParse(f *testing.F) {
	for _, s := range []string{`"a" -b (c OR d)`, `host:"x y`, `((()))`, `-"`, `a:"b\"`, "NOT NOT", "x)"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n, err := Parse(s)
		if err == nil && n != nil {
			SQL(n, func(any) string { return "$1" }, func(string) ([]int64, error) { return []int64{1, 2}, nil })
		}
	})
}
