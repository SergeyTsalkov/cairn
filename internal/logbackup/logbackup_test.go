package logbackup

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/partitions"
	"cairn/internal/testdb"
)

type fixture struct {
	pool          *pgxpool.Pool
	acme, globex  int64
	intake, other int64
	web, gx       int64
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	pool := testdb.New(t)
	f := &fixture{pool: pool}
	q := func(sql string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return id
	}
	f.acme = q(`INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`)
	f.globex = q(`INSERT INTO accounts (name) VALUES ('Globex') RETURNING id`)
	f.intake = q(`INSERT INTO intakes (account_id, name, protocol, port, keep_months) VALUES ($1, 'Main', 'udp', 15514, 3) RETURNING id`, f.acme)
	f.other = q(`INSERT INTO intakes (account_id, name, protocol, port, keep_months) VALUES ($1, 'Main', 'udp', 15515, 3) RETURNING id`, f.globex)
	f.web = q(`INSERT INTO systems (account_id, name) VALUES ($1, 'web-01') RETURNING id`, f.acme)
	f.gx = q(`INSERT INTO systems (account_id, name) VALUES ($1, 'gx-01') RETURNING id`, f.globex)
	now := time.Now().UTC()
	parts := partitions.NewManager(pool)
	for _, m := range []time.Time{now.AddDate(0, -1, 0), now} {
		if err := parts.Ensure(ctx, m, 3); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// event stores a log for acme's web-01 (or another account's system).
func (f *fixture) event(t *testing.T, at time.Time, app, msg string, globex bool) {
	t.Helper()
	acct, intake, sys := f.acme, f.intake, f.web
	if globex {
		acct, intake, sys = f.globex, f.other, f.gx
	}
	var appName any
	if app != "" {
		appName = app
	}
	_, err := f.pool.Exec(context.Background(), `
		INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip, facility, severity, syslog_version, app_name, message, raw_header)
		VALUES ($1, 3, $2, $3, $4, '10.0.0.1', 1, 6, 0, $5, $6, '<14>')`, at, acct, intake, sys, appName, msg)
	if err != nil {
		t.Fatal(err)
	}
}

func day(daysAgo int) time.Time {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -daysAgo)
}

func TestWriteDay(t *testing.T) {
	f := setup(t)
	d := day(3)
	f.event(t, d.Add(-time.Second), "early", "the day before", false)
	f.event(t, d.Add(15*time.Hour+4*time.Minute+5*time.Second), "sshd", "Accepted publickey for deploy", false)
	f.event(t, d.Add(10*time.Second), "", "no program\r\nsecond line", false)
	f.event(t, d.Add(time.Minute), "app", "another account", true)
	f.event(t, d.Add(24*time.Hour), "late", "the day after", false)

	var buf bytes.Buffer
	n, err := WriteDay(context.Background(), f.pool, f.acme, d, &buf)
	if err != nil {
		t.Fatal(err)
	}
	stamp := func(off time.Duration) string { return d.Add(off).Format("Jan 02 15:04:05") }
	want := stamp(10*time.Second) + ` web-01 no program\r\nsecond line` + "\n" +
		stamp(15*time.Hour+4*time.Minute+5*time.Second) + " web-01 sshd: Accepted publickey for deploy\n"
	if n != 2 || buf.String() != want {
		t.Errorf("got %d lines:\n%s\nwant:\n%s", n, buf.String(), want)
	}
}

// memPutter records uploads.
type memPutter struct {
	mu   sync.Mutex
	objs map[string][]byte
	puts int
	fail error
}

func (m *memPutter) PutStream(_ context.Context, name string, r io.Reader, size int64, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.puts++
	if m.fail != nil {
		return m.fail
	}
	data, err := io.ReadAll(r)
	if err != nil || int64(len(data)) != size {
		return errors.New("short read")
	}
	m.objs[name] = data
	return nil
}

func (m *memPutter) text(t *testing.T, name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	zr, err := gzip.NewReader(bytes.NewReader(m.objs[name]))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	b, _ := io.ReadAll(zr)
	return string(b)
}

func newWorker(f *fixture, m *memPutter) *Worker {
	w := NewWorker(f.pool)
	w.open = func(Config) (putter, error) { return m, nil }
	return w
}

func TestWorker(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.event(t, day(4).Add(time.Hour), "a", "four days ago", false)
	f.event(t, day(2).Add(time.Hour), "a", "two days ago", false)
	f.event(t, day(0).Add(time.Minute), "a", "today", false)
	f.event(t, day(2).Add(time.Hour), "g", "globex", true)

	s := NewStore(f.pool)
	c := Config{AccountID: f.acme, Endpoint: "https://x.r2.cloudflarestorage.com", Bucket: "logs", AccessKeyID: "k", SecretAccessKey: "s", Prefix: "acme"}
	if err := c.Check(); err != nil || c.Prefix != "acme/" || c.Region != "auto" {
		t.Fatalf("check: %v %+v", err, c)
	}
	if err := s.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	cfg, _ := s.Get(ctx, f.acme)
	if !cfg.FirstDay.Equal(day(0)) || !cfg.Active {
		t.Fatalf("new config starts %v, active %v", cfg.FirstDay, cfg.Active)
	}

	m := &memPutter{objs: map[string][]byte{}}
	w := newWorker(f, m)
	if n, err := w.Step(ctx); n != 0 || err != nil {
		t.Fatalf("today isn't due yet: %d %v", n, err)
	}

	// Back up the days already stored.
	oldest, err := s.Backfill(ctx, f.acme)
	if err != nil || !oldest.Equal(day(4)) {
		t.Fatalf("backfill from %v: %v", oldest, err)
	}
	pending, _ := s.Pending(ctx, mustGet(t, s, f.acme))
	// Days 4..1 are due, or 4..2 in the first two hours after midnight UTC.
	lastDue := time.Now().UTC().Add(-Delay).Truncate(24*time.Hour).AddDate(0, 0, -1)
	wantDays := int(lastDue.Sub(day(4)).Hours()/24) + 1
	if pending != wantDays {
		t.Errorf("pending %d, want %d", pending, wantDays)
	}
	if n, err := w.Step(ctx); n != wantDays || err != nil {
		t.Fatalf("step handled %d days, want %d: %v", n, wantDays, err)
	}
	four, two := ObjectName("acme/", day(4)), ObjectName("acme/", day(2))
	if !strings.HasSuffix(four, day(4).Format("2006/01/2006-01-02")+".log.gz") {
		t.Errorf("object name %s", four)
	}
	if len(m.objs) != 2 || !strings.HasSuffix(m.text(t, four), "web-01 a: four days ago\n") || !strings.Contains(m.text(t, two), "two days ago") ||
		strings.Contains(m.text(t, two), "globex") {
		t.Errorf("uploads: %v", keys(m.objs))
	}
	days, _ := s.Days(ctx, f.acme, 30)
	if len(days) != wantDays || days[len(days)-1].Object != four || days[len(days)-1].Events != 1 || days[len(days)-1].UploadedAt == nil {
		t.Errorf("days: %+v", days)
	}
	for _, d := range days {
		if d.Day.Equal(day(3)) && (d.Object != "" || d.Events != 0 || d.UploadedAt == nil) {
			t.Errorf("a day without logs: %+v", d)
		}
	}
	if n, _ := w.Step(ctx); n != 0 {
		t.Errorf("uploaded again: %d", n)
	}
	if p, _ := s.Pending(ctx, mustGet(t, s, f.acme)); p != 0 {
		t.Errorf("pending after upload: %d", p)
	}
}

func TestWorkerFailures(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.event(t, day(3).Add(time.Hour), "a", "three days ago", false)
	s := NewStore(f.pool)
	s.Save(ctx, Config{AccountID: f.acme, Endpoint: "https://x", Bucket: "logs", AccessKeyID: "k", SecretAccessKey: "s"})
	s.Backfill(ctx, f.acme)

	m := &memPutter{objs: map[string][]byte{}, fail: errors.New("Access Denied")}
	w := newWorker(f, m)
	if n, _ := w.Step(ctx); n != 1 {
		t.Fatalf("step %d", n)
	}
	days, _ := s.Days(ctx, f.acme, 30)
	if len(days) != 1 || !strings.Contains(days[0].Error, "Access Denied") || days[0].UploadedAt != nil || days[0].Attempts != 1 {
		t.Fatalf("after failure: %+v", days)
	}
	// Held back for 5 minutes; the next days wait too.
	m.fail = nil
	if n, _ := w.Step(ctx); n != 0 {
		t.Error("retried at once")
	}
	f.pool.Exec(ctx, `UPDATE log_backup_days SET attempted_at = attempted_at - interval '6 minutes'`)

	// Several webapps at once: each day is uploaded once.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); newWorker(f, m).Step(ctx) }()
	}
	wg.Wait()
	days, _ = s.Days(ctx, f.acme, 30)
	uploaded := 0
	for _, d := range days {
		if d.UploadedAt != nil {
			uploaded++
		}
		if d.Error != "" {
			t.Errorf("error kept after success: %+v", d)
		}
	}
	if m.puts != 2 || uploaded != len(days) || len(m.objs) != 1 {
		t.Errorf("%d puts, %d of %d days uploaded, %d objects", m.puts, uploaded, len(days), len(m.objs))
	}

	// Paused: nothing uploads.
	f.pool.Exec(ctx, `DELETE FROM log_backup_days`)
	s.SetActive(ctx, f.acme, false)
	if n, _ := newWorker(f, m).Step(ctx); n != 0 {
		t.Error("uploaded while paused")
	}
}

func TestSave(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	s := NewStore(f.pool)
	c := Config{AccountID: f.acme, Endpoint: "https://x.example", Bucket: "logs", AccessKeyID: "k", Prefix: "p/"}
	if err := s.Save(ctx, c); err == nil || !strings.Contains(err.Error(), "secret") {
		t.Errorf("first save without a secret: %v", err)
	}
	c.SecretAccessKey = "s1"
	s.Save(ctx, c)
	f.pool.Exec(ctx, `UPDATE log_backup_configs SET first_day = first_day - 10`)
	f.pool.Exec(ctx, `INSERT INTO log_backup_days (account_id, day, uploaded_at) VALUES ($1, current_date - 5, now())`, f.acme)

	// A new key, same place: history kept, secret kept when blank.
	c.AccessKeyID, c.SecretAccessKey = "k2", ""
	if err := s.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	got := mustGet(t, s, f.acme)
	days, _ := s.Days(ctx, f.acme, 10)
	if got.AccessKeyID != "k2" || got.SecretAccessKey != "s1" || got.FirstDay.Equal(day(0)) || len(days) != 1 {
		t.Errorf("same destination: %+v, %d days", got, len(days))
	}
	// Somewhere new: from today, history cleared.
	c.Bucket = "other"
	s.Save(ctx, c)
	got = mustGet(t, s, f.acme)
	days, _ = s.Days(ctx, f.acme, 10)
	if !got.FirstDay.Equal(day(0)) || len(days) != 0 {
		t.Errorf("new destination: %+v, %d days", got, len(days))
	}
	if err := s.Remove(ctx, f.acme); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, f.acme); got != nil {
		t.Error("not removed")
	}
}

func TestCheck(t *testing.T) {
	good := Config{Endpoint: " https://abc.r2.cloudflarestorage.com/ ", Bucket: "my-logs", AccessKeyID: "k", Prefix: "/x/y"}
	if err := good.Check(); err != nil || good.Endpoint != "https://abc.r2.cloudflarestorage.com" || good.Prefix != "x/y/" {
		t.Errorf("good: %v %+v", err, good)
	}
	for name, c := range map[string]Config{
		"no endpoint":   {Bucket: "logs", AccessKeyID: "k"},
		"endpoint path": {Endpoint: "https://x.example/logs", Bucket: "logs", AccessKeyID: "k"},
		"not a url":     {Endpoint: "x.example", Bucket: "logs", AccessKeyID: "k"},
		"bucket":        {Endpoint: "https://x.example", Bucket: "Logs!", AccessKeyID: "k"},
		"no key":        {Endpoint: "https://x.example", Bucket: "logs"},
		"key as secret": {Endpoint: "https://x.example", Bucket: "logs", AccessKeyID: "k", SecretAccessKey: " k"},
		"base64 key":    {Endpoint: "https://x.example", Bucket: "logs", AccessKeyID: "ab/cd+ef="},
		"empty folder":  {Endpoint: "https://x.example", Bucket: "logs", AccessKeyID: "k", Prefix: "a//b"},
		"ftp":           {Endpoint: "ftp://x.example", Bucket: "logs", AccessKeyID: "k"},
	} {
		if err := c.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func mustGet(t *testing.T, s *Store, id int64) *Config {
	t.Helper()
	c, err := s.Get(context.Background(), id)
	if err != nil || c == nil {
		t.Fatalf("get: %v", err)
	}
	return c
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
