// Package partitions manages syslog_events' partitions.
//
// Layout: one partition per month of received_at (UTC), named
// syslog_events_y2026m12, each split by keep_months into leaves named
// syslog_events_y2026m12_k3. A leaf is dropped once its newest possible row
// is keep_months old, so data is kept between keep_months and keep_months+1.
package partitions

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// lockID serializes partition DDL across processes (receiver, cairnctl).
const lockID = 0x6c6f6773 // "logs"

var leafName = regexp.MustCompile(`^syslog_events_y(\d{4})m(\d{2})(?:_k(\d+))?$`)

// MonthStart returns the first instant of t's month, in UTC.
func MonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func monthTable(month time.Time) string {
	return fmt.Sprintf("syslog_events_y%04dm%02d", month.Year(), int(month.Month()))
}

func leafTable(month time.Time, keep int) string {
	return fmt.Sprintf("%s_k%d", monthTable(month), keep)
}

// ExpiresAt is when a leaf may be dropped: keep months after its month ends.
func ExpiresAt(month time.Time, keep int) time.Time {
	return month.AddDate(0, 1+keep, 0)
}

type key struct {
	month time.Time
	keep  int
}

// Manager creates and drops partitions. Safe for concurrent use.
type Manager struct {
	db    *pgxpool.Pool
	mu    sync.Mutex
	known map[key]bool
	// dbClock reads the database server's time; tests replace it.
	dbClock func(context.Context) (time.Time, error)
}

func NewManager(db *pgxpool.Pool) *Manager {
	m := &Manager{db: db, known: map[key]bool{}}
	m.dbClock = func(ctx context.Context) (t time.Time, err error) {
		err = db.QueryRow(ctx, `SELECT now()`).Scan(&t)
		return t, err
	}
	return m
}

// Ensure makes sure the partition for rows received at t with keep_months
// = keep exists. It's cheap after the first call for a given month and keep.
func (m *Manager) Ensure(ctx context.Context, t time.Time, keep int) error {
	k := key{MonthStart(t), keep}
	m.mu.Lock()
	ok := m.known[k]
	m.mu.Unlock()
	if ok {
		return nil
	}
	if err := m.create(ctx, k.month, keep); err != nil {
		return err
	}
	m.mu.Lock()
	m.known[k] = true
	m.mu.Unlock()
	return nil
}

func (m *Manager) create(ctx context.Context, month time.Time, keep int) error {
	if keep < 1 {
		return fmt.Errorf("invalid keep_months %d", keep)
	}
	return pgx.BeginFunc(ctx, m.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockID); err != nil {
			return err
		}
		next := month.AddDate(0, 1, 0)
		// Identifiers are built from integers only, so formatting them in is safe.
		if _, err := tx.Exec(ctx, fmt.Sprintf(
			`CREATE TABLE IF NOT EXISTS %s PARTITION OF syslog_events
			   FOR VALUES FROM ('%s') TO ('%s') PARTITION BY LIST (keep_months)`,
			monthTable(month), month.Format(time.RFC3339), next.Format(time.RFC3339))); err != nil {
			return fmt.Errorf("create %s: %w", monthTable(month), err)
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(
			`CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES IN (%d)`,
			leafTable(month, keep), monthTable(month), keep)); err != nil {
			return fmt.Errorf("create %s: %w", leafTable(month, keep), err)
		}
		return nil
	})
}

// Leaf describes one (month, keep_months) partition.
type Leaf struct {
	Name      string
	Month     time.Time
	Keep      int
	ExpiresAt time.Time
	Bytes     int64
	// Rows is Postgres' estimate (from the last ANALYZE/VACUUM); -1 if unknown.
	Rows int64
}

// List returns all leaf partitions, oldest month first.
func (m *Manager) List(ctx context.Context) ([]Leaf, error) {
	rows, err := m.db.Query(ctx, `
		SELECT c.relname, pg_total_relation_size(c.oid), c.reltuples::bigint
		  FROM pg_inherits i1
		  JOIN pg_inherits i2 ON i2.inhparent = i1.inhrelid
		  JOIN pg_class c ON c.oid = i2.inhrelid
		 WHERE i1.inhparent = 'syslog_events'::regclass`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Leaf
	for rows.Next() {
		var l Leaf
		if err := rows.Scan(&l.Name, &l.Bytes, &l.Rows); err != nil {
			return nil, err
		}
		mm := leafName.FindStringSubmatch(l.Name)
		if mm == nil || mm[3] == "" {
			continue // not ours
		}
		y, _ := strconv.Atoi(mm[1])
		mo, _ := strconv.Atoi(mm[2])
		l.Keep, _ = strconv.Atoi(mm[3])
		l.Month = time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, time.UTC)
		l.ExpiresAt = ExpiresAt(l.Month, l.Keep)
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Month.Equal(out[j].Month) {
			return out[i].Month.Before(out[j].Month)
		}
		return out[i].Keep < out[j].Keep
	})
	return out, rows.Err()
}

// Result reports what Maintain did.
type Result struct {
	Created []string
	Dropped []string
}

// Maintain creates this and next month's partitions for every keep_months
// value an intake uses (so the month rollover never waits on DDL), and drops
// leaves that have expired as of now, plus month partitions left empty.
func (m *Manager) Maintain(ctx context.Context, now time.Time) (Result, error) {
	var res Result
	before, err := m.List(ctx)
	if err != nil {
		return res, err
	}
	existing := map[string]bool{}
	for _, l := range before {
		existing[l.Name] = true
	}

	rows, err := m.db.Query(ctx, `SELECT DISTINCT keep_months FROM intakes ORDER BY 1`)
	if err != nil {
		return res, err
	}
	keeps, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return res, err
	}
	this := MonthStart(now)
	for _, month := range []time.Time{this, this.AddDate(0, 1, 0)} {
		for _, k := range keeps {
			if existing[leafTable(month, k)] {
				continue
			}
			if err := m.Ensure(ctx, month, k); err != nil {
				return res, err
			}
			res.Created = append(res.Created, leafTable(month, k))
		}
	}

	// Safety: expiry goes by the earlier of our clock and the database's, so
	// one clock set wrong can't delete logs early; and the current and
	// previous months are never dropped, whatever a leaf's name says.
	dbNow, err := m.dbClock(ctx)
	if err != nil {
		return res, err
	}
	if dbNow.Before(now) {
		now = dbNow
	}
	protected := MonthStart(now).AddDate(0, -1, 0)
	for _, l := range before {
		if now.Before(l.ExpiresAt) || !l.Month.Before(protected) {
			continue
		}
		if err := m.drop(ctx, l); err != nil {
			return res, err
		}
		res.Dropped = append(res.Dropped, l.Name)
	}
	return res, nil
}

func (m *Manager) drop(ctx context.Context, l Leaf) error {
	err := pgx.BeginFunc(ctx, m.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DROP TABLE IF EXISTS `+l.Name); err != nil {
			return err
		}
		// Drop the month partition too once it has no leaves left.
		var children int
		parent := monthTable(l.Month)
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM pg_inherits i JOIN pg_class p ON p.oid = i.inhparent
			 WHERE p.relname = $1`, parent).Scan(&children); err != nil {
			return err
		}
		if children == 0 {
			if _, err := tx.Exec(ctx, `DROP TABLE IF EXISTS `+parent); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("drop %s: %w", l.Name, err)
	}
	m.mu.Lock()
	delete(m.known, key{l.Month, l.Keep})
	m.mu.Unlock()
	return nil
}

// Retention describes what's stored at one retention length for an account.
type Retention struct {
	Keep int
	// Oldest is the start of the oldest month with logs stored at this
	// length; zero if there are none.
	Oldest time.Time
	// NextDeletion is when that month is deleted; zero if nothing's stored.
	NextDeletion time.Time
	// ThisMonthDeleted is when logs arriving this month will be deleted.
	ThisMonthDeleted time.Time
}

// RetentionFor reports on an account's logs stored at keep months.
func (m *Manager) RetentionFor(ctx context.Context, accountID int64, keep int, now time.Time) (Retention, error) {
	r := Retention{Keep: keep, ThisMonthDeleted: ExpiresAt(MonthStart(now), keep)}
	var oldest *time.Time
	// Pruned to this length's partitions, then the account index's first entry.
	err := m.db.QueryRow(ctx, `SELECT min(received_at) FROM syslog_events WHERE account_id = $1 AND keep_months = $2`,
		accountID, keep).Scan(&oldest)
	if err != nil || oldest == nil {
		return r, err
	}
	r.Oldest = MonthStart(*oldest)
	r.NextDeletion = ExpiresAt(r.Oldest, keep)
	return r, nil
}
