package partitions

import (
	"context"
	"testing"
	"time"

	"cairn/internal/testdb"
)

func month(y int, m time.Month) time.Time { return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC) }

func TestExpiresAt(t *testing.T) {
	// December data with keep=3 is dropped once April starts: the newest
	// December row (Dec 31 23:59) is then just over 3 months old.
	if got := ExpiresAt(month(2026, 12), 3); !got.Equal(month(2027, 4)) {
		t.Errorf("ExpiresAt(Dec, 3) = %v", got)
	}
	if got := MonthStart(time.Date(2026, 12, 31, 23, 0, 0, 0, time.FixedZone("x", -6*3600))); !got.Equal(month(2027, 1)) {
		t.Errorf("MonthStart uses UTC: got %v", got)
	}
}

func TestEnsureAndMaintain(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	m := NewManager(pool)
	// The tests move time forward; let the database's clock agree.
	var dbNow time.Time
	m.dbClock = func(context.Context) (time.Time, error) { return dbNow, nil }
	maintain := func(now time.Time) (Result, error) {
		dbNow = now
		return m.Maintain(ctx, now)
	}

	var accountID int64
	pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('a') RETURNING id`).Scan(&accountID)
	pool.Exec(ctx, `INSERT INTO intakes (account_id, name, protocol, port, keep_months) VALUES
	                ($1, 'short', 'udp', 1001, 1), ($1, 'long', 'udp', 1002, 12)`, accountID)

	insert := func(at time.Time, keep int) error {
		if err := m.Ensure(ctx, at, keep); err != nil {
			return err
		}
		_, err := pool.Exec(ctx, `INSERT INTO syslog_events
			(received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header, facility, severity, syslog_version, message)
			VALUES ($1, $2, 1, 1, 1, '10.0.0.1', 'raw', 1, 6, 0, 'msg')`, at, keep)
		return err
	}
	// Data from October and November 2026, for both keep values.
	for _, at := range []time.Time{
		time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC),
	} {
		for _, keep := range []int{1, 12} {
			if err := insert(at, keep); err != nil {
				t.Fatalf("insert %v keep=%d: %v", at, keep, err)
			}
		}
	}
	// Ensure is idempotent, including from a fresh manager (another process).
	if err := NewManager(pool).Ensure(ctx, month(2026, 10), 1); err != nil {
		t.Fatal(err)
	}

	// On 2026-12-15: precreate Dec+Jan for keeps 1 and 12; Oct keep=1 expired
	// (Oct + 1 + 1 = Dec 1); Nov keep=1 expires Jan 1, so it stays.
	res, err := maintain(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	wantCreated := []string{"syslog_events_y2026m12_k1", "syslog_events_y2026m12_k12",
		"syslog_events_y2027m01_k1", "syslog_events_y2027m01_k12"}
	if !equal(res.Created, wantCreated) {
		t.Errorf("created %v, want %v", res.Created, wantCreated)
	}
	if !equal(res.Dropped, []string{"syslog_events_y2026m10_k1"}) {
		t.Errorf("dropped %v", res.Dropped)
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM syslog_events`).Scan(&n)
	if n != 3 {
		t.Errorf("%d rows left, want 3", n)
	}

	// Not while the database's clock is still in December 2026, though: one
	// clock being wrong mustn't delete anything early.
	dbNow = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	if res, err := m.Maintain(ctx, time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil || len(res.Dropped) != 0 {
		t.Fatalf("dropped %v with the database clock behind: %v", res.Dropped, err)
	}

	// On 2027-12-01 everything from 2026 has expired, including month parents.
	if _, err := maintain(time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	leaves, _ := m.List(ctx)
	for _, l := range leaves {
		if l.Month.Year() == 2026 && l.Month.Month() < 12 {
			t.Errorf("leaf %s should have been dropped", l.Name)
		}
	}
	var parents int
	pool.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN ('syslog_events_y2026m10', 'syslog_events_y2026m11')`).Scan(&parents)
	if parents != 0 {
		t.Errorf("%d empty month partitions left behind", parents)
	}
	// And the dropped month can be recreated if a row needs it again.
	if err := insert(time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC), 1); err != nil {
		t.Errorf("recreate after drop: %v", err)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRetentionFor(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	m := NewManager(pool)
	var a, b int64
	pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('a') RETURNING id`).Scan(&a)
	pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('b') RETURNING id`).Scan(&b)
	put := func(acct int64, at time.Time, keep int) {
		if err := m.Ensure(ctx, at, keep); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO syslog_events
			(received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header, facility, severity, syslog_version, message)
			VALUES ($1, $2, $3, 1, 1, '10.0.0.1', 'raw', 1, 6, 0, 'msg')`, at, keep, acct); err != nil {
			t.Fatal(err)
		}
	}
	put(a, time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC), 2)
	put(a, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), 2)
	put(b, time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC), 2) // another account's older logs don't count

	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	r, err := m.RetentionFor(ctx, a, 2, now)
	if err != nil || !r.Oldest.Equal(month(2026, 10)) || !r.NextDeletion.Equal(month(2027, 1)) || !r.ThisMonthDeleted.Equal(month(2027, 3)) {
		t.Errorf("account a: %+v %v", r, err)
	}
	if r, err := m.RetentionFor(ctx, a, 4, now); err != nil || !r.Oldest.IsZero() || !r.ThisMonthDeleted.Equal(month(2027, 5)) {
		t.Errorf("nothing stored: %+v %v", r, err)
	}
}
