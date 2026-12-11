package usage

import (
	"context"
	"testing"
	"time"

	"cairn/internal/testdb"
)

func TestUsage(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	q := func(sql string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	acme := q(`INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`)
	globex := q(`INSERT INTO accounts (name) VALUES ('Globex') RETURNING id`)
	web := q(`INSERT INTO systems (account_id, name) VALUES ($1, 'web-01') RETURNING id`, acme)
	db := q(`INSERT INTO systems (account_id, name) VALUES ($1, 'db-01') RETURNING id`, acme)
	gx := q(`INSERT INTO systems (account_id, name) VALUES ($1, 'gx-01') RETURNING id`, globex)
	const removed = 999 // a deleted system's past usage

	// Now: Dec 11, 2026, 12:00 in Chicago (18:00 UTC).
	chicago, _ := time.LoadLocation("America/Chicago")
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, chicago)
	add := func(acct, sys int64, hour time.Time, events, bytes int64) {
		q(`INSERT INTO usage_hourly (account_id, system_id, hour, events, bytes) VALUES ($1, $2, $3, $4, $5) RETURNING 1`,
			acct, sys, hour, events, bytes)
	}
	utc := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, time.UTC) }
	add(acme, web, utc(11, 17), 10, 1000)
	add(acme, db, utc(11, 17), 5, 3000)
	// 03:00 UTC on the 11th is still the 10th in Chicago.
	add(acme, web, utc(11, 3), 1, 100)
	add(acme, removed, utc(9, 12), 2, 200)
	add(acme, web, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), 7, 700)
	add(globex, gx, utc(11, 17), 1000, 1_000_000)

	s := NewStore(pool)
	days, err := s.Daily(ctx, acme, chicago, 3, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []Total{{2, 200}, {1, 100}, {15, 4000}} // Dec 9, 10, 11 in Chicago
	if len(days) != 3 || days[0].Date.Format("Jan 2") != "Dec 9" || days[2].Date.Location() != chicago {
		t.Fatalf("days: %+v", days)
	}
	for i, d := range days {
		if d.Total != want[i] {
			t.Errorf("%s: %+v, want %+v", d.Date.Format("Jan 2"), d.Total, want[i])
		}
	}

	list, total, err := s.BySystem(ctx, acme, utc(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if total != (Total{18, 4300}) || len(list) != 3 {
		t.Fatalf("by system: %+v, total %+v", list, total)
	}
	if list[0].Name != "db-01" || list[1].Name != "web-01" || list[2].Name != "" || list[2].SystemID != removed {
		t.Errorf("order or names: %+v", list)
	}
	if s := list[0].Share; s < 0.697 || s > 0.698 {
		t.Errorf("db-01 share %v", s)
	}

	months, err := s.Monthly(ctx, acme)
	if err != nil {
		t.Fatal(err)
	}
	if len(months) != 2 || months[0].Month != utc(1, 0) || months[0].Total != (Total{18, 4300}) || months[1].Total != (Total{7, 700}) {
		t.Errorf("months: %+v", months)
	}
	if since, _ := s.Since(ctx, acme); !since.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("since %v", since)
	}
	if since, _ := s.Since(ctx, q(`INSERT INTO accounts (name) VALUES ('Empty') RETURNING id`)); !since.IsZero() {
		t.Errorf("empty account since %v", since)
	}
}
