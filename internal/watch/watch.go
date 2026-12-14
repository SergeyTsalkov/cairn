// Package watch keeps each login's Watch page: the saved searches it
// watches, how far it has seen their matches, and what it has dismissed.
//
// An event on the page is new if a watched search it matches has seen_upto
// below its id. It's hidden if every watched search it matches has
// dismissed_upto at or above its id ("Dismiss all"), or if it was dismissed
// on its own. Both markers only ever move forward, and never past an event
// the page has shown, so nothing unseen is marked seen or dismissed.
package watch

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/events"
	"cairn/internal/query"
)

// Days are the lookback windows a Watch page can have; DefaultDays is used
// until a login picks one.
var Days = []int{1, 3, 7, 14}

const DefaultDays = 7

// ValidDays reports whether d is one of Days.
func ValidDays(d int) bool {
	for _, x := range Days {
		if x == d {
			return true
		}
	}
	return false
}

var ErrNotFound = errors.New("event not found")

// Watched is a saved search on a login's Watch page.
type Watched struct {
	SearchID      int64
	Name          string
	GroupID       *int64 // nil: all systems
	GroupName     string
	Query         string
	SeenUpto      int64
	DismissedUpto int64
}

type Store struct{ db *pgxpool.Pool }

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// List returns the searches a login watches, by name.
func (s *Store) List(ctx context.Context, loginID int64) ([]Watched, error) {
	rows, err := s.db.Query(ctx, `
		SELECT s.id, s.name, s.group_id, coalesce(g.name, ''), s.query, w.seen_upto, w.dismissed_upto
		  FROM watched_searches w
		  JOIN saved_searches s ON s.id = w.search_id AND s.account_id = w.account_id
		  LEFT JOIN groups g ON g.id = s.group_id
		 WHERE w.login_id = $1
		 ORDER BY lower(s.name), s.id`, loginID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Watched, error) {
		var w Watched
		err := r.Scan(&w.SearchID, &w.Name, &w.GroupID, &w.GroupName, &w.Query, &w.SeenUpto, &w.DismissedUpto)
		return w, err
	})
}

// Set adds a search to a login's Watch page, or takes it off. A search
// added counts its existing matches as seen. The search must belong to the
// login's account.
func (s *Store) Set(ctx context.Context, accountID, loginID, searchID int64, on bool) error {
	if !on {
		_, err := s.db.Exec(ctx, `DELETE FROM watched_searches WHERE login_id = $1 AND search_id = $2`, loginID, searchID)
		return err
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO watched_searches (login_id, account_id, search_id, seen_upto)
		VALUES ($1, $2, $3, `+newestID+`)
		ON CONFLICT DO NOTHING`, loginID, accountID, searchID)
	return err
}

// newestID is the highest event id handed out so far.
const newestID = `(SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM syslog_events_id_seq)`

// NewestID returns the highest event id handed out so far, in any account.
func (s *Store) NewestID(ctx context.Context) (int64, error) {
	var id int64
	err := s.db.QueryRow(ctx, `SELECT `+newestID).Scan(&id)
	return id, err
}

// MarkSeen marks everything up to event upto as seen, for all of a login's
// watched searches.
func (s *Store) MarkSeen(ctx context.Context, loginID, upto int64) error {
	_, err := s.db.Exec(ctx, `UPDATE watched_searches SET seen_upto = greatest(seen_upto, least($2, `+newestID+`))
		WHERE login_id = $1`, loginID, upto)
	return err
}

// DismissAll hides everything up to event upto, for all of a login's
// watched searches.
func (s *Store) DismissAll(ctx context.Context, loginID, upto int64) error {
	_, err := s.db.Exec(ctx, `UPDATE watched_searches SET dismissed_upto = greatest(dismissed_upto, least($2, `+newestID+`))
		WHERE login_id = $1`, loginID, upto)
	return err
}

// Dismiss hides one event from a login's Watch page. The event must belong
// to the account; it's found by its cursor, which lets the lookup use the
// time index.
func (s *Store) Dismiss(ctx context.Context, accountID, loginID int64, at events.Cursor) error {
	tag, err := s.db.Exec(ctx, `
		INSERT INTO watch_dismissed (login_id, event_id, received_at)
		SELECT $1, e.id, e.received_at FROM syslog_events e
		 WHERE e.account_id = $2 AND e.received_at = $3 AND e.id = $4
		ON CONFLICT DO NOTHING`, loginID, accountID, at.At, at.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var ok bool
		if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM watch_dismissed WHERE login_id = $1 AND event_id = $2)`,
			loginID, at.ID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
	}
	// Forget dismissals older than any Watch page shows.
	_, err = s.db.Exec(ctx, `DELETE FROM watch_dismissed WHERE login_id = $1 AND received_at < $2`,
		loginID, time.Now().Add(-time.Duration(Days[len(Days)-1]+1)*24*time.Hour))
	return err
}

// Dismissed returns the events a login dismissed one by one, received
// since a time.
func (s *Store) Dismissed(ctx context.Context, loginID int64, since time.Time) ([]int64, error) {
	rows, err := s.db.Query(ctx, `SELECT event_id FROM watch_dismissed WHERE login_id = $1 AND received_at >= $2 ORDER BY 1`,
		loginID, since)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// Filter selects the events a Watch page shows: matches of any watched
// search not dismissed, or with newOnly, only the new ones.
func Filter(accountID int64, list []Watched, dismissed []int64, newOnly bool) events.Filter {
	f := events.Filter{AccountID: accountID, Any: []events.Branch{}, ExcludeIDs: dismissed}
	for _, w := range list {
		b, ok := w.branch()
		if !ok {
			continue
		}
		if newOnly && w.SeenUpto > b.AfterID {
			b.AfterID = w.SeenUpto
		}
		f.Any = append(f.Any, b)
	}
	return f
}

// branch is the part of a Watch filter for one search. A query that no
// longer parses (saved searches are checked when saved) matches nothing.
func (w Watched) branch() (events.Branch, bool) {
	n, err := query.Parse(w.Query)
	if err != nil {
		return events.Branch{}, false
	}
	b := events.Branch{Search: n, AfterID: w.DismissedUpto}
	if w.GroupID != nil {
		b.GroupID = *w.GroupID
	}
	return b, true
}

// Count counts the new events on a login's Watch page, up to limit, looking
// back days.
func (s *Store) Count(ctx context.Context, accountID, loginID int64, days, limit int) (int, error) {
	list, err := s.List(ctx, loginID)
	if err != nil || len(list) == 0 {
		return 0, err
	}
	to := time.Now().Add(time.Hour) // allow for clock differences between hosts
	from := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	dismissed, err := s.Dismissed(ctx, loginID, from)
	if err != nil {
		return 0, err
	}
	f := Filter(accountID, list, dismissed, true)
	f.From, f.To = from, to
	return events.NewStore(s.db).Count(ctx, f, limit)
}

// Annotate tells, for each event shown, which watched searches it matches
// (as indexes into list) and whether it's new.
func Annotate(ctx context.Context, st *events.Store, accountID int64, list []Watched, evs []events.Event) (map[int64][]int, map[int64]bool, error) {
	matched := make(map[int64][]int)
	isNew := make(map[int64]bool)
	for i, w := range list {
		b, ok := w.branch()
		if !ok {
			continue
		}
		hits, err := st.Matching(ctx, events.Filter{AccountID: accountID, Any: []events.Branch{b}}, evs)
		if err != nil {
			return nil, nil, err
		}
		for _, e := range evs {
			if hits[e.ID] {
				matched[e.ID] = append(matched[e.ID], i)
				if e.ID > w.SeenUpto {
					isNew[e.ID] = true
				}
			}
		}
	}
	return matched, isNew, nil
}
