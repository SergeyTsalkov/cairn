// Package backup exports Cairn's settings (accounts, logins, systems,
// groups, intakes, saved searches, alerts; not logs) to a file, restores
// one into an empty database, and uploads them to an S3-compatible bucket
// on a schedule.
package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Format names the file format, in case it ever needs to change.
const Format = "cairn-settings-1"

// Tables are the settings tables, parents before children (the order
// they're restored in). Logs, usage counts, intake status and deletions in
// progress aren't settings and aren't backed up, nor are events dismissed
// one by one from Watch pages, which matter for days at most.
// log_backup_days records which days' logs were uploaded, so a restored
// server doesn't upload them again.
var Tables = []string{
	"accounts", "log_backup_configs", "log_backup_days", "logins", "groups", "systems", "system_ip", "group_system",
	"intakes", "log_filters", "log_filter_intakes", "saved_searches", "alerts", "watched_searches",
}

// oldTables are settings tables that later migrations replaced. Backups from
// before then have them, and restore into the schema of their time. A
// migration that drops a settings table must add it here, or Restore will
// refuse those backups.
var oldTables = []string{"intake_filters"}

func allTables() []string { return append(slices.Clone(Tables), oldTables...) }

// File is a backup: the settings tables as JSON rows.
type File struct {
	Format  string    `json:"format"`
	Created time.Time `json:"created"`
	// Schema is the migration version of the database it came from; it can
	// only be restored into a database at the same version.
	Schema int64 `json:"schema"`
	// LastEventID is the highest log event id issued. Alerts remember the
	// last event they checked by id, so a restored database must issue ids
	// above it.
	LastEventID int64                      `json:"last_event_id"`
	Tables      map[string]json.RawMessage `json:"tables"`
}

// Rows is how many rows each table has.
func (f *File) Rows() (map[string]int, error) {
	out := map[string]int{}
	for t, raw := range f.Tables {
		var rows []json.RawMessage
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, fmt.Errorf("table %s: %w", t, err)
		}
		out[t] = len(rows)
	}
	return out, nil
}

// SchemaVersion is the database's current migration version.
func SchemaVersion(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT coalesce(max(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&v)
	return v, err
}

// Export reads the settings in one consistent snapshot.
func Export(ctx context.Context, db *pgxpool.Pool) (*File, error) {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	f := &File{Format: Format, Tables: map[string]json.RawMessage{}}
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&f.Created); err != nil {
		return nil, err
	}
	f.Created = f.Created.UTC()
	if f.Schema, err = SchemaVersion(ctx, tx); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM syslog_events_id_seq`).Scan(&f.LastEventID); err != nil {
		return nil, err
	}
	for _, t := range allTables() {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, t).Scan(&exists); err != nil || !exists {
			if err != nil {
				return nil, err
			}
			continue // an older schema, or a newer one for an old table
		}
		var rows []byte
		// Sorted by every column, so identical settings give identical files.
		err := tx.QueryRow(ctx, fmt.Sprintf(
			`SELECT coalesce(json_agg(t ORDER BY t), '[]') FROM %s t`, pgx.Identifier{t}.Sanitize())).Scan(&rows)
		if err != nil {
			return nil, fmt.Errorf("exporting %s: %w", t, err)
		}
		f.Tables[t] = rows
	}
	return f, tx.Commit(ctx)
}

// Encode writes f as gzipped JSON.
func Encode(f *File) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	enc := json.NewEncoder(zw)
	if err := enc.Encode(f); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Decode reads a file written by Encode.
func Decode(data []byte) (*File, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("not a Cairn settings backup (%w)", err)
	}
	raw, err := io.ReadAll(io.LimitReader(zr, 1<<30))
	if err != nil {
		return nil, fmt.Errorf("reading backup: %w", err)
	}
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("not a Cairn settings backup (%w)", err)
	}
	if f.Format != Format {
		return nil, fmt.Errorf("not a Cairn settings backup (format %q)", f.Format)
	}
	// Backups from older schemas lack newer tables.
	if _, ok := f.Tables["accounts"]; !ok {
		return nil, fmt.Errorf("backup is missing table accounts")
	}
	return &f, nil
}

// ErrNotEmpty is returned when restoring into a database that already has
// settings.
var ErrNotEmpty = errors.New("database already has settings")

// Restore loads f into an empty database at the same migration version,
// all or nothing.
func Restore(ctx context.Context, db *pgxpool.Pool, f *File) error {
	if unknown := f.unknownTables(); len(unknown) > 0 {
		return fmt.Errorf("the backup has tables this version of Cairn doesn't know (%s), so restoring it would lose them: "+
			"is it from a newer version?", strings.Join(unknown, ", "))
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var migrated bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('goose_db_version') IS NOT NULL`).Scan(&migrated); err != nil {
			return err
		}
		if !migrated {
			return fmt.Errorf("the database has no tables yet: run \"cairnctl migrate up-to %d\" first", f.Schema)
		}
		v, err := SchemaVersion(ctx, tx)
		if err != nil {
			return err
		}
		if v != f.Schema {
			return fmt.Errorf("the backup is from schema version %d but the database is at version %d: "+
				"restore into an empty database migrated with \"cairnctl migrate up-to %d\", then run \"cairnctl migrate up\"",
				f.Schema, v, f.Schema)
		}
		var nonEmpty []string
		for _, t := range f.tables() {
			var any bool
			if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT FROM %s)`, pgx.Identifier{t}.Sanitize())).Scan(&any); err != nil {
				return err
			}
			if any {
				nonEmpty = append(nonEmpty, t)
			}
		}
		if len(nonEmpty) > 0 {
			return fmt.Errorf("%w (%s): restore into an empty database", ErrNotEmpty, strings.Join(nonEmpty, ", "))
		}
		for _, t := range f.tables() {
			id := pgx.Identifier{t}.Sanitize()
			_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s SELECT * FROM json_populate_recordset(NULL::%s, $1)`, id, id), string(f.Tables[t]))
			if err != nil {
				return fmt.Errorf("restoring %s: %w", t, err)
			}
		}
		// Carry on numbering after the restored rows.
		for _, t := range f.tables() {
			var seq *string
			err := tx.QueryRow(ctx, `
				SELECT pg_get_serial_sequence(quote_ident($1), 'id') FROM information_schema.columns
				 WHERE table_schema = 'public' AND table_name = $1 AND column_name = 'id'`, t).Scan(&seq)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && seq == nil) {
				continue
			}
			if err != nil {
				return err
			}
			id := pgx.Identifier{t}.Sanitize()
			if _, err := tx.Exec(ctx, fmt.Sprintf(`SELECT setval($1, coalesce(max(id), 1), max(id) IS NOT NULL) FROM %s`, id), *seq); err != nil {
				return fmt.Errorf("resetting %s ids: %w", t, err)
			}
		}
		if f.LastEventID > 0 {
			_, err = tx.Exec(ctx, `SELECT setval('syslog_events_id_seq', greatest($1, (SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM syslog_events_id_seq)))`, f.LastEventID)
		}
		return err
	})
}

func newGzip(w io.Writer) *gzip.Writer { return gzip.NewWriter(w) }

// unknownTables is the tables in f that Restore wouldn't know to load.
func (f *File) unknownTables() []string {
	var out []string
	for t := range f.Tables {
		if !slices.Contains(allTables(), t) {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

// tables is the settings tables in f, in restore order.
func (f *File) tables() []string {
	var out []string
	for _, t := range allTables() {
		if _, ok := f.Tables[t]; ok {
			out = append(out, t)
		}
	}
	return out
}
