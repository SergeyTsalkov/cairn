package receiver

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/deletions"
	"cairn/internal/events"
	"cairn/internal/intakes"
	"cairn/internal/testdb"
)

func freePort(t *testing.T, network string) int {
	t.Helper()
	switch network {
	case "udp":
		c, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).Port
	default:
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
}

type fixture struct {
	pool             *pgxpool.Pool
	account, other   int64
	udpPort, tcpPort int
}

// setup creates an account with a "web" group, a UDP intake (auto-add into
// "web", keep 3 months) and a TCP intake (no auto-add, keep 12), plus a
// second account that must never see any of this traffic.
func setup(t *testing.T) *fixture {
	ctx := context.Background()
	f := &fixture{pool: testdb.New(t), udpPort: freePort(t, "udp"), tcpPort: freePort(t, "tcp")}
	f.pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`).Scan(&f.account)
	f.pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('Globex') RETURNING id`).Scan(&f.other)
	var group int64
	f.pool.QueryRow(ctx, `INSERT INTO groups (account_id, name) VALUES ($1, 'web') RETURNING id`, f.account).Scan(&group)
	mustExec(t, f.pool, `INSERT INTO intakes (account_id, group_id, name, protocol, port, auto_add, keep_months)
		VALUES ($1, $2, 'web-udp', 'udp', $3, true, 3)`, f.account, group, f.udpPort)
	mustExec(t, f.pool, `INSERT INTO intakes (account_id, name, protocol, port, auto_add, keep_months)
		VALUES ($1, 'db-tcp', 'tcp', $2, false, 12)`, f.account, f.tcpPort)
	// The TCP intake only accepts systems that already exist.
	mustExec(t, f.pool, `INSERT INTO systems (account_id, name) VALUES ($1, 'db-01')`, f.account)
	return f
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T, pool *pgxpool.Pool, flush time.Duration) (*Receiver, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := New(pool, Options{Bind: "127.0.0.1", Location: time.UTC, FlushInterval: flush})
	if err := r.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	return r, cancel
}

func sendUDP(t *testing.T, port int, msgs ...string) {
	t.Helper()
	c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, m := range msgs {
		c.Write([]byte(m))
	}
}

func sendTCP(t *testing.T, port int, data string) {
	t.Helper()
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	c.Write([]byte(data))
	c.Close()
}

// octet frames a message with RFC 6587 octet counting.
func octet(m string) string { return fmt.Sprintf("%d %s", len(m), m) }

func waitForRows(t *testing.T, pool *pgxpool.Pool, want int) {
	t.Helper()
	var n int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		pool.QueryRow(context.Background(), `SELECT count(*) FROM syslog_events`).Scan(&n)
		if n >= want {
			break
		}
	}
	if n != want {
		t.Fatalf("got %d stored events, want %d", n, want)
	}
}

func TestReceive(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	r, cancel := start(t, f.pool, 50*time.Millisecond)

	sendUDP(t, f.udpPort,
		"<38>Dec  1 08:00:01 WEB-01 sshd[1234]: Accepted publickey for deploy\n",
		`<165>1 2026-12-10T22:14:15.003Z web-02 app 42 ID7 [meta@32473 env="prod"] hello 5424`,
		"hello, I am not syslog",
		"<13>Dec  1 08:00:02 web-01 app: bad \xff utf8 and a \x00 NUL",
		"<13>no timestamp so no hostname",
	)
	sendTCP(t, f.tcpPort, "<13>Dec  1 08:00:03 db-01 postgres: checkpoint\n"+
		octet("<13>Dec  1 08:00:04 stranger x: unknown systems are dropped")+
		octet("<13>Dec  1 08:00:05 db-01 pg: second"))
	waitForRows(t, f.pool, 6)

	// Field-level checks on the RFC 5424 message.
	var raw, msg, host, app, procid, msgid string
	var sd []byte
	var keep, version int
	if err := f.pool.QueryRow(ctx, `SELECT coalesce(raw_full, raw_header || message), message, hostname, app_name, procid, msgid, structured_data, keep_months, syslog_version
		FROM syslog_events WHERE app_name = 'app' AND syslog_version = 1`).
		Scan(&raw, &msg, &host, &app, &procid, &msgid, &sd, &keep, &version); err != nil {
		t.Fatal(err)
	}
	if raw != `<165>1 2026-12-10T22:14:15.003Z web-02 app 42 ID7 [meta@32473 env="prod"] hello 5424` ||
		msg != "hello 5424" || host != "web-02" || procid != "42" || msgid != "ID7" || keep != 3 {
		t.Errorf("5424 row: raw=%q msg=%q host=%q procid=%q msgid=%q keep=%d", raw, msg, host, procid, msgid, keep)
	}
	var parsed map[string]map[string]string
	if json.Unmarshal(sd, &parsed); parsed["meta@32473"]["env"] != "prod" {
		t.Errorf("structured_data = %s", sd)
	}

	// Invalid UTF-8 and NUL were cleaned instead of failing the batch.
	var cleaned string
	f.pool.QueryRow(ctx, `SELECT message FROM syslog_events WHERE message LIKE 'bad%'`).Scan(&cleaned)
	if cleaned != "bad � utf8 and a  NUL" {
		t.Errorf("cleaned message = %q", cleaned)
	}

	// Systems: hostnames lowercased; no hostname falls back to the source IP;
	// new systems joined the intake's group; the unknown TCP sender was not created.
	rows, _ := f.pool.Query(ctx, `
		SELECT s.name, coalesce(g.name, ''), s.last_seen_at IS NOT NULL,
		       EXISTS (SELECT 1 FROM system_ip WHERE system_id = s.id AND ip = '127.0.0.1')
		  FROM systems s LEFT JOIN group_system gs ON gs.system_id = s.id LEFT JOIN groups g ON g.id = gs.group_id
		 WHERE s.account_id = $1 ORDER BY s.name`, f.account)
	got := map[string]string{}
	for rows.Next() {
		var name, group string
		var seen, ip bool
		rows.Scan(&name, &group, &seen, &ip)
		got[name] = group
		if !seen || !ip {
			t.Errorf("system %s: last_seen set=%v, ip recorded=%v", name, seen, ip)
		}
	}
	want := map[string]string{"127.0.0.1": "web", "db-01": "", "web-01": "web", "web-02": "web"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("systems = %v, want %v", got, want)
	}
	var tcpKeep int
	f.pool.QueryRow(ctx, `SELECT min(keep_months) FROM syslog_events WHERE hostname = 'db-01'`).Scan(&tcpKeep)
	if tcpKeep != 12 {
		t.Errorf("TCP intake events keep_months = %d, want 12", tcpKeep)
	}
	// Original messages are stored as header + message, never as a full copy,
	// including the UDP message with a trailing newline.
	var fallbacks int
	f.pool.QueryRow(ctx, `SELECT count(*) FROM syslog_events WHERE raw_full IS NOT NULL`).Scan(&fallbacks)
	if fallbacks != 0 {
		t.Errorf("%d events stored the full original instead of header + message", fallbacks)
	}
	var sshRaw string
	f.pool.QueryRow(ctx, `SELECT raw_header || message FROM syslog_events WHERE app_name = 'sshd'`).Scan(&sshRaw)
	if sshRaw != "<38>Dec  1 08:00:01 WEB-01 sshd[1234]: Accepted publickey for deploy" {
		t.Errorf("reassembled original = %q", sshRaw)
	}

	var otherAccount int
	f.pool.QueryRow(ctx, `SELECT count(*) FROM syslog_events WHERE account_id <> $1`, f.account).Scan(&otherAccount)
	if otherAccount != 0 {
		t.Errorf("%d events landed in another account", otherAccount)
	}

	cancel()
	r.Wait()
}

// Events still buffered at shutdown are written before Wait returns.
func TestShutdownFlushes(t *testing.T) {
	f := setup(t)
	r, cancel := start(t, f.pool, time.Hour) // no timed flush
	for i := 0; i < 20; i++ {
		sendUDP(t, f.udpPort, fmt.Sprintf("<13>Dec  1 08:00:00 web-01 app: message %d", i))
	}
	time.Sleep(200 * time.Millisecond) // let the datagrams arrive
	cancel()
	r.Wait()
	var n int
	f.pool.QueryRow(context.Background(), `SELECT count(*) FROM syslog_events`).Scan(&n)
	if n != 20 {
		t.Fatalf("%d events stored after shutdown, want 20", n)
	}
}

// With no intakes the receiver starts anyway and waits for one; intakes added,
// changed and removed later take effect without a restart.
func TestReload(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	mustExec(t, pool, `INSERT INTO accounts (name) VALUES ('Acme')`)
	_, stop := start(t, pool, 20*time.Millisecond)
	defer stop()
	st := intakes.NewStore(pool)

	// waitFor polls until cond holds.
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
			if cond() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	count := func(msg string) int {
		var n int
		pool.QueryRow(ctx, `SELECT count(*) FROM syslog_events WHERE message LIKE $1`, msg).Scan(&n)
		return n
	}
	dialable := func(port int) bool {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			c.Close()
		}
		return err == nil
	}

	// Added: listens within moments (the notification), no restart.
	port := freePort(t, "tcp")
	in, err := st.Create(ctx, intakes.NewIntake{AccountName: "Acme", Name: "new", Listen: fmt.Sprintf("tcp/%d", port), AutoAdd: true, KeepMonths: 3})
	if err != nil {
		t.Fatal(err)
	}
	waitFor("the new intake to listen", func() bool { return dialable(port) })
	sendTCP(t, port, "<13>Dec  1 08:00:00 web-01 app: hello\n")
	waitFor("the first event", func() bool { return count("hello") == 1 })

	// Log filters: for all intakes or this one, matched against "host
	// program: message". Another intake's filter doesn't apply.
	other, err := st.Create(ctx, intakes.NewIntake{AccountName: "Acme", Name: "other", Listen: fmt.Sprintf("tcp/%d", freePort(t, "tcp")), AutoAdd: true, KeepMonths: 3})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetFilters(ctx, in.AccountID, []intakes.Filter{
		{Pattern: "SOME*noi?e", Active: true, AllIntakes: true},
		{Pattern: `^\S+ CRON: `, Regex: true, Active: true, Intakes: []int64{in.ID}},
		{Pattern: "kept", Active: false, AllIntakes: true}, // inactive: ignored
		{Pattern: "kept", Active: true, Intakes: []int64{other.ID}},
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // let the reload happen
	sendTCP(t, port, "<13>Dec  1 08:00:01 web-01 app: some noise here\n"+
		"<13>Dec  1 08:00:02 web-01 CRON: (root) CMD (run-parts)\n"+
		"<13>Dec  1 08:00:03 web-01 cronlike: CRON: not at the start, kept\n"+
		"<13>Dec  1 08:00:04 web-01 app: after filters\n")
	waitFor("the unfiltered events", func() bool { return count("after filters") == 1 })
	if n := count("%noise%") + count("%run-parts%"); n != 0 {
		t.Errorf("%d filtered events were stored", n)
	}
	if count("%kept") != 1 {
		t.Error("an event matching only an inactive filter (or a regex not at the start) was dropped")
	}

	// Settings: turning auto-add off drops unknown systems from now on.
	if err := st.Update(ctx, in.AccountID, in.ID, intakes.Settings{Name: "renamed", AutoAdd: false, KeepMonths: 6}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	sendTCP(t, port, "<13>Dec  1 08:00:05 stranger app: unknown host\n<13>Dec  1 08:00:06 web-01 app: known host\n")
	waitFor("the known host's event", func() bool { return count("known host") == 1 })
	if count("unknown host") != 0 {
		t.Error("auto-add off, but an unknown system's event was stored")
	}
	var keep int
	pool.QueryRow(ctx, `SELECT keep_months FROM syslog_events WHERE message = 'known host'`).Scan(&keep)
	if keep != 6 {
		t.Errorf("event stored with keep_months %d, want the new 6", keep)
	}

	// Removed: stops listening.
	if err := st.Delete(ctx, in.Listen()); err != nil {
		t.Fatal(err)
	}
	waitFor("the removed intake to stop listening", func() bool { return !dialable(port) })
}

// Without a notification (e.g. one missed while disconnected), the periodic
// reload still picks changes up.
func TestReloadWithoutNotification(t *testing.T) {
	old := reloadEvery
	reloadEvery = 200 * time.Millisecond
	defer func() { reloadEvery = old }()
	pool := testdb.New(t)
	mustExec(t, pool, `INSERT INTO accounts (name) VALUES ('Acme')`)
	_, stop := start(t, pool, 20*time.Millisecond)
	defer stop()
	port := freePort(t, "tcp")
	mustExec(t, pool, `INSERT INTO intakes (account_id, name, protocol, port) SELECT id, 'quiet', 'tcp', $1 FROM accounts`, port)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("intake added without a notification never started listening")
		}
	}
}

// After storing a batch, the receiver notifies live viewers, naming the
// accounts that got events.
func TestNotifies(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `LISTEN `+events.NotifyChannel); err != nil {
		t.Fatal(err)
	}
	_, stop := start(t, f.pool, 50*time.Millisecond)
	defer stop()

	sendUDP(t, f.udpPort, "<13>Dec  1 08:00:01 web-01 app: hello live viewers")
	n, err := conn.Conn().WaitForNotification(ctx)
	if err != nil {
		t.Fatalf("no notification: %v", err)
	}
	if n.Payload != strconv.FormatInt(f.account, 10) {
		t.Errorf("payload %q, want account %d", n.Payload, f.account)
	}
	// It came after the event was stored: a viewer woken by it finds the event.
	var count int
	f.pool.QueryRow(ctx, `SELECT count(*) FROM syslog_events WHERE message = 'hello live viewers'`).Scan(&count)
	if count != 1 {
		t.Errorf("event not stored when notified: %d", count)
	}
}

// The receiver reports which intakes are listening, and why not, for the
// webapp to show; at shutdown it reports them all stopped.
func TestReportsStatus(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	// A third intake whose port something else holds.
	held, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	var busy int64
	f.pool.QueryRow(ctx, `INSERT INTO intakes (account_id, name, protocol, port) VALUES ($1, 'busy', 'udp', $2) RETURNING id`,
		f.account, held.LocalAddr().(*net.UDPAddr).Port).Scan(&busy)

	r, cancel := start(t, f.pool, 10*time.Millisecond)
	status := func() map[string]string {
		out := map[string]string{}
		rows, _ := f.pool.Query(ctx, `SELECT i.name, CASE WHEN s.listening THEN 'listening' ELSE s.error END
		                                FROM intake_status s JOIN intakes i ON i.id = s.intake_id`)
		defer rows.Close()
		for rows.Next() {
			var name, st string
			rows.Scan(&name, &st)
			out[name] = st
		}
		return out
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(status()) < 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	st := status()
	if st["web-udp"] != "listening" || st["db-tcp"] != "listening" || !strings.Contains(st["busy"], "address already in use") {
		t.Fatalf("status after start: %v", st)
	}

	cancel()
	r.Wait()
	st = status()
	for _, name := range []string{"web-udp", "db-tcp"} {
		if st[name] != "cairn-receiver was stopped." {
			t.Errorf("%s after shutdown: %q", name, st[name])
		}
	}
}

// After a Delete System, the system's next message creates it afresh,
// rather than being stored under the removed ID.
func TestForgetsRemovedSystem(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	r, cancel := start(t, f.pool, 10*time.Millisecond)
	defer func() { cancel(); r.Wait() }()
	// Let the notification connection open first: opening it clears the
	// cache too, which would hide whether the removal itself does.
	time.Sleep(500 * time.Millisecond)

	sendUDP(t, f.udpPort, "<13>Dec  1 08:00:00 web-01 app: first")
	waitForRows(t, f.pool, 1)
	var old int64
	f.pool.QueryRow(ctx, `SELECT id FROM systems WHERE name = 'web-01'`).Scan(&old)

	if _, err := deletions.NewStore(f.pool).Request(ctx, f.account, old, true, "test", 1); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // the notification reaches the writer
	sendUDP(t, f.udpPort, "<13>Dec  1 08:00:01 web-01 app: second")
	waitForRows(t, f.pool, 2)

	var now int64
	f.pool.QueryRow(ctx, `SELECT id FROM systems WHERE name = 'web-01'`).Scan(&now)
	var stored int64
	f.pool.QueryRow(ctx, `SELECT system_id FROM syslog_events WHERE message = 'second'`).Scan(&stored)
	if now == 0 || now == old || stored != now {
		t.Errorf("old id %d, new id %d, second event stored under %d", old, now, stored)
	}
	// Recreated systems rejoin the intake's group.
	var groups int
	f.pool.QueryRow(ctx, `SELECT count(*) FROM group_system WHERE system_id = $1`, now).Scan(&groups)
	if groups != 1 {
		t.Errorf("recreated system in %d groups, want 1", groups)
	}
}

// Each stored batch adds to the hourly usage counts per system.
func TestUsageCounts(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	r, cancel := start(t, f.pool, 10*time.Millisecond)
	defer func() { cancel(); r.Wait() }()
	for i := 0; i < 30; i++ {
		host := "web-01"
		if i%3 == 0 {
			host = "web-02"
		}
		sendUDP(t, f.udpPort, fmt.Sprintf("<13>Dec  1 08:00:00 %s app: usage message %d\n", host, i))
	}
	waitForRows(t, f.pool, 30)
	time.Sleep(100 * time.Millisecond)

	rows, err := f.pool.Query(ctx, `
		SELECT s.name, u.events, u.bytes,
		       (SELECT sum(octet_length(coalesce(raw_full, raw_header || message))) FROM syslog_events e WHERE e.system_id = s.id)
		  FROM usage_hourly u JOIN systems s ON s.id = u.system_id
		 WHERE u.account_id = $1 ORDER BY s.name`, f.account)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int64{}
	for rows.Next() {
		var name string
		var events, bytes, stored int64
		rows.Scan(&name, &events, &bytes, &stored)
		got[name] = events
		if bytes != stored {
			t.Errorf("%s: %d bytes counted, %d stored", name, bytes, stored)
		}
	}
	if got["web-01"] != 20 || got["web-02"] != 10 || len(got) != 2 {
		t.Errorf("usage counts: %v", got)
	}
	var other int
	f.pool.QueryRow(ctx, `SELECT count(*) FROM usage_hourly WHERE account_id = $1`, f.other).Scan(&other)
	if other != 0 {
		t.Errorf("other account has %d usage rows", other)
	}
}

func TestStatsLine(t *testing.T) {
	for want, got := range map[string]string{
		"udp/15514 (nodes): 194 received, 146 filtered out, 47 stored":                                      statsLine("udp/15514", "nodes", 194, 146, 0, 0, 0, 47),
		"tcp/1 (x): 10 received, 2 not syslog, 3 from unknown systems dropped, 1 FAILED to store, 4 stored": statsLine("tcp/1", "x", 10, 0, 2, 3, 1, 4),
		"tcp/1 (x): 0 received, 5 stored":                                                                   statsLine("tcp/1", "x", 0, 0, 0, 0, 0, 5),
	} {
		if got != want {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	}
}
