package tail

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"cairn/internal/receiver"
	"cairn/internal/testdb"
)

// TestEndToEnd sends files through the real receiver into the database:
// every line arrives exactly once, through rotation, truncation, new
// folders and a restart.
func TestEndToEnd(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	var account int64
	pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`).Scan(&account)
	if _, err := pool.Exec(ctx, `INSERT INTO intakes (account_id, name, protocol, port, auto_add, keep_months)
		VALUES ($1, 'files', 'tcp', $2, true, 3)`, account, port); err != nil {
		t.Fatal(err)
	}
	rctx, stopReceiver := context.WithCancel(ctx)
	defer stopReceiver()
	r := receiver.New(pool, receiver.Options{Bind: "127.0.0.1", Location: time.UTC, FlushInterval: 50 * time.Millisecond})
	if err := r.Start(rctx); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	cfg, err := Parse([]byte(fmt.Sprintf(`hostname = "e2e-host"
[destination]
host = "127.0.0.1"
port = %d
protocol = "tcp"
[[files]]
path = "logs"
`, port)), "test", dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.interval = 20 * time.Millisecond
	logs := filepath.Join(dir, "logs")
	os.MkdirAll(logs, 0o755)
	appendTo := func(name, s string) {
		f, err := os.OpenFile(filepath.Join(logs, name), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(s)
		f.Close()
	}
	var want []string
	lines := func(name, tag, prefix string, n int) {
		s := ""
		for i := range n {
			line := fmt.Sprintf("%s %d é", prefix, i)
			s += line + "\n"
			want = append(want, tag+": "+line)
		}
		appendTo(name, s)
	}
	run := func() (stop func()) {
		tl, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		tl.drainFor = 100 * time.Millisecond
		c, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { tl.Run(c); close(done) }()
		return func() { cancel(); <-done }
	}
	settle := func() { time.Sleep(200 * time.Millisecond) }

	appendTo("app.log", "from before the first start\n")
	appendTo("db.log", "")
	stop := run()
	settle()
	lines("app.log", "app.log", "first", 300)
	lines("db.log", "db.log", "db", 50)
	settle()

	// Rotation by renaming, with the program still writing to the old file.
	old, _ := os.OpenFile(filepath.Join(logs, "app.log"), os.O_WRONLY|os.O_APPEND, 0)
	os.Rename(filepath.Join(logs, "app.log"), filepath.Join(logs, "app.log.1"))
	for i := range 20 {
		old.WriteString(fmt.Sprintf("old file %d\n", i))
		want = append(want, fmt.Sprintf("app.log: old file %d", i))
	}
	old.Close()
	lines("app.log", "app.log", "new file", 100)
	settle()

	// copytruncate.
	os.Truncate(filepath.Join(logs, "db.log"), 0)
	lines("db.log", "db.log", "after truncate", 30)
	// A subfolder created later.
	os.MkdirAll(filepath.Join(logs, "worker"), 0o755)
	lines("worker/jobs.log", "jobs.log", "job", 40)
	settle()

	// Stopped, then restarted: nothing written meanwhile is lost.
	stop()
	lines("app.log", "app.log", "while stopped", 25)
	lines("created-while-stopped.log", "created-while-stopped.log", "fresh", 5)
	stop = run()
	lines("app.log", "app.log", "after restart", 25)
	settle()
	stop()

	var got []string
	deadline := time.Now().Add(5 * time.Second)
	for {
		got = got[:0]
		rows, err := pool.Query(ctx, `SELECT app_name || ': ' || message FROM syslog_events
			WHERE hostname = 'e2e-host' AND facility = 1 AND severity = 6 AND syslog_version = 1 AND event_time IS NOT NULL`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			rows.Scan(&s)
			got = append(got, s)
		}
		rows.Close()
		if len(got) >= len(want) || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		missing, extra := diff(want, got), diff(got, want)
		t.Errorf("%d stored, want %d; missing %d %.5q; extra %d %.5q", len(got), len(want), len(missing), missing, len(extra), extra)
	}
	var total int
	pool.QueryRow(ctx, `SELECT count(*) FROM syslog_events`).Scan(&total)
	if total != len(want) {
		t.Errorf("%d events in all, want %d", total, len(want))
	}
}

// diff lists what's in a but not b, counting repeats.
func diff(a, b []string) []string {
	n := make(map[string]int)
	for _, s := range b {
		n[s]++
	}
	var out []string
	for _, s := range a {
		if n[s] > 0 {
			n[s]--
		} else {
			out = append(out, s)
		}
	}
	return out
}
