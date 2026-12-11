// Package db opens Postgres connections.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// Open connects a pgx pool and verifies the connection.
func Open(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("db config: %w", err)
	}
	// Pin sessions to UTC so timezone-less timestamps (e.g. goose's bookkeeping)
	// mean the same thing regardless of the server's TimeZone setting.
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	// Always plan queries for their actual values. Prepared statements are
	// cached, and after a few runs Postgres may switch to a generic plan that
	// can't see the search text or severity; for searches that was up to
	// 600x slower (a 2-letter word: 16 ms planned for it, 10 s generic).
	// Planning these queries takes well under a millisecond.
	cfg.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_custom_plan"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("db config: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db connect: %w", err)
	}
	return pool, nil
}

// SQL wraps a pool as a database/sql handle, for libraries (like goose) that need one.
// Closing the returned handle does not close the pool.
func SQL(pool *pgxpool.Pool) *sql.DB {
	return stdlib.OpenDBFromPool(pool)
}
