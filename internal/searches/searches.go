// Package searches stores saved searches: a named query, optionally limited
// to one group. Every query is scoped to one account.
package searches

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/logwatcher/logserver/internal/query"
)

var ErrNotFound = errors.New("saved search not found")

// InvalidError is a problem with what the user entered.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

type Search struct {
	ID          int64
	GroupID     *int64 // nil: all systems
	GroupName   string
	Name        string
	Query       string
	OnDashboard bool
}

type Store struct{ db *pgxpool.Pool }

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

const cols = `s.id, s.group_id, coalesce(g.name, ''), s.name, s.query, s.on_dashboard
	FROM saved_searches s LEFT JOIN groups g ON g.id = s.group_id`

func scan(r pgx.Row) (Search, error) {
	var s Search
	err := r.Scan(&s.ID, &s.GroupID, &s.GroupName, &s.Name, &s.Query, &s.OnDashboard)
	return s, err
}

// List returns the account's saved searches by name.
func (st *Store) List(ctx context.Context, accountID int64) ([]Search, error) {
	rows, err := st.db.Query(ctx, `SELECT `+cols+` WHERE s.account_id = $1 ORDER BY lower(s.name), s.id`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Search, error) { return scan(r) })
}

func (st *Store) Get(ctx context.Context, accountID, id int64) (*Search, error) {
	s, err := scan(st.db.QueryRow(ctx, `SELECT `+cols+` WHERE s.account_id = $1 AND s.id = $2`, accountID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &s, err
}

// Save creates (ID 0) or updates a saved search, after checking the query
// parses. It returns the ID.
func (st *Store) Save(ctx context.Context, accountID int64, s Search) (int64, error) {
	s.Name = strings.TrimSpace(s.Name)
	s.Query = strings.TrimSpace(s.Query)
	if s.Name == "" {
		return 0, &InvalidError{"Give the search a name."}
	}
	if _, err := query.Parse(s.Query); err != nil {
		return 0, &InvalidError{"The query has a problem: " + err.Error()}
	}
	if s.GroupID != nil {
		var ok bool
		if err := st.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM groups WHERE account_id = $1 AND id = $2)`,
			accountID, *s.GroupID).Scan(&ok); err != nil {
			return 0, err
		}
		if !ok {
			return 0, &InvalidError{"That group no longer exists."}
		}
	}
	if s.ID == 0 {
		err := st.db.QueryRow(ctx, `
			INSERT INTO saved_searches (account_id, group_id, name, query, on_dashboard)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			accountID, s.GroupID, s.Name, s.Query, s.OnDashboard).Scan(&s.ID)
		return s.ID, err
	}
	tag, err := st.db.Exec(ctx, `
		UPDATE saved_searches SET group_id = $3, name = $4, query = $5, on_dashboard = $6
		 WHERE account_id = $1 AND id = $2`,
		accountID, s.ID, s.GroupID, s.Name, s.Query, s.OnDashboard)
	if err == nil && tag.RowsAffected() == 0 {
		return 0, ErrNotFound
	}
	return s.ID, err
}

func (st *Store) Delete(ctx context.Context, accountID, id int64) error {
	tag, err := st.db.Exec(ctx, `DELETE FROM saved_searches WHERE account_id = $1 AND id = $2`, accountID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
