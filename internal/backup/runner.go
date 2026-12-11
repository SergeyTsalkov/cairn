package backup

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// retryAfter is how soon a failed backup is tried again.
const retryAfter = 5 * time.Minute

// lockKey is the advisory lock that lets only one webapp start a backup.
const lockKey = 0x63616972_6e626b // "cairnbk"

// ObjectName is where a backup taken at t goes:
// <prefix>cairn-settings-2026-12-11T15-04-05Z.json.gz. Names sort by time.
func ObjectName(prefix string, t time.Time) string {
	return prefix + "cairn-settings-" + t.UTC().Format("2006-01-02T15-04-05Z") + ".json.gz"
}

// Runner backs up the settings every interval. Several webapps can run
// one; between them they back up once per interval.
type Runner struct {
	db       *pgxpool.Pool
	bucket   Bucket
	prefix   string
	interval time.Duration
	// Check is how often to see whether a backup is due.
	Check time.Duration
}

func NewRunner(db *pgxpool.Pool, bucket Bucket, prefix string, interval time.Duration) *Runner {
	return &Runner{db: db, bucket: bucket, prefix: prefix, interval: interval, Check: time.Minute}
}

func (r *Runner) Run(ctx context.Context) {
	t := time.NewTicker(r.Check)
	defer t.Stop()
	for {
		if _, err := r.Step(ctx); err != nil && ctx.Err() == nil {
			log.Printf("settings backup: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Step backs up if one is due, returning the object written ("" if none
// was due).
func (r *Runner) Step(ctx context.Context) (string, error) {
	due, err := r.claim(ctx)
	if err != nil || !due {
		return "", err
	}
	name, size, err := r.Now(ctx)
	if err != nil {
		msg := err.Error()
		if _, err2 := r.db.Exec(ctx, `UPDATE backup_status SET last_error = $1, last_error_at = now()`, msg); err2 != nil {
			log.Printf("settings backup: recording failure: %v", err2)
		}
		return "", err
	}
	_, err = r.db.Exec(ctx, `UPDATE backup_status SET last_success_at = now(), last_object = $1, last_size = $2, last_error = NULL, last_error_at = NULL`, name, size)
	return name, err
}

// claim reports whether a backup is due and, if so, marks it started, so
// that no other webapp starts one too.
func (r *Runner) claim(ctx context.Context) (bool, error) {
	due := false
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, int64(lockKey)).Scan(&locked); err != nil || !locked {
			return err
		}
		err := tx.QueryRow(ctx, `
			SELECT (last_success_at IS NULL OR last_success_at <= now() - $1::interval)
			   AND (last_attempt_at IS NULL OR last_attempt_at <= now() - $2::interval)
			  FROM backup_status`, r.interval, retryAfter).Scan(&due)
		if err != nil || !due {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE backup_status SET last_attempt_at = now()`)
		return err
	})
	return due, err
}

// Now backs up immediately, whether or not one is due, returning the
// object's name and size.
func (r *Runner) Now(ctx context.Context) (string, int, error) {
	f, err := Export(ctx, r.db)
	if err != nil {
		return "", 0, fmt.Errorf("exporting: %w", err)
	}
	data, err := Encode(f)
	if err != nil {
		return "", 0, err
	}
	name := ObjectName(r.prefix, f.Created)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := r.bucket.Put(ctx, name, data); err != nil {
		return "", 0, fmt.Errorf("uploading %s: %w", name, err)
	}
	return name, len(data), nil
}

// Status is the last backup's outcome.
type Status struct {
	LastAttempt, LastSuccess *time.Time
	LastObject               string
	LastSize                 int64
	LastError                string
	LastErrorAt              *time.Time
}

func GetStatus(ctx context.Context, db *pgxpool.Pool) (Status, error) {
	var s Status
	var obj, msg *string
	var size *int64
	err := db.QueryRow(ctx, `SELECT last_attempt_at, last_success_at, last_object, last_size, last_error, last_error_at FROM backup_status`).
		Scan(&s.LastAttempt, &s.LastSuccess, &obj, &size, &msg, &s.LastErrorAt)
	if obj != nil {
		s.LastObject = *obj
	}
	if size != nil {
		s.LastSize = *size
	}
	if msg != nil {
		s.LastError = *msg
	}
	return s, err
}

// Latest is the newest backup under prefix, or "" if there are none.
func Latest(ctx context.Context, b Bucket, prefix string) (string, error) {
	objs, err := b.List(ctx, prefix)
	if err != nil {
		return "", err
	}
	for i := len(objs) - 1; i >= 0; i-- {
		if strings.HasSuffix(objs[i].Name, ".json.gz") {
			return objs[i].Name, nil
		}
	}
	return "", nil
}
