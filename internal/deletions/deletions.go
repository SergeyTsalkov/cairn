// Package deletions deletes a system's stored logs, or the system and its
// logs, in the background: in small batches, so the receiver and searches
// aren't held up, and resuming after a restart.
package deletions

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/partitions"
)

// SystemDeletedChannel is the Postgres notification channel announcing a
// removed system; the payload is its ID. The receiver forgets the ID, so
// the system's next message creates it afresh.
const SystemDeletedChannel = "systems_deleted"

// settleTime is how long a Delete System keeps sweeping after the system
// is removed. The receiver may store a few more events under the old ID
// before it hears of the removal, and refreshes its cache of system IDs
// every 5 minutes in case it never does.
const settleTime = 6 * time.Minute

var ErrNotFound = errors.New("system not found")

// Deletion is one request.
type Deletion struct {
	ID           int64
	AccountID    int64
	SystemID     int64
	SystemName   string
	RemoveSystem bool
	RequestedBy  string
	RequestedAt  time.Time
	Estimated    int64
	Deleted      int64
	FinishedAt   *time.Time
}

// Behind reports whether fewer events have been deleted than estimated.
// (More can be: logs that arrived after the estimate.)
func (d Deletion) Behind() bool { return d.Deleted < d.Estimated }

// Percent is how far along it is, by the estimate.
func (d Deletion) Percent() int {
	if d.FinishedAt != nil {
		return 100
	}
	if d.Estimated <= 0 {
		return 0
	}
	return int(min(99, d.Deleted*100/d.Estimated))
}

type Store struct {
	db *pgxpool.Pool
	// clock is the time; tests replace it.
	clock func() time.Time
}

func NewStore(db *pgxpool.Pool) *Store {
	return &Store{db: db, clock: time.Now}
}

// Count is how many events the account has from the system, for the
// confirmation page. It gives up after a few seconds on a very large
// system, returning -1.
func (s *Store) Count(ctx context.Context, accountID, systemID int64) (int64, error) {
	var n int64
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM syslog_events WHERE account_id = $1 AND system_id = $2`,
			accountID, systemID).Scan(&n)
	})
	if isTimeout(err) {
		return -1, nil
	}
	return n, err
}

func isTimeout(err error) bool {
	var pe interface{ SQLState() string }
	return errors.As(err, &pe) && pe.SQLState() == "57014"
}

// Request asks for the system's logs to be deleted; with removeSystem the
// system is removed at once (with its group memberships and addresses), and
// its logs follow. estimated is the confirmation page's count (-1 unknown).
// If the system's logs are already being deleted, that request is reused,
// and becomes a Delete System if this one is.
func (s *Store) Request(ctx context.Context, accountID, systemID int64, removeSystem bool, by string, estimated int64) (*Deletion, error) {
	var d *Deletion
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var name string
		err := tx.QueryRow(ctx, `SELECT name FROM systems WHERE account_id = $1 AND id = $2 FOR UPDATE`,
			accountID, systemID).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var id int64
		err = tx.QueryRow(ctx, `
			INSERT INTO deletions (account_id, system_id, system_name, remove_system, requested_by, requested_at, next_step_at, estimated)
			VALUES ($1, $2, $3, $4, $5, $6, $6, greatest($7, 0))
			ON CONFLICT (system_id) WHERE finished_at IS NULL DO UPDATE
			   SET remove_system = deletions.remove_system OR excluded.remove_system,
			       requested_at = CASE WHEN excluded.remove_system AND NOT deletions.remove_system
			                           THEN excluded.requested_at ELSE deletions.requested_at END
			RETURNING id`,
			accountID, systemID, name, removeSystem, by, s.clock(), estimated).Scan(&id)
		if err != nil {
			return err
		}
		if removeSystem {
			if _, err := tx.Exec(ctx, `DELETE FROM systems WHERE account_id = $1 AND id = $2`, accountID, systemID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, SystemDeletedChannel, strconv.FormatInt(systemID, 10)); err != nil {
				return err
			}
		}
		d, err = get(ctx, tx, accountID, id)
		return err
	})
	return d, err
}

const columns = `id, account_id, system_id, system_name, remove_system, requested_by, requested_at, estimated, deleted, finished_at`

func scan(r pgx.Row) (*Deletion, error) {
	var d Deletion
	err := r.Scan(&d.ID, &d.AccountID, &d.SystemID, &d.SystemName, &d.RemoveSystem, &d.RequestedBy,
		&d.RequestedAt, &d.Estimated, &d.Deleted, &d.FinishedAt)
	return &d, err
}

func get(ctx context.Context, q pgx.Tx, accountID, id int64) (*Deletion, error) {
	return scan(q.QueryRow(ctx, `SELECT `+columns+` FROM deletions WHERE account_id = $1 AND id = $2`, accountID, id))
}

// ForSystem returns the system's unfinished request, or nil.
func (s *Store) ForSystem(ctx context.Context, accountID, systemID int64) (*Deletion, error) {
	d, err := scan(s.db.QueryRow(ctx, `SELECT `+columns+` FROM deletions
		WHERE account_id = $1 AND system_id = $2 AND finished_at IS NULL`, accountID, systemID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

// Recent lists the account's requests that are unfinished or finished in
// the last week, newest first.
func (s *Store) Recent(ctx context.Context, accountID int64) ([]*Deletion, error) {
	rows, err := s.db.Query(ctx, `SELECT `+columns+` FROM deletions
		WHERE account_id = $1 AND (finished_at IS NULL OR finished_at > now() - interval '7 days')
		ORDER BY requested_at DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Deletion
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Worker carries out requests.
type Worker struct {
	db    *pgxpool.Pool
	parts *partitions.Manager
	store *Store
	// BatchSize is how many events one step deletes; Pause is the rest
	// between steps, leaving room for the receiver and searches.
	BatchSize int
	Pause     time.Duration
	Logf      func(string, ...any)
}

func NewWorker(db *pgxpool.Pool) *Worker {
	return &Worker{db: db, parts: partitions.NewManager(db), store: NewStore(db),
		BatchSize: 5000, Pause: 50 * time.Millisecond, Logf: log.Printf}
}

// Run works until ctx ends, checking for requests every few seconds.
func (w *Worker) Run(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := w.Step(ctx)
		if err != nil && ctx.Err() == nil {
			w.Logf("deleting logs: %v", err)
		}
		wait := w.Pause
		if !worked || err != nil {
			wait = 3 * time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// Step does one batch of one request: deletes up to BatchSize events, or,
// when none are left, marks the request finished (a Delete System waits out
// settleTime first). It reports whether there was a request to work on.
// Each step is its own short transaction; several webapps share the work.
func (w *Worker) Step(ctx context.Context) (bool, error) {
	leaves, err := w.parts.List(ctx)
	if err != nil {
		return false, err
	}
	worked := false
	err = pgx.BeginFunc(ctx, w.db, func(tx pgx.Tx) error {
		d, err := scan(tx.QueryRow(ctx, `SELECT `+columns+` FROM deletions
			WHERE finished_at IS NULL AND next_step_at <= $1
			ORDER BY requested_at LIMIT 1 FOR UPDATE SKIP LOCKED`, w.store.clock()))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		worked = true
		// Delete System Logs keeps what arrived after the request.
		cond := `account_id = $1 AND system_id = $2`
		args := []any{d.AccountID, d.SystemID}
		if !d.RemoveSystem {
			cond += ` AND received_at <= $3`
			args = append(args, d.RequestedAt)
		}
		for _, l := range leaves {
			if !d.RemoveSystem && l.Month.After(d.RequestedAt) {
				continue
			}
			table := pgx.Identifier{l.Name}.Sanitize()
			tag, err := tx.Exec(ctx, fmt.Sprintf(
				`DELETE FROM %s WHERE ctid = ANY(ARRAY(SELECT ctid FROM %s WHERE %s LIMIT %d))`,
				table, table, cond, w.BatchSize), args...)
			if err != nil {
				return err
			}
			if n := tag.RowsAffected(); n > 0 {
				_, err := tx.Exec(ctx, `UPDATE deletions SET deleted = deleted + $2 WHERE id = $1`, d.ID, n)
				return err
			}
		}
		// Nothing left.
		if d.RemoveSystem && w.store.clock().Sub(d.RequestedAt) < settleTime {
			// Sweep again later; other requests go first meanwhile.
			_, err := tx.Exec(ctx, `UPDATE deletions SET next_step_at = $2 WHERE id = $1`, d.ID, w.store.clock().Add(30*time.Second))
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE deletions SET finished_at = $2 WHERE id = $1`, d.ID, w.store.clock())
		if err == nil {
			what := "logs of system"
			if d.RemoveSystem {
				what = "system"
			}
			w.Logf("deleted %s %q (account %d): %d events", what, d.SystemName, d.AccountID, d.Deleted)
		}
		return err
	})
	return worked, err
}
