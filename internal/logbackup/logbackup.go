// Package logbackup uploads each account's logs, one text file per UTC day,
// to the account's own S3-compatible bucket. Days are uploaded once, two
// hours after they end; Cairn never deletes or replaces them.
package logbackup

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/backup"
	"cairn/internal/config"
)

// Delay is how long after a day ends (UTC) its logs are uploaded, so that
// logs stored late, after a database outage, are included.
const Delay = 2 * time.Hour

// Config is where an account's logs go.
type Config struct {
	AccountID       int64
	Active          bool
	Endpoint        string
	Region          string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	Prefix          string
	FirstDay        time.Time // midnight UTC
	UpdatedAt       time.Time
}

// ObjectName is where a day's logs go: <prefix>2026/12/2026-12-11.log.gz.
func ObjectName(prefix string, day time.Time) string {
	return prefix + day.Format("2006/01/2006-01-02") + ".log.gz"
}

// TestObject is what "Test connection" writes, replacing it each time.
func TestObject(prefix string) string { return prefix + "cairn-connection-test.txt" }

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// Check validates c and tidies it: trims spaces, fills defaults, and makes
// the prefix end in "/". The secret may be empty when keeping a saved one.
func (c *Config) Check() error {
	c.Endpoint = strings.TrimRight(strings.TrimSpace(c.Endpoint), "/")
	c.Region = strings.TrimSpace(c.Region)
	c.Bucket = strings.TrimSpace(c.Bucket)
	c.AccessKeyID = strings.TrimSpace(c.AccessKeyID)
	c.SecretAccessKey = strings.TrimSpace(c.SecretAccessKey)
	c.Prefix = strings.TrimLeft(strings.TrimSpace(c.Prefix), "/")
	if c.Region == "" {
		c.Region = "auto"
	}
	if c.Prefix != "" && !strings.HasSuffix(c.Prefix, "/") {
		c.Prefix += "/"
	}
	u, err := url.Parse(c.Endpoint)
	keyErr := config.CheckAccessKey(c.AccessKeyID, c.SecretAccessKey)
	switch {
	case c.Endpoint == "":
		return errors.New("Enter the bucket's endpoint.")
	case err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.RawQuery != "":
		return errors.New("The endpoint should be a URL like https://<account id>.r2.cloudflarestorage.com, without the bucket name.")
	case !bucketName.MatchString(c.Bucket):
		return errors.New("Enter the bucket's name: 3 to 63 lowercase letters, digits, dots and dashes.")
	case c.AccessKeyID == "":
		return errors.New("Enter the access key ID.")
	case errors.Is(keyErr, config.ErrKeysSame):
		return errors.New("The access key ID and secret access key are the same. They should be two different values.")
	case keyErr != nil:
		return errors.New("The access key ID can only contain letters, digits, dots, dashes and underscores. Check that it isn't the secret or another kind of token.")
	case strings.ContainsAny(c.Prefix, "\\\x00") || strings.Contains(c.Prefix, "//"):
		return errors.New("The prefix can't contain backslashes or empty folders (//).")
	}
	return nil
}

// Open opens c's bucket.
func (c Config) Open() (*backup.S3, error) {
	return backup.OpenS3(c.Endpoint, c.Region, c.Bucket, c.AccessKeyID, c.SecretAccessKey)
}

// SameDestination reports whether c and d upload to the same place.
func (c Config) SameDestination(d Config) bool {
	return c.Endpoint == d.Endpoint && c.Bucket == d.Bucket && c.Prefix == d.Prefix
}

// TestConnection writes TestObject, proving the key can write there.
func TestConnection(ctx context.Context, c Config) (string, error) {
	b, err := c.Open()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	name := TestObject(c.Prefix)
	msg := "Cairn connection test, " + time.Now().UTC().Format(time.RFC3339) + "\n"
	return name, b.PutStream(ctx, name, strings.NewReader(msg), int64(len(msg)), "text/plain")
}

// Store keeps accounts' log backup settings and history.
type Store struct{ db *pgxpool.Pool }

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

const configCols = `account_id, active, endpoint, region, bucket, access_key_id, secret_access_key, prefix, first_day, updated_at`

func scanConfig(r pgx.Row) (*Config, error) {
	var c Config
	err := r.Scan(&c.AccountID, &c.Active, &c.Endpoint, &c.Region, &c.Bucket, &c.AccessKeyID, &c.SecretAccessKey, &c.Prefix, &c.FirstDay, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	c.FirstDay = c.FirstDay.UTC()
	return &c, err
}

// Get returns the account's settings, or nil if it has none.
func (s *Store) Get(ctx context.Context, accountID int64) (*Config, error) {
	return scanConfig(s.db.QueryRow(ctx, `SELECT `+configCols+` FROM log_backup_configs WHERE account_id = $1`, accountID))
}

// Save stores c (already Checked). An empty secret keeps the saved one.
// New settings, or a new destination, start from today: earlier days can
// be added with Backfill.
func (s *Store) Save(ctx context.Context, c Config) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		old, err := scanConfig(tx.QueryRow(ctx, `SELECT `+configCols+` FROM log_backup_configs WHERE account_id = $1 FOR UPDATE`, c.AccountID))
		if err != nil {
			return err
		}
		if c.SecretAccessKey == "" {
			if old == nil {
				return errors.New("Enter the secret access key.")
			}
			c.SecretAccessKey = old.SecretAccessKey
		}
		if old != nil && old.SameDestination(c) {
			_, err = tx.Exec(ctx, `UPDATE log_backup_configs SET endpoint = $2, region = $3, bucket = $4, access_key_id = $5,
				secret_access_key = $6, prefix = $7, updated_at = now() WHERE account_id = $1`,
				c.AccountID, c.Endpoint, c.Region, c.Bucket, c.AccessKeyID, c.SecretAccessKey, c.Prefix)
			return err
		}
		// Somewhere new: start afresh.
		if _, err := tx.Exec(ctx, `DELETE FROM log_backup_days WHERE account_id = $1`, c.AccountID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO log_backup_configs (account_id, endpoint, region, bucket, access_key_id, secret_access_key, prefix, first_day)
			VALUES ($1, $2, $3, $4, $5, $6, $7, (now() AT TIME ZONE 'UTC')::date)
			ON CONFLICT (account_id) DO UPDATE SET active = true, endpoint = $2, region = $3, bucket = $4, access_key_id = $5,
			   secret_access_key = $6, prefix = $7, first_day = excluded.first_day, updated_at = now()`,
			c.AccountID, c.Endpoint, c.Region, c.Bucket, c.AccessKeyID, c.SecretAccessKey, c.Prefix)
		return err
	})
}

// SetActive pauses or resumes uploads. Days missed while paused are
// uploaded on resuming, if their logs are still stored.
func (s *Store) SetActive(ctx context.Context, accountID int64, active bool) error {
	_, err := s.db.Exec(ctx, `UPDATE log_backup_configs SET active = $2, updated_at = now() WHERE account_id = $1`, accountID, active)
	return err
}

// Remove deletes the account's settings and upload history. Files already
// uploaded stay in the bucket.
func (s *Store) Remove(ctx context.Context, accountID int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM log_backup_days WHERE account_id = $1`, accountID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM log_backup_configs WHERE account_id = $1`, accountID)
		return err
	})
}

// OldestStored is the UTC day of the account's oldest stored log, or zero.
func (s *Store) OldestStored(ctx context.Context, accountID int64) (time.Time, error) {
	var t *time.Time
	err := s.db.QueryRow(ctx, `SELECT min(received_at) FROM syslog_events WHERE account_id = $1`, accountID).Scan(&t)
	if err != nil || t == nil {
		return time.Time{}, err
	}
	return t.UTC().Truncate(24 * time.Hour), nil
}

// Backfill uploads earlier days too, back to the oldest log still stored.
// It reports the new first day.
func (s *Store) Backfill(ctx context.Context, accountID int64) (time.Time, error) {
	oldest, err := s.OldestStored(ctx, accountID)
	if err != nil || oldest.IsZero() {
		return time.Time{}, err
	}
	_, err = s.db.Exec(ctx, `UPDATE log_backup_configs SET first_day = least(first_day, $2), updated_at = now() WHERE account_id = $1`, accountID, oldest)
	return oldest, err
}

// Day is one day's upload, or the attempts at one.
type Day struct {
	Day         time.Time
	Object      string
	Events      int64
	Bytes       int64
	UploadedAt  *time.Time
	Attempts    int
	AttemptedAt *time.Time
	Error       string
}

// Days returns the account's most recent days, newest first.
func (s *Store) Days(ctx context.Context, accountID int64, limit int) ([]Day, error) {
	rows, err := s.db.Query(ctx, `
		SELECT day, coalesce(object, ''), coalesce(events, 0), coalesce(bytes, 0), uploaded_at, attempts, attempted_at, coalesce(error, '')
		  FROM log_backup_days WHERE account_id = $1 ORDER BY day DESC LIMIT $2`, accountID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Day, error) {
		var d Day
		err := r.Scan(&d.Day, &d.Object, &d.Events, &d.Bytes, &d.UploadedAt, &d.Attempts, &d.AttemptedAt, &d.Error)
		d.Day = d.Day.UTC()
		return d, err
	})
}

// Pending counts the days from first day through the last finished one
// that haven't been uploaded yet.
func (s *Store) Pending(ctx context.Context, c *Config) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `
		SELECT count(*) FROM generate_series($2::date, (now() AT TIME ZONE 'UTC' - $3::interval - interval '1 day')::date, interval '1 day') d
		 WHERE NOT EXISTS (SELECT FROM log_backup_days b WHERE b.account_id = $1 AND b.day = d::date AND b.uploaded_at IS NOT NULL)`,
		c.AccountID, c.FirstDay, Delay).Scan(&n)
	return n, err
}

// WriteDay writes the account's logs for a UTC day to w as text lines, in
// the viewer's format, oldest first:
//
//	Dec 11 15:04:05 web-01 sshd: Accepted publickey for deploy
//
// Line breaks within a message are written as \n (and \r).
func WriteDay(ctx context.Context, db *pgxpool.Pool, accountID int64, day time.Time, w io.Writer) (int64, error) {
	rows, err := db.Query(ctx, `
		SELECT e.received_at, coalesce(s.name, e.hostname, '-'), coalesce(e.app_name, ''), e.message
		  FROM syslog_events e LEFT JOIN systems s ON s.id = e.system_id
		 WHERE e.account_id = $1 AND e.received_at >= $2 AND e.received_at < $3
		 ORDER BY e.received_at, e.id`, accountID, day, day.AddDate(0, 0, 1))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	bw := bufio.NewWriterSize(w, 64<<10)
	esc := strings.NewReplacer("\r", `\r`, "\n", `\n`)
	var n int64
	var at time.Time
	var host, app, msg string
	for rows.Next() {
		if err := rows.Scan(&at, &host, &app, &msg); err != nil {
			return n, err
		}
		bw.WriteString(at.UTC().Format("Jan 02 15:04:05"))
		bw.WriteByte(' ')
		bw.WriteString(host)
		bw.WriteByte(' ')
		if app != "" {
			bw.WriteString(app)
			bw.WriteString(": ")
		}
		esc.WriteString(bw, msg)
		if err := bw.WriteByte('\n'); err != nil {
			return n, err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	return n, bw.Flush()
}

// Worker uploads due days for every account with log backups on. Several
// webapps can each run one.
type Worker struct {
	db    *pgxpool.Pool
	store *Store
	// Check is how often to look for due days.
	Check time.Duration
	// open opens an account's bucket (replaced in tests).
	open func(Config) (putter, error)
}

type putter interface {
	PutStream(ctx context.Context, name string, r io.Reader, size int64, contentType string) error
}

func NewWorker(db *pgxpool.Pool) *Worker {
	return &Worker{db: db, store: NewStore(db), Check: time.Minute,
		open: func(c Config) (putter, error) { return c.Open() }}
}

func (w *Worker) Run(ctx context.Context) {
	t := time.NewTicker(w.Check)
	defer t.Stop()
	for {
		if _, err := w.Step(ctx); err != nil && ctx.Err() == nil {
			log.Printf("log backups: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Step uploads every due day it can, oldest first, reporting how many days
// it handled. One account's failure doesn't hold up the others.
func (w *Worker) Step(ctx context.Context) (int, error) {
	rows, err := w.db.Query(ctx, `SELECT `+configCols+` FROM log_backup_configs WHERE active ORDER BY account_id`)
	if err != nil {
		return 0, err
	}
	configs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Config, error) { return scanConfig(r) })
	if err != nil {
		return 0, err
	}
	done := 0
	for _, c := range configs {
		for ctx.Err() == nil {
			day, ok, err := w.claim(ctx, c)
			if err != nil {
				return done, err
			}
			if !ok {
				break
			}
			done++
			if err := w.upload(ctx, c, day); err != nil {
				log.Printf("log backups: account %d, %s: %v", c.AccountID, day.Format("2006-01-02"), err)
				break // retried later
			}
		}
	}
	return done, nil
}

// claim picks the account's oldest due day and marks it attempted, so no
// other webapp takes it. A recent failure holds the account back: after
// the nth failure in a row, the next try is n×5 minutes later (up to an
// hour).
func (w *Worker) claim(ctx context.Context, c *Config) (time.Time, bool, error) {
	var day time.Time
	found := false
	err := pgx.BeginFunc(ctx, w.db, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(1279, $1::int)`, c.AccountID).Scan(&locked); err != nil || !locked {
			return err
		}
		var waiting bool
		err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM log_backup_days WHERE account_id = $1 AND uploaded_at IS NULL
			                  AND attempted_at > now() - least(attempts, 12) * interval '5 minutes')`, c.AccountID).Scan(&waiting)
		if err != nil || waiting {
			return err
		}
		err = tx.QueryRow(ctx, `
			SELECT d::date FROM generate_series($2::date, (now() AT TIME ZONE 'UTC' - $3::interval - interval '1 day')::date, interval '1 day') d
			 WHERE NOT EXISTS (SELECT FROM log_backup_days b WHERE b.account_id = $1 AND b.day = d::date AND b.uploaded_at IS NOT NULL)
			 ORDER BY d LIMIT 1`, c.AccountID, c.FirstDay, Delay).Scan(&day)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		day = day.UTC()
		_, err = tx.Exec(ctx, `
			INSERT INTO log_backup_days (account_id, day, attempts, attempted_at) VALUES ($1, $2, 1, now())
			ON CONFLICT (account_id, day) DO UPDATE SET attempts = log_backup_days.attempts + 1, attempted_at = now()`,
			c.AccountID, day)
		return err
	})
	return day, found, err
}

// upload writes the day's file and uploads it, recording the outcome.
func (w *Worker) upload(ctx context.Context, c *Config, day time.Time) error {
	name, events, size, err := w.write(ctx, c, day)
	if err != nil {
		if _, err2 := w.db.Exec(ctx, `UPDATE log_backup_days SET error = $3 WHERE account_id = $1 AND day = $2`,
			c.AccountID, day, err.Error()); err2 != nil {
			log.Printf("log backups: recording failure: %v", err2)
		}
		return err
	}
	var object any
	if events > 0 {
		object = name
	}
	_, err = w.db.Exec(ctx, `
		UPDATE log_backup_days SET object = $3, events = $4, bytes = $5, uploaded_at = now(), error = NULL, attempts = 0
		 WHERE account_id = $1 AND day = $2`, c.AccountID, day, object, events, size)
	return err
}

func (w *Worker) write(ctx context.Context, c *Config, day time.Time) (string, int64, int64, error) {
	tmp, err := os.CreateTemp("", "cairn-logs-*.gz")
	if err != nil {
		return "", 0, 0, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	zw := gzip.NewWriter(tmp)
	events, err := WriteDay(ctx, w.db, c.AccountID, day, zw)
	if err != nil {
		return "", 0, 0, fmt.Errorf("reading logs: %w", err)
	}
	if err := zw.Close(); err != nil {
		return "", 0, 0, err
	}
	if events == 0 {
		return "", 0, 0, nil // nothing to upload
	}
	size, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		return "", 0, 0, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return "", 0, 0, err
	}
	b, err := w.open(*c)
	if err != nil {
		return "", 0, 0, err
	}
	name := ObjectName(c.Prefix, day)
	uctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := b.PutStream(uctx, name, tmp, size, "application/gzip"); err != nil {
		return "", 0, 0, fmt.Errorf("uploading %s: %w", name, err)
	}
	return name, events, size, nil
}
