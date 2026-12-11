package deletions

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/partitions"
	"cairn/internal/testdb"
)

type fixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	store  *Store
	worker *Worker
	now    time.Time
}

func (f *fixture) q(sql string, args ...any) int64 {
	f.t.Helper()
	var n int64
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (f *fixture) event(acct, sys int64, at time.Time) {
	f.t.Helper()
	ctx := context.Background()
	if err := partitions.NewManager(f.pool).Ensure(ctx, at, 3); err != nil {
		f.t.Fatal(err)
	}
	f.q(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header,
	     facility, severity, syslog_version, message) VALUES ($1, 3, $2, 1, $3, '10.0.0.1', '', 1, 6, 0, 'x') RETURNING 1`, at, acct, sys)
}

// work runs steps until the worker has nothing to do.
func (f *fixture) work() {
	f.t.Helper()
	for i := 0; i < 1000; i++ {
		worked, err := f.worker.Step(context.Background())
		if err != nil {
			f.t.Fatal(err)
		}
		if !worked {
			return
		}
	}
	f.t.Fatal("worker never ran out of work")
}

func (f *fixture) count(sys int64) int64 {
	return f.q(`SELECT count(*) FROM syslog_events WHERE system_id = $1`, sys)
}

func setup(t *testing.T) *fixture {
	pool := testdb.New(t)
	f := &fixture{t: t, pool: pool, store: NewStore(pool), worker: NewWorker(pool),
		now: time.Now().UTC().Truncate(time.Second)}
	clock := func() time.Time { return f.now }
	f.store.clock, f.worker.store.clock = clock, clock
	f.worker.BatchSize = 2 // several steps per partition
	f.worker.Logf = t.Logf
	return f
}

func TestDeleteSystemLogs(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	acme := f.q(`INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`)
	globex := f.q(`INSERT INTO accounts (name) VALUES ('Globex') RETURNING id`)
	web := f.q(`INSERT INTO systems (account_id, name) VALUES ($1, 'web-01') RETURNING id`, acme)
	db := f.q(`INSERT INTO systems (account_id, name) VALUES ($1, 'db-01') RETURNING id`, acme)
	other := f.q(`INSERT INTO systems (account_id, name) VALUES ($1, 'web-01') RETURNING id`, globex)
	group := f.q(`INSERT INTO groups (account_id, name) VALUES ($1, 'web') RETURNING id`, acme)
	f.q(`INSERT INTO group_system (account_id, group_id, system_id) VALUES ($1, $2, $3) RETURNING 1`, acme, group, web)

	// web-01's events over two months, plus others that must stay.
	for i := 0; i < 5; i++ {
		f.event(acme, web, f.now.AddDate(0, -1, 0).Add(time.Duration(i)*time.Minute))
		f.event(acme, web, f.now.Add(-time.Duration(i+1)*time.Minute))
	}
	f.event(acme, db, f.now.Add(-time.Minute))
	f.event(globex, other, f.now.Add(-time.Minute))

	if n, err := f.store.Count(ctx, acme, web); err != nil || n != 10 {
		t.Fatalf("count: %d %v", n, err)
	}
	if n, _ := f.store.Count(ctx, globex, web); n != 0 {
		t.Errorf("another account's count of web-01: %d", n)
	}
	// Another account can't delete it.
	if _, err := f.store.Request(ctx, globex, web, false, "x@globex.com", 0); err != ErrNotFound {
		t.Fatalf("other account's request: %v", err)
	}

	d, err := f.store.Request(ctx, acme, web, false, "dev@acme.com", 10)
	if err != nil || d.SystemName != "web-01" || d.RemoveSystem || d.Estimated != 10 {
		t.Fatalf("request: %+v %v", d, err)
	}
	// Logs arriving after the request are kept.
	f.event(acme, web, f.now.Add(time.Second))
	if got, _ := f.store.ForSystem(ctx, acme, web); got == nil || got.ID != d.ID {
		t.Errorf("ForSystem: %+v", got)
	}

	f.work()
	if n := f.count(web); n != 1 {
		t.Errorf("%d web-01 events left, want just the newer one", n)
	}
	if f.count(db) != 1 || f.count(other) != 1 {
		t.Error("other systems' events were deleted")
	}
	if f.q(`SELECT count(*) FROM systems WHERE id = $1`, web) != 1 || f.q(`SELECT count(*) FROM group_system WHERE system_id = $1`, web) != 1 {
		t.Error("the system or its group membership went too")
	}
	rec, _ := f.store.Recent(ctx, acme)
	if len(rec) != 1 || rec[0].FinishedAt == nil || rec[0].Deleted != 10 || rec[0].Percent() != 100 {
		t.Errorf("finished request: %+v", rec[0])
	}
	if got, _ := f.store.ForSystem(ctx, acme, web); got != nil {
		t.Errorf("still pending: %+v", got)
	}
	if rec, _ := f.store.Recent(ctx, globex); len(rec) != 0 {
		t.Errorf("other account sees requests: %+v", rec)
	}
}

func TestDeleteSystem(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	acme := f.q(`INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`)
	web := f.q(`INSERT INTO systems (account_id, name) VALUES ($1, 'web-01') RETURNING id`, acme)
	db := f.q(`INSERT INTO systems (account_id, name) VALUES ($1, 'db-01') RETURNING id`, acme)
	group := f.q(`INSERT INTO groups (account_id, name) VALUES ($1, 'web') RETURNING id`, acme)
	f.q(`INSERT INTO group_system (account_id, group_id, system_id) VALUES ($1, $2, $3) RETURNING 1`, acme, group, web)
	f.q(`INSERT INTO system_ip (system_id, ip) VALUES ($1, '10.0.0.1') RETURNING 1`, web)
	for i := 0; i < 4; i++ {
		f.event(acme, web, f.now.Add(-time.Duration(i+1)*time.Minute))
	}
	f.event(acme, db, f.now.Add(-time.Minute))

	// A Delete System Logs already under way becomes a Delete System.
	first, err := f.store.Request(ctx, acme, web, false, "dev@acme.com", 4)
	if err != nil {
		t.Fatal(err)
	}

	conn, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+SystemDeletedChannel); err != nil {
		t.Fatal(err)
	}
	d, err := f.store.Request(ctx, acme, web, true, "dev@acme.com", 4)
	if err != nil || d.ID != first.ID || !d.RemoveSystem {
		t.Fatalf("request: %+v %v", d, err)
	}
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	n, err := conn.Conn().WaitForNotification(wctx)
	cancel()
	if err != nil || n.Payload != strconv.FormatInt(web, 10) {
		t.Fatalf("notification: %+v %v", n, err)
	}
	if f.q(`SELECT count(*) FROM systems WHERE id = $1`, web) != 0 || f.q(`SELECT count(*) FROM group_system WHERE system_id = $1`, web) != 0 ||
		f.q(`SELECT count(*) FROM system_ip WHERE system_id = $1`, web) != 0 {
		t.Error("system, group membership or addresses left")
	}

	f.work()
	if f.count(web) != 0 || f.count(db) != 1 {
		t.Errorf("events: web %d, db %d", f.count(web), f.count(db))
	}
	// Not finished yet: the receiver may still store a stray event under the
	// old ID, which a later sweep removes.
	if got, _ := f.store.ForSystem(ctx, acme, web); got == nil {
		t.Fatal("finished before the settle time")
	}
	f.event(acme, web, f.now.Add(time.Second))
	f.now = f.now.Add(time.Minute)
	f.work()
	if f.count(web) != 0 {
		t.Error("stray event not swept")
	}
	f.now = f.now.Add(settleTime)
	f.work()
	rec, _ := f.store.Recent(ctx, acme)
	if len(rec) != 1 || rec[0].FinishedAt == nil || rec[0].Deleted != 5 {
		t.Errorf("finished: %+v", rec)
	}
	// The system is gone, so a new request for it fails.
	if _, err := f.store.Request(ctx, acme, web, true, "dev@acme.com", 0); err != ErrNotFound {
		t.Errorf("request for a removed system: %v", err)
	}
}

// A settling Delete System doesn't hold up other requests.
func TestSettlingDoesntBlock(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	acme := f.q(`INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`)
	a := f.q(`INSERT INTO systems (account_id, name) VALUES ($1, 'a') RETURNING id`, acme)
	b := f.q(`INSERT INTO systems (account_id, name) VALUES ($1, 'b') RETURNING id`, acme)
	f.event(acme, b, f.now.Add(-time.Minute))
	if _, err := f.store.Request(ctx, acme, a, true, "x", 0); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Second)
	if _, err := f.store.Request(ctx, acme, b, false, "x", 1); err != nil {
		t.Fatal(err)
	}
	f.work()
	if f.count(b) != 0 {
		t.Error("second request held up by the first")
	}
}
