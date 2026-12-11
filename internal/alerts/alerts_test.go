package alerts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/testdb"
)

// hook is a fake webhook that records what it's sent.
type hook struct {
	*httptest.Server
	mu     sync.Mutex
	posts  []Payload
	status int
}

func newHook(t *testing.T) *hook {
	h := &hook{status: 200}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p Payload
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != "application/json" || json.Unmarshal(b, &p) != nil {
			t.Errorf("bad post: %s %s", r.Header.Get("Content-Type"), b)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.posts = append(h.posts, p)
		w.WriteHeader(h.status)
		if h.status != 200 {
			io.WriteString(w, "no such channel")
		}
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *hook) take() []Payload {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.posts
	h.posts = nil
	return p
}

type fixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	store   *Store
	runner  *Runner
	acct    int64
	other   int64
	systems map[string]int64
}

func setup(t *testing.T) *fixture {
	pool := testdb.New(t)
	ctx := context.Background()
	f := &fixture{t: t, pool: pool, store: NewStore(pool), runner: NewRunner(pool), systems: map[string]int64{}}
	f.runner.Logf = func(string, ...any) {}
	f.runner.PublicURL = "https://logs.example.com/"
	f.exec(`CREATE TABLE ev_all PARTITION OF syslog_events FOR VALUES FROM (MINVALUE) TO (MAXVALUE)`)
	pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`).Scan(&f.acct)
	pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('Globex') RETURNING id`).Scan(&f.other)
	for _, s := range []struct {
		acct int64
		name string
	}{{f.acct, "web-01"}, {f.acct, "db-01"}, {f.other, "gx-01"}} {
		var id int64
		pool.QueryRow(ctx, `INSERT INTO systems (account_id, name) VALUES ($1, $2) RETURNING id`, s.acct, s.name).Scan(&id)
		f.systems[s.name] = id
	}
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// event stores an event from a system, received now, or at an earlier time
// to mimic the receiver storing events late after a database outage.
func (f *fixture) event(system, program, msg string, at ...time.Time) {
	f.t.Helper()
	when := time.Now()
	if len(at) > 0 {
		when = at[0]
	}
	f.exec(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip,
		raw_header, facility, severity, syslog_version, app_name, message)
		SELECT $1, 3, account_id, 0, id, '10.0.0.1', '', 4, 6, 0, $3, $4 FROM systems WHERE id = $2`,
		when, f.systems[system], program, msg)
}

func (f *fixture) search(name, q string, group int64) int64 {
	f.t.Helper()
	var id int64
	var g any
	if group != 0 {
		g = group
	}
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO saved_searches (account_id, group_id, name, query)
		VALUES ($1, $2, $3, $4) RETURNING id`, f.acct, g, name, q).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// due makes alert id due now, as if its interval had passed.
func (f *fixture) due(id int64) { f.exec(`UPDATE alerts SET next_check_at = now() WHERE id = $1`, id) }

func (f *fixture) run() int {
	f.t.Helper()
	n, err := f.runner.RunDue(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) get(id int64) *Alert {
	f.t.Helper()
	a, err := f.store.Get(context.Background(), f.acct, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func TestAtLeast(t *testing.T) {
	f := setup(t)
	h := newHook(t)
	ctx := context.Background()
	var web int64
	f.pool.QueryRow(ctx, `INSERT INTO groups (account_id, name, include) VALUES ($1, 'Web', '{web-*}') RETURNING id`, f.acct).Scan(&web)
	f.event("web-01", "sshd", "Failed password for root (before the alert existed)")
	id, err := f.store.Create(ctx, f.acct, Settings{SearchID: f.search("SSH failures", `"failed password" -invalid`, web),
		EveryMinutes: 10, Trigger: AtLeast, Threshold: 2, Timezone: "America/Chicago", URL: h.URL})
	if err != nil {
		t.Fatal(err)
	}

	// The first check only notes where to start.
	if n := f.run(); n != 1 {
		t.Fatalf("first run checked %d", n)
	}
	a := f.get(id)
	if a.LastEventID == nil || time.Until(a.NextCheckAt) < 9*time.Minute || len(h.take()) != 0 {
		t.Fatalf("first check: %+v", a)
	}
	if n := f.run(); n != 0 {
		t.Fatalf("checked %d alerts before they were due", n)
	}

	// One match isn't enough; it's not carried over either.
	f.event("web-01", "sshd", "Failed password for root from 10.9.9.9")
	f.event("db-01", "sshd", "Failed password for root (not in the group)")
	f.event("gx-01", "sshd", "Failed password for root (another account)")
	f.event("web-01", "sshd", "Failed password for invalid user bob (excluded)")
	f.due(id)
	f.run()
	if p := h.take(); len(p) != 0 {
		t.Fatalf("fired below the threshold: %+v", p)
	}

	// Two new matches fire, with the matching events, oldest first.
	f.event("web-01", "sshd", "Failed password for alice from 10.1.1.1")
	f.event("web-01", "sshd", "Failed password for <b>carol</b> from 10.1.1.2")
	f.due(id)
	f.run()
	p := h.take()
	if len(p) != 1 {
		t.Fatalf("want 1 post, got %d", len(p))
	}
	got := p[0]
	if got.Count != 2 || len(got.Events) != 2 || got.More != 0 || got.Test ||
		!strings.Contains(got.Events[0].Message, "alice") || !strings.Contains(got.Events[1].Message, "carol") ||
		got.Events[0].System != "web-01" || got.Events[0].Program != "sshd" || got.Events[0].Severity != "info" {
		t.Errorf("payload: %+v", got)
	}
	if got.Alert.Search != "SSH failures" || got.Alert.Group != "Web" || got.Alert.Every != "10 minutes" || got.Alert.Trigger != "at least 2 new matches" {
		t.Errorf("alert info: %+v", got.Alert)
	}
	if !strings.HasSuffix(got.Events[0].ReceivedAt, "-06:00") || !strings.HasSuffix(got.From, "-06:00") {
		t.Errorf("times not in the alert's timezone: %s, %s", got.Events[0].ReceivedAt, got.From)
	}
	if got.URL != "https://logs.example.com/logs?group=Web&q=%22failed+password%22+-invalid" {
		t.Errorf("url: %s", got.URL)
	}
	for _, want := range []string{"*SSH failures* in Web: 2 new matches since ", " web-01 sshd: Failed password for alice",
		"&lt;b&gt;carol&lt;/b&gt;", "```", got.URL} {
		if !strings.Contains(got.Text, want) {
			t.Errorf("text lacks %q:\n%s", want, got.Text)
		}
	}
	if a := f.get(id); a.LastSentAt == nil || a.LastError != "" {
		t.Errorf("not recorded as sent: %+v", a)
	}

	// The same events don't fire again.
	f.due(id)
	f.run()
	if p := h.take(); len(p) != 0 {
		t.Errorf("fired again for the same events")
	}

	// An event stored late, with an earlier arrival time (the receiver
	// catching up after a database outage), still counts.
	f.event("web-01", "sshd", "Failed password for dave (stored late)", time.Now().Add(-20*time.Minute))
	f.event("web-01", "sshd", "Failed password for erin")
	f.due(id)
	f.run()
	if p := h.take(); len(p) != 1 || p[0].Count != 2 {
		t.Errorf("late event not counted: %+v", p)
	}
}

func TestNoMatchesAndFailures(t *testing.T) {
	f := setup(t)
	h := newHook(t)
	ctx := context.Background()
	id, err := f.store.Create(ctx, f.acct, Settings{SearchID: f.search("Backups", "program:backup", 0),
		EveryMinutes: 60, Trigger: None, Timezone: "UTC", URL: h.URL, HideMessages: true})
	if err != nil {
		t.Fatal(err)
	}
	f.run() // starting point

	// Matches: quiet.
	f.event("db-01", "backup", "nightly backup done")
	f.due(id)
	f.run()
	if p := h.take(); len(p) != 0 {
		t.Fatalf("fired despite a match")
	}

	// No matches: fires, with no events since messages are hidden.
	f.event("db-01", "cron", "something else")
	f.due(id)
	f.run()
	p := h.take()
	if len(p) != 1 || p[0].Count != 0 || len(p[0].Events) != 0 || !strings.Contains(p[0].Text, "*Backups* in All Systems: no new matches since") {
		t.Fatalf("no-match post: %+v", p)
	}

	// Still quiet: no repeat until matches come back.
	f.due(id)
	f.run()
	if p := h.take(); len(p) != 0 || !f.get(id).QuietSent {
		t.Fatalf("repeated during the same quiet spell: %+v", p)
	}
	f.event("db-01", "backup", "nightly backup done")
	f.due(id)
	f.run()
	if p := h.take(); len(p) != 0 || f.get(id).QuietSent {
		t.Fatalf("matches returning should post nothing and end the quiet spell: %+v", p)
	}

	// A failing webhook at the next quiet spell: recorded, and tried again
	// (the spell isn't marked as posted).
	h.status = 500
	f.due(id)
	f.run()
	a := f.get(id)
	if a.Failures != 1 || !strings.Contains(a.LastError, "500 Internal Server Error: no such channel") {
		t.Errorf("failure not recorded: %+v", a)
	}
	before := *a.LastEventID
	f.due(id)
	f.run()
	if a := f.get(id); a.Failures != 2 || *a.LastEventID != before {
		t.Errorf("cursor moved after a failure: %+v", a)
	}
	h.take()
	h.status = 200
	f.due(id)
	f.run()
	if a := f.get(id); a.Failures != 0 || a.LastError != "" || len(h.take()) != 1 {
		t.Errorf("success didn't clear the failure: %+v", a)
	}

	// An unreachable webhook, at a fresh quiet spell.
	f.event("db-01", "backup", "nightly backup done")
	f.due(id)
	f.run()
	f.exec(`UPDATE alerts SET url = 'http://127.0.0.1:1/' WHERE id = $1`, id)
	f.due(id)
	f.run()
	if a := f.get(id); !strings.Contains(a.LastError, "couldn't reach the webhook") {
		t.Errorf("unreachable: %q", a.LastError)
	}
}

func TestDeactivateAndTest(t *testing.T) {
	f := setup(t)
	h := newHook(t)
	ctx := context.Background()
	f.event("web-01", "nginx", "GET /boom 500")
	id, _ := f.store.Create(ctx, f.acct, Settings{SearchID: f.search("5xx", `" 500"`, 0),
		EveryMinutes: 1, Trigger: AtLeast, Threshold: 1, Timezone: "UTC", URL: h.URL})
	f.run()

	// Send Test: recent matches, marked as a test, without moving the cursor.
	a := f.get(id)
	if res, err := f.runner.Test(ctx, a); err != nil || res.Err != "" || res.Status != "200 OK" || res.Posts != 1 ||
		res.ContentType != "application/json" || !strings.Contains(res.Request, `"test":true`) {
		t.Fatalf("test: %+v, %v", res, err)
	}
	p := h.take()
	if len(p) != 1 || !p[0].Test || p[0].Count != 1 || !strings.HasPrefix(p[0].Text, "[Test] *5xx*") {
		t.Fatalf("test post: %+v", p)
	}
	if b := f.get(id); *b.LastEventID != *a.LastEventID {
		t.Error("test moved the cursor")
	}

	// Deactivated: not checked. Reactivated: starts afresh, without
	// reporting what happened while it was off.
	f.store.SetActive(ctx, f.acct, id, false)
	f.event("web-01", "nginx", "GET /while-off 500")
	f.due(id)
	if n := f.run(); n != 0 {
		t.Fatal("checked a deactivated alert")
	}
	f.store.SetActive(ctx, f.acct, id, true)
	f.run()
	f.due(id)
	f.run()
	if p := h.take(); len(p) != 0 {
		t.Errorf("reported events from while it was off: %+v", p)
	}

	// Deleting the saved search deletes its alerts.
	f.exec(`DELETE FROM saved_searches WHERE id = (SELECT search_id FROM alerts WHERE id = $1)`, id)
	if _, err := f.store.Get(ctx, f.acct, id); err != ErrNotFound {
		t.Errorf("alert outlived its search: %v", err)
	}
}

func TestValidation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	s := f.search("x", "x", 0)
	var otherSearch int64
	f.pool.QueryRow(ctx, `INSERT INTO saved_searches (account_id, name, query) VALUES ($1, 'theirs', 'x') RETURNING id`, f.other).Scan(&otherSearch)
	ok := Settings{SearchID: s, EveryMinutes: 10, Trigger: AtLeast, Threshold: 1, Timezone: "UTC", URL: "https://hooks.slack.com/services/T/B/x"}
	if _, err := f.store.Create(ctx, f.acct, ok); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*Settings){
		"frequency":       func(s *Settings) { s.EveryMinutes = 5 },
		"trigger":         func(s *Settings) { s.Trigger = "sometimes" },
		"threshold":       func(s *Settings) { s.Threshold = 0 },
		"timezone":        func(s *Settings) { s.Timezone = "Mars/Olympus" },
		"local timezone":  func(s *Settings) { s.Timezone = "Local" },
		"url scheme":      func(s *Settings) { s.URL = "ftp://example.com/" },
		"url relative":    func(s *Settings) { s.URL = "/hook" },
		"another account": func(s *Settings) { s.SearchID = otherSearch },
		"no search":       func(s *Settings) { s.SearchID = 0 },
	} {
		set := ok
		mod(&set)
		_, err := f.store.Create(ctx, f.acct, set)
		if _, isInvalid := err.(*InvalidError); !isInvalid {
			t.Errorf("%s: got %v", name, err)
		}
	}
	// Another account can't see, change or delete it.
	list, _ := f.store.List(ctx, f.acct, 0)
	id := list[0].ID
	if !list[0].Slack() || list[0].Where() != "All Systems" || EveryText(1440) != "every day" {
		t.Errorf("helpers: %+v", list[0])
	}
	if _, err := f.store.Get(ctx, f.other, id); err != ErrNotFound {
		t.Errorf("Get: %v", err)
	}
	if err := f.store.Update(ctx, f.other, id, ok); err != ErrNotFound {
		t.Errorf("Update: %v", err)
	}
	if err := f.store.SetActive(ctx, f.other, id, false); err != ErrNotFound {
		t.Errorf("SetActive: %v", err)
	}
	if err := f.store.Delete(ctx, f.other, id); err != ErrNotFound {
		t.Errorf("Delete: %v", err)
	}
}
