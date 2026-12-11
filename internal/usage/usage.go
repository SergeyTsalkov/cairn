// Package usage reports how much each account logs, from the hourly counts
// the receiver keeps (usage_hourly).
package usage

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct{ db *pgxpool.Pool }

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// Total is a number of events and their size.
type Total struct {
	Events int64
	Bytes  int64
}

// Day is one day's logs, in the viewer's timezone.
type Day struct {
	Date time.Time // midnight, in the timezone asked for
	Total
}

// Daily returns the account's logs per day for the last n days, today
// last, in loc. Days without logs are included, with zeros.
func (s *Store) Daily(ctx context.Context, accountID int64, loc *time.Location, n int, now time.Time) ([]Day, error) {
	today := midnight(now.In(loc))
	first := today.AddDate(0, 0, -(n - 1))
	rows, err := s.db.Query(ctx, `
		SELECT (date_trunc('day', hour AT TIME ZONE $3))::date::text, sum(events), sum(bytes)
		  FROM usage_hourly
		 WHERE account_id = $1 AND hour >= $2
		 GROUP BY 1`, accountID, first, loc.String())
	if err != nil {
		return nil, err
	}
	byDate := map[string]Total{}
	for rows.Next() {
		var d string
		var t Total
		if err := rows.Scan(&d, &t.Events, &t.Bytes); err != nil {
			rows.Close()
			return nil, err
		}
		byDate[d] = t
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Day, n)
	for i := range out {
		d := first.AddDate(0, 0, i)
		out[i] = Day{Date: d, Total: byDate[d.Format("2006-01-02")]}
	}
	return out, nil
}

func midnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// SystemUsage is one system's logs over a period.
type SystemUsage struct {
	SystemID int64
	Name     string // empty if the system has since been deleted
	Total
	Share float64 // of the account's bytes, 0–1
}

// BySystem returns the account's systems by bytes logged since since,
// largest first, with the account's total.
func (s *Store) BySystem(ctx context.Context, accountID int64, since time.Time) ([]SystemUsage, Total, error) {
	rows, err := s.db.Query(ctx, `
		SELECT u.system_id, coalesce(s.name, ''), sum(u.events), sum(u.bytes)
		  FROM usage_hourly u LEFT JOIN systems s ON s.id = u.system_id AND s.account_id = u.account_id
		 WHERE u.account_id = $1 AND u.hour >= $2
		 GROUP BY 1, 2
		 ORDER BY 4 DESC, 2`, accountID, since)
	if err != nil {
		return nil, Total{}, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SystemUsage, error) {
		var u SystemUsage
		err := r.Scan(&u.SystemID, &u.Name, &u.Events, &u.Bytes)
		return u, err
	})
	if err != nil {
		return nil, Total{}, err
	}
	var total Total
	for _, u := range list {
		total.Events += u.Events
		total.Bytes += u.Bytes
	}
	for i := range list {
		if total.Bytes > 0 {
			list[i].Share = float64(list[i].Bytes) / float64(total.Bytes)
		}
	}
	return list, total, nil
}

// Month is one calendar month's logs (UTC, as logs are stored and deleted).
type Month struct {
	Month time.Time
	Total
}

// Monthly returns the account's logs per month, newest first, for the
// months there are counts for (up to 13).
func (s *Store) Monthly(ctx context.Context, accountID int64) ([]Month, error) {
	rows, err := s.db.Query(ctx, `
		SELECT date_trunc('month', hour AT TIME ZONE 'UTC') AT TIME ZONE 'UTC', sum(events), sum(bytes)
		  FROM usage_hourly WHERE account_id = $1
		 GROUP BY 1 ORDER BY 1 DESC`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Month, error) {
		var m Month
		err := r.Scan(&m.Month, &m.Events, &m.Bytes)
		m.Month = m.Month.UTC()
		return m, err
	})
}

// Since is when the account's counts begin (zero if there are none).
func (s *Store) Since(ctx context.Context, accountID int64) (time.Time, error) {
	var t *time.Time
	err := s.db.QueryRow(ctx, `SELECT min(hour) FROM usage_hourly WHERE account_id = $1`, accountID).Scan(&t)
	if err != nil || t == nil {
		return time.Time{}, err
	}
	return *t, nil
}
