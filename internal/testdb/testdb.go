// Package testdb gives integration tests a freshly migrated database.
//
// Set LOGSERVER_TEST_DSN to a database whose name ends in "_test"; it is wiped
// on every call. Tests are skipped when the variable is unset.
package testdb

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/logwatcher/logserver/internal/db"
	"github.com/logwatcher/logserver/internal/migrations"
)

func New(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("LOGSERVER_TEST_DSN")
	if dsn == "" {
		t.Skip("LOGSERVER_TEST_DSN not set; skipping database test")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	var name string
	if err := pool.QueryRow(ctx, "SELECT current_database()").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(name, "_test") {
		t.Fatalf("refusing to wipe database %q: test database name must end in _test", name)
	}
	if _, err := pool.Exec(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public;"); err != nil {
		t.Fatal(err)
	}
	sqlDB := db.SQL(pool)
	defer sqlDB.Close()
	if err := migrations.Up(ctx, sqlDB, io.Discard); err != nil {
		t.Fatal(err)
	}
	return pool
}

// Pool connects to the test database without wiping it, for tests that need
// a second handle onto a database New already prepared.
func Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("LOGSERVER_TEST_DSN")
	if dsn == "" {
		t.Skip("LOGSERVER_TEST_DSN not set; skipping database test")
	}
	pool, err := db.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
