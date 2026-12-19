package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/db"
	"cairn/internal/migrations"
	"cairn/internal/testdb"
)

// seed puts at least one row in every settings table, plus some logs.
func seed(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO accounts (name) VALUES ('Acme'), ('Globex');
		INSERT INTO logins (account_id, email, password, name, prefs)
		  SELECT id, 'joe@acme.com', '$2a$10$abcdefghijklmnopqrstuv', 'Joe "J" O''Neil', '{"wrap": true}' FROM accounts WHERE name = 'Acme';
		INSERT INTO groups (account_id, name, include) SELECT id, 'Web', '{web-*,cache-??}' FROM accounts WHERE name = 'Acme';
		INSERT INTO systems (account_id, name, last_seen_at) SELECT id, 'web-01', '2026-12-01 10:00:00+00' FROM accounts WHERE name = 'Acme';
		INSERT INTO systems (account_id, name) SELECT id, 'gx-01' FROM accounts WHERE name = 'Globex';
		INSERT INTO system_ip (system_id, ip) SELECT id, '10.0.0.5' FROM systems WHERE name = 'web-01';
		INSERT INTO group_system (account_id, group_id, system_id) SELECT g.account_id, g.id, s.id FROM groups g, systems s WHERE s.name = 'web-01';
		INSERT INTO intakes (account_id, group_id, name, protocol, port, keep_months)
		  SELECT a.id, g.id, 'Main', 'udp', 15514, 3 FROM accounts a JOIN groups g ON g.account_id = a.id;
		INSERT INTO log_filters (account_id, position, pattern, all_intakes) SELECT account_id, 1, 'CRON[', false FROM intakes;
		INSERT INTO log_filter_intakes (account_id, filter_id, intake_id) SELECT i.account_id, f.id, i.id FROM intakes i, log_filters f;
		INSERT INTO saved_searches (account_id, name, query, group_id)
		  SELECT a.id, 'SSH', 'sshd "Accepted"', g.id FROM accounts a JOIN groups g ON g.account_id = a.id;
		INSERT INTO alerts (account_id, search_id, url, every_minutes, trigger, threshold, headers, last_event_id)
		  SELECT account_id, id, 'https://hooks.example.com/x?token=secret', 10, 'at_least', 1, 'Authorization: Bearer abc', 500 FROM saved_searches;
		INSERT INTO log_backup_configs (account_id, endpoint, bucket, access_key_id, secret_access_key, first_day)
		  SELECT id, 'https://x.r2.cloudflarestorage.com', 'logs', 'k', 's', '2026-12-01' FROM accounts WHERE name = 'Acme';
		INSERT INTO log_backup_days (account_id, day, object, events, bytes, uploaded_at)
		  SELECT account_id, '2026-12-01', 'cairn/logs/2026/12/2026-12-01.log.gz', 10, 100, now() FROM log_backup_configs;
		INSERT INTO watched_searches (login_id, account_id, search_id, seen_upto, dismissed_upto)
		  SELECT l.id, s.account_id, s.id, 450, 400 FROM logins l JOIN saved_searches s ON s.account_id = l.account_id;
		SELECT setval('syslog_events_id_seq', 500);`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	seed(t, pool)
	f, err := Export(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := f.Rows()
	for _, tbl := range Tables {
		if rows[tbl] == 0 {
			t.Errorf("seed left %s empty; the round trip wouldn't test it", tbl)
		}
	}
	if f.LastEventID != 500 || f.Schema == 0 {
		t.Errorf("last event %d, schema %d", f.LastEventID, f.Schema)
	}
	data, err := Encode(f)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := Export(ctx, pool); !sameTables(again, f) {
		t.Error("exporting twice gave different tables")
	}

	// Into a fresh database.
	pool = testdb.New(t)
	g, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, pool, g); err != nil {
		t.Fatal(err)
	}
	back, err := Export(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !sameTables(back, f) {
		for _, tbl := range Tables {
			if !bytes.Equal(back.Tables[tbl], f.Tables[tbl]) {
				t.Errorf("%s:\n before %s\n after  %s", tbl, f.Tables[tbl], back.Tables[tbl])
			}
		}
	}

	// New rows carry on numbering; new log events come after the alert's place.
	var maxAccount, newAccount, nextEvent int64
	pool.QueryRow(ctx, `SELECT max(id) FROM accounts`).Scan(&maxAccount)
	pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('New') RETURNING id`).Scan(&newAccount)
	pool.QueryRow(ctx, `SELECT nextval('syslog_events_id_seq')`).Scan(&nextEvent)
	if newAccount <= maxAccount || nextEvent <= 500 {
		t.Errorf("new account id %d (max was %d), next event id %d", newAccount, maxAccount, nextEvent)
	}

	// Not into a database with settings.
	if err := Restore(ctx, pool, g); !errors.Is(err, ErrNotEmpty) || !strings.Contains(err.Error(), "accounts") {
		t.Errorf("restore over settings: %v", err)
	}
	// Not with tables it would have to leave out.
	pool = testdb.New(t)
	g.Tables["mystery"] = json.RawMessage(`[]`)
	if err := Restore(ctx, pool, g); err == nil || !strings.Contains(err.Error(), "(mystery)") {
		t.Errorf("restore with an unknown table: %v", err)
	}
	delete(g.Tables, "mystery")
	// Not across schema versions.
	g.Schema--
	if err := Restore(ctx, pool, g); err == nil || !strings.Contains(err.Error(), "migrate up-to") {
		t.Errorf("restore at another version: %v", err)
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM accounts`).Scan(&n)
	if n != 0 {
		t.Errorf("failed restore left %d accounts", n)
	}
}

// A backup from before log filters moved to the account (schema 2) restores
// into that schema, and migrating up converts its filters.
func TestRestoreOldFilters(t *testing.T) {
	ctx := context.Background()
	atVersion2 := func() *pgxpool.Pool {
		pool := testdb.New(t)
		sqlDB := db.SQL(pool)
		defer sqlDB.Close()
		for {
			v, err := SchemaVersion(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			if v == 2 {
				return pool
			}
			if err := migrations.Down(ctx, sqlDB); err != nil {
				t.Fatal(err)
			}
		}
	}
	pool := atVersion2()
	if _, err := pool.Exec(ctx, `
		INSERT INTO accounts (name) VALUES ('Acme'), ('Globex');
		INSERT INTO intakes (account_id, name, protocol, port, keep_months)
		  SELECT a.id, v.name, 'udp', v.port, 3 FROM accounts a
		  JOIN (VALUES ('Acme', 'one', 15514), ('Acme', 'two', 15515), ('Globex', 'gx', 15516)) v(account, name, port) ON v.account = a.name;
		INSERT INTO intake_filters (account_id, intake_id, position, pattern, is_regex, description, active)
		  SELECT i.account_id, i.id, v.position, v.pattern, v.is_regex, v.description, v.active FROM intakes i
		  JOIN (VALUES ('one', 0, 'noise', false, '', true), ('two', 0, 'noise', false, 'chatter', true), ('gx', 0, 'noise', false, '', true),
		               ('one', 1, 'a*b? c:\d', false, '', true), ('one', 2, '^\S+ CRON.*?', true, '', true), ('two', 1, 'off', false, '', false))
		       v(intake, position, pattern, is_regex, description, active) ON v.intake = i.name`); err != nil {
		t.Fatal(err)
	}
	f, err := Export(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	pool = atVersion2()
	if err := Restore(ctx, pool, f); err != nil {
		t.Fatal(err)
	}
	sqlDB := db.SQL(pool)
	defer sqlDB.Close()
	if err := migrations.Up(ctx, sqlDB, io.Discard); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := pool.QueryRow(ctx, `SELECT string_agg(l, E'\n' ORDER BY l) FROM (
		SELECT concat_ws('|', a.name, f.pattern, f.is_regex, f.description, f.active, f.all_intakes,
		       (SELECT string_agg(i.name, ',' ORDER BY i.name) FROM log_filter_intakes x JOIN intakes i ON i.id = x.intake_id WHERE x.filter_id = f.id)) COLLATE "C" AS l
		  FROM log_filters f JOIN accounts a ON a.id = f.account_id) s`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		`Acme|^\S+ CRON.*?|t||t|f|one`,
		`Acme|a\*b\? c:\\d|f||t|f|one`,
		`Acme|noise|f|chatter|t|f|one,two`,
		`Acme|off|f||f|f|two`,
		`Globex|noise|f||t|f|gx`,
	}, "\n")
	if got != want {
		t.Errorf("converted filters:\n%s\nwant:\n%s", got, want)
	}
}

func sameTables(a, b *File) bool {
	for _, t := range Tables {
		if !bytes.Equal(a.Tables[t], b.Tables[t]) {
			return false
		}
	}
	return true
}

func TestDecodeRejects(t *testing.T) {
	for name, data := range map[string][]byte{
		"not gzip":     []byte("hello"),
		"not json":     gz(t, "hello"),
		"wrong format": gz(t, `{"format": "something-else", "tables": {}}`),
		"no accounts":  gz(t, `{"format": "`+Format+`", "tables": {"logins": []}}`),
	} {
		if _, err := Decode(data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func gz(t *testing.T, s string) []byte {
	f := &File{}
	if err := json.Unmarshal([]byte(s), f); err != nil {
		// Not JSON: gzip the raw text.
		var b bytes.Buffer
		w := newGzip(&b)
		w.Write([]byte(s))
		w.Close()
		return b.Bytes()
	}
	data, err := Encode(f)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// memBucket is a Bucket in memory.
type memBucket struct {
	mu   sync.Mutex
	objs map[string][]byte
	fail error
	puts int
}

func (b *memBucket) Put(_ context.Context, name string, data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.puts++
	if b.fail != nil {
		return b.fail
	}
	if b.objs == nil {
		b.objs = map[string][]byte{}
	}
	b.objs[name] = data
	return nil
}

func (b *memBucket) Get(_ context.Context, name string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.objs[name]
	if !ok {
		return nil, errors.New("no such object")
	}
	return d, nil
}

func (b *memBucket) List(_ context.Context, prefix string) ([]Object, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Object
	for n, d := range b.objs {
		if strings.HasPrefix(n, prefix) {
			out = append(out, Object{Name: n, Size: int64(len(d))})
		}
	}
	sortObjects(out)
	return out, nil
}

func TestRunner(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	seed(t, pool)
	b := &memBucket{}
	r := NewRunner(pool, b, "cairn/settings/", time.Hour)

	name, err := r.Step(ctx)
	if err != nil || !strings.HasPrefix(name, "cairn/settings/cairn-settings-") || !strings.HasSuffix(name, "Z.json.gz") {
		t.Fatalf("first step: %q %v", name, err)
	}
	if f, err := Decode(b.objs[name]); err != nil || len(f.Tables) != len(Tables) {
		t.Fatalf("uploaded file: %v", err)
	}
	if latest, _ := Latest(ctx, b, "cairn/settings/"); latest != name {
		t.Errorf("latest %q", latest)
	}
	st, _ := GetStatus(ctx, pool)
	if st.LastObject != name || st.LastSize != int64(len(b.objs[name])) || st.LastSuccess == nil || st.LastError != "" {
		t.Errorf("status after success: %+v", st)
	}

	// Not due again until the interval has passed, however many webapps ask.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); NewRunner(pool, b, "cairn/settings/", time.Hour).Step(ctx) }()
	}
	wg.Wait()
	if b.puts != 1 {
		t.Fatalf("%d uploads, want 1", b.puts)
	}

	// An hour later: due, and five webapps asking at once upload once.
	pool.Exec(ctx, `UPDATE backup_status SET last_success_at = last_success_at - interval '61 minutes', last_attempt_at = last_attempt_at - interval '61 minutes'`)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); NewRunner(pool, b, "cairn/settings/", time.Hour).Step(ctx) }()
	}
	wg.Wait()
	if b.puts != 2 {
		t.Fatalf("%d uploads, want 2", b.puts)
	}

	// A failure is recorded and retried after five minutes, not an hour.
	pool.Exec(ctx, `UPDATE backup_status SET last_success_at = last_success_at - interval '61 minutes', last_attempt_at = last_attempt_at - interval '61 minutes'`)
	before, _ := GetStatus(ctx, pool)
	b.fail = errors.New("403 Forbidden")
	if _, err := r.Step(ctx); err == nil || !strings.Contains(err.Error(), "403 Forbidden") {
		t.Fatalf("failing step: %v", err)
	}
	st, _ = GetStatus(ctx, pool)
	if !strings.Contains(st.LastError, "403 Forbidden") || st.LastErrorAt == nil || st.LastObject != before.LastObject {
		t.Errorf("status after failure: %+v", st)
	}
	b.fail = nil
	if n, _ := r.Step(ctx); n != "" {
		t.Error("retried at once")
	}
	pool.Exec(ctx, `UPDATE backup_status SET last_attempt_at = last_attempt_at - interval '6 minutes'`)
	if n, err := r.Step(ctx); n == "" || err != nil {
		t.Errorf("not retried after 5 minutes: %v", err)
	}
	if st, _ = GetStatus(ctx, pool); st.LastError != "" {
		t.Errorf("success didn't clear the error: %+v", st)
	}
}

// A backup from before a table existed restores, leaving that table empty.
func TestRestoreOlderFile(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	seed(t, pool)
	f, err := Export(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	delete(f.Tables, "log_backup_configs")
	delete(f.Tables, "log_backup_days")
	data, _ := Encode(f)
	pool = testdb.New(t)
	g, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, pool, g); err != nil {
		t.Fatal(err)
	}
	var accounts, configs int
	pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM accounts), (SELECT count(*) FROM log_backup_configs)`).Scan(&accounts, &configs)
	if accounts != 2 || configs != 0 {
		t.Errorf("accounts %d, log backup configs %d", accounts, configs)
	}
}
