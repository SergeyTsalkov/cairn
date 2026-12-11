package groups

import (
	"context"
	"sort"
	"testing"

	"github.com/logwatcher/logserver/internal/testdb"
)

func TestParseInclude(t *testing.T) {
	got, err := ParseInclude(" Web-*, db?, , web-* ,")
	if err != nil || len(got) != 2 || got[0] != "web-*" || got[1] != "db?" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, bad := range []string{"*", "?", "**", "web, *?"} {
		if _, err := ParseInclude(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

// Patterns are shell globs: * and ? are wildcards, everything else literal,
// including SQL's own wildcards _ and %, and case doesn't matter.
func TestPatternMembers(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	var acct int64
	pool.QueryRow(ctx, `INSERT INTO accounts (name) VALUES ('Acme') RETURNING id`).Scan(&acct)
	for _, n := range []string{"web_01", "webx01", "web-01", "db1", "db12", "50%off", "500ff"} {
		pool.Exec(ctx, `INSERT INTO systems (account_id, name) VALUES ($1, $2)`, acct, n)
	}
	st := NewStore(pool)
	for pattern, want := range map[string][]string{
		"web_01": {"web_01"},
		"WEB?01": {"web-01", "web_01", "webx01"},
		"db?":    {"db1"},
		"db*":    {"db1", "db12"},
		"50%*":   {"50%off"},
	} {
		id, err := st.Save(ctx, acct, 0, "g "+pattern, []string{pattern}, nil)
		if err != nil {
			t.Fatal(err)
		}
		list, total, err := st.Systems(ctx, acct, id, "", 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, s := range list {
			names = append(names, s.Name)
		}
		sort.Strings(names) // the database's collation decides its order
		sort.Strings(want)
		if total != len(want) || len(names) != len(want) {
			t.Errorf("%s: got %v, want %v", pattern, names, want)
			continue
		}
		for i := range want {
			if names[i] != want[i] {
				t.Errorf("%s: got %v, want %v", pattern, names, want)
				break
			}
		}
	}
}
