package events

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/query"
	"cairn/internal/testdb"
)

type fixture struct {
	pool                *pgxpool.Pool
	acme, globex        int64
	web, db, globexHost int64
	webGroup            int64
	base                time.Time
}

// setup stores 25 events for Acme (web-01 and db-01 alternating, one minute
// apart, severity cycling 0-7) and 3 for Globex.
func setup(t *testing.T) *fixture {
	ctx := context.Background()
	f := &fixture{pool: testdb.New(t), base: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	q := func(sql string, args ...any) int64 {
		var id int64
		if err := f.pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	f.acme = q(`INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`)
	f.globex = q(`INSERT INTO accounts (name) VALUES ('Globex') RETURNING id`)
	f.web = q(`INSERT INTO systems (account_id, name) VALUES ($1, 'web-01') RETURNING id`, f.acme)
	f.db = q(`INSERT INTO systems (account_id, name) VALUES ($1, 'db-01') RETURNING id`, f.acme)
	f.globexHost = q(`INSERT INTO systems (account_id, name) VALUES ($1, 'gx-01') RETURNING id`, f.globex)
	f.webGroup = q(`INSERT INTO groups (account_id, name) VALUES ($1, 'web') RETURNING id`, f.acme)
	if _, err := f.pool.Exec(ctx, `INSERT INTO group_system VALUES ($1, $2, $3)`, f.acme, f.webGroup, f.web); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `CREATE TABLE ev_all PARTITION OF syslog_events FOR VALUES FROM (MINVALUE) TO (MAXVALUE)`); err != nil {
		t.Fatal(err)
	}
	ins := func(account, system int64, at time.Time, sev int, msg string) {
		_, err := f.pool.Exec(ctx, `INSERT INTO syslog_events
			(received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header,
			 facility, severity, syslog_version, message)
			VALUES ($1, 3, $2, 0, $3, '10.0.0.1', '<13>hdr ', 1, $4, 0, $5)`, at, account, system, sev, msg)
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 25; i++ {
		sys := f.web
		if i%2 == 1 {
			sys = f.db
		}
		ins(f.acme, sys, f.base.Add(time.Duration(i)*time.Minute), i%8, "acme")
	}
	// Two events with the same timestamp: the id breaks the tie.
	ins(f.globex, f.globexHost, f.base, 6, "gx")
	ins(f.globex, f.globexHost, f.base, 6, "gx")
	ins(f.globex, f.globexHost, f.base.Add(time.Minute), 6, "gx")
	return f
}

func (f *fixture) filter() Filter {
	return Filter{AccountID: f.acme, From: f.base.Add(-time.Hour), To: f.base.Add(time.Hour)}
}

func TestPagingWalksEverythingOnce(t *testing.T) {
	f := setup(t)
	s := NewStore(f.pool)
	ctx := context.Background()

	// Walk older, page by page.
	var seen []int64
	var before *Cursor
	pages := 0
	for {
		p, err := s.List(ctx, f.filter(), before, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if pages == 1 && p.HasNewer {
			t.Error("first page claims newer events")
		}
		for i, e := range p.Events {
			if e.Message != "acme" {
				t.Fatalf("another account's event leaked: %+v", e)
			}
			if e.Raw != "<13>hdr acme" {
				t.Errorf("raw = %q", e.Raw)
			}
			if i > 0 && !p.Events[i-1].ReceivedAt.After(e.ReceivedAt) {
				t.Error("page not newest-first")
			}
			seen = append(seen, e.ID)
		}
		if !p.HasOlder {
			break
		}
		c := p.Events[len(p.Events)-1].Cursor()
		before = &c
	}
	if len(seen) != 25 || pages != 3 {
		t.Fatalf("walked %d events in %d pages, want 25 in 3", len(seen), pages)
	}

	// Walk back newer from the oldest page.
	last := seen[len(seen)-1]
	var back int
	after := &Cursor{}
	{
		p, _ := s.List(ctx, f.filter(), before, nil, 10)
		c := p.Events[0].Cursor()
		after = &c
		back += len(p.Events)
		if p.Events[len(p.Events)-1].ID != last || !p.HasNewer {
			t.Fatal("oldest page wrong")
		}
	}
	for {
		p, err := s.List(ctx, f.filter(), nil, after, 10)
		if err != nil {
			t.Fatal(err)
		}
		if !p.HasOlder {
			t.Error("newer page should report older events")
		}
		back += len(p.Events)
		if !p.HasNewer {
			break
		}
		c := p.Events[0].Cursor()
		after = &c
	}
	if back != 25 {
		t.Errorf("walking back newer saw %d events, want 25", back)
	}
}

func TestFilters(t *testing.T) {
	f := setup(t)
	s := NewStore(f.pool)
	ctx := context.Background()
	count := func(fl Filter) int {
		p, err := s.List(ctx, fl, nil, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		return len(p.Events)
	}
	fl := f.filter()
	if n := count(fl); n != 25 {
		t.Errorf("all: %d", n)
	}
	fl.SystemID = f.web
	if n := count(fl); n != 13 {
		t.Errorf("system web-01: %d, want 13", n)
	}
	fl = f.filter()
	fl.GroupID = f.webGroup
	if n := count(fl); n != 13 {
		t.Errorf("group web: %d, want 13", n)
	}
	fl = f.filter()
	fl.Search, _ = query.Parse("severity:err") // err and worse: severities 0-3 of each cycle of 8
	if n := count(fl); n != 13 {
		t.Errorf("severity <= err: %d, want 13", n)
	}
	fl = f.filter()
	fl.From, fl.To = f.base.Add(5*time.Minute), f.base.Add(10*time.Minute)
	if n := count(fl); n != 5 {
		t.Errorf("time window: %d, want 5", n)
	}
	// A system from another account matches nothing.
	fl = f.filter()
	fl.SystemID = f.globexHost
	if n := count(fl); n != 0 {
		t.Errorf("other account's system: %d", n)
	}
}

func TestSameTimestampTieBreak(t *testing.T) {
	f := setup(t)
	s := NewStore(f.pool)
	fl := f.filter()
	fl.AccountID = f.globex
	p1, _ := s.List(context.Background(), fl, nil, nil, 2)
	c := p1.Events[1].Cursor()
	p2, _ := s.List(context.Background(), fl, &c, nil, 2)
	if len(p1.Events) != 2 || len(p2.Events) != 1 || p2.Events[0].ID == p1.Events[1].ID || p2.HasOlder {
		t.Fatalf("tie-break paging: p1=%d p2=%d", len(p1.Events), len(p2.Events))
	}
}

func TestCursorRoundTrip(t *testing.T) {
	c := Cursor{At: time.UnixMicro(1765400000123456), ID: 42}
	got, err := ParseCursor(c.String())
	if err != nil || !got.At.Equal(c.At) || got.ID != 42 {
		t.Fatalf("round trip: %v %v", got, err)
	}
	for _, bad := range []string{"", "x", "1-", "-1", "a-b"} {
		if _, err := ParseCursor(bad); err == nil {
			t.Errorf("ParseCursor(%q) accepted", bad)
		}
	}
}

// TestSearch runs queries against stored events and checks exactly which match.
func TestSearch(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `DELETE FROM syslog_events`); err != nil {
		t.Fatal(err)
	}
	// Globex has its own web-01, which host:web-01 from Acme must not match.
	gxWeb := int64(0)
	if err := f.pool.QueryRow(ctx, `INSERT INTO systems (account_id, name) VALUES ($1, 'web-01') RETURNING id`,
		f.globex).Scan(&gxWeb); err != nil {
		t.Fatal(err)
	}
	type ev struct {
		account, system int64
		sev, fac        int
		app             any // nil: no app name
		msg             string
	}
	evs := map[string]ev{
		"login":   {f.acme, f.web, 6, 4, "sshd", "Failed password for invalid user admin from 10.1.2.3"},
		"accept":  {f.acme, f.web, 6, 4, "sshd", "Accepted publickey for bob from 10.1.2.30"},
		"cron":    {f.acme, f.db, 6, 9, "CRON", "pam_unix(cron:session): session opened for user root"},
		"disk":    {f.acme, f.db, 2, 1, "kernel", "EXT4-fs error: disk full (100% used)"},
		"noapp":   {f.acme, f.db, 4, 1, nil, "Access Denied for user root"},
		"under":   {f.acme, f.web, 5, 16, "my_app", "job_42 done"},
		"globex":  {f.globex, gxWeb, 6, 4, "sshd", "Failed password for invalid user admin (globex)"},
		"percent": {f.acme, f.web, 3, 16, "my-app", "progress 100%_ish"},
	}
	for name, e := range evs {
		_, err := f.pool.Exec(ctx, `INSERT INTO syslog_events
			(received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header,
			 facility, severity, syslog_version, app_name, message)
			VALUES ($1, 3, $2, 0, $3, '10.0.0.1', $4, $5, $6, 0, $7, $8)`,
			f.base, e.account, e.system, name, e.fac, e.sev, e.app, e.msg)
		if err != nil {
			t.Fatal(err)
		}
	}
	// The raw header holds the test's name for each event, to report matches.
	match := func(q string) ([]string, error) {
		n, err := query.Parse(q)
		if err != nil {
			return nil, err
		}
		fl := f.filter()
		fl.Search = n
		var args []any
		where, err := NewStore(f.pool).where(ctx, fl, &args)
		if err != nil {
			return nil, err
		}
		rows, err := f.pool.Query(ctx, "SELECT e.raw_header FROM syslog_events e WHERE "+where, args...)
		if err != nil {
			return nil, err
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		slices.Sort(names)
		return names, err
	}
	for _, c := range []struct {
		q    string
		want []string
	}{
		{"failed", []string{"login"}}, // not Globex's
		{"FAILED PASSWORD", []string{"login"}},
		{`"for user root"`, []string{"cron", "noapp"}},
		{"10.1.2.3", []string{"accept", "login"}}, // substring: 10.1.2.30 too
		{"sshd", []string{"accept", "login"}},     // matches the program name
		{"message:sshd", nil},
		{"root -cron", []string{"noapp"}},                                // -cron matches the program name CRON
		{"-sshd", []string{"cron", "disk", "noapp", "percent", "under"}}, // noapp has no program and still matches
		{"program:sshd", []string{"accept", "login"}},
		{"program:SSH*", []string{"accept", "login"}},
		{"program:my_app", []string{"under"}}, // _ is literal, not a wildcard: my-app doesn't match
		{"program:ssh", nil},                  // program is exact
		{"host:web-01", []string{"accept", "login", "percent", "under"}},
		{"host:DB-*", []string{"cron", "disk", "noapp"}},
		{"-host:web-01", []string{"cron", "disk", "noapp"}},
		{"severity:err", []string{"disk", "percent"}},
		{"severity:warning host:db-01", []string{"disk", "noapp"}},
		{"facility:local0", []string{"percent", "under"}},
		{"100%", []string{"disk", "percent"}},
		{"100%_", []string{"percent"}}, // % and _ are literal
		{"(disk OR denied) -kernel", []string{"noapp"}},
		{"accepted OR failed OR job", []string{"accept", "login", "under"}},
		{"pam_unix(cron:session)", []string{"cron"}},
		{"nothing-matches-this", nil},
	} {
		got, err := match(c.q)
		if err != nil {
			t.Errorf("%q: %v", c.q, err)
			continue
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%q matched %v, want %v", c.q, got, c.want)
		}
	}
	if _, err := match("severity:loud"); err == nil {
		t.Error("severity:loud: no error")
	}
}

func TestScan(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	st := NewStore(f.pool)
	defer func(n int) { scanBatch = n }(scanBatch)
	from, to := f.base, f.base.Add(24*time.Minute) // the last event is at to, so left out
	for _, scanBatch = range []int{1, 5, 8, 100} {
		for account, want := range map[int64]int{f.acme: 24, f.globex: 3} {
			seen := map[int64]bool{}
			last := to
			if err := st.Scan(ctx, account, nil, from, to, func(e Event) bool {
				if seen[e.ID] || e.ReceivedAt.After(last) || e.System == "" || (e.Message == "gx") != (account == f.globex) {
					t.Errorf("batch %d: unexpected event %+v", scanBatch, e)
				}
				seen[e.ID], last = true, e.ReceivedAt
				return true
			}); err != nil {
				t.Fatal(err)
			}
			if len(seen) != want {
				t.Errorf("batch %d: %d events, want %d", scanBatch, len(seen), want)
			}
		}
		n := 0
		if err := st.Scan(ctx, f.acme, nil, from, to, func(Event) bool { n++; return n < 7 }); err != nil || n != 7 {
			t.Errorf("batch %d: didn't stop when told: %d %v", scanBatch, n, err)
		}
		if err := st.Scan(ctx, f.acme, []int64{99}, from, to, func(Event) bool { t.Error("event from another intake"); return true }); err != nil {
			t.Fatal(err)
		}
	}
}
