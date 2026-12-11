// Package groups manages an account's groups and lists its systems.
//
// A group's members are the systems picked for it plus every system whose
// name matches one of its include patterns (globs like web*, db-0?); see the
// group_members view. Every query is scoped to one account.
package groups

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound  = errors.New("not found")
	ErrNameTaken = errors.New("another group already has that name")
)

// InvalidError is a problem with what the user entered.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

type Group struct {
	ID      int64
	Name    string
	Include []string // glob patterns
}

// Summary is a group with its size and latest activity, for the dashboard.
type Summary struct {
	Group
	Members  int
	LastSeen *time.Time // newest last_seen_at of its members
	Sample   []System   // the first members by name
}

type System struct {
	ID       int64
	Name     string
	LastSeen *time.Time
}

type Store struct{ db *pgxpool.Pool }

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// ParseInclude splits comma-separated globs, lowercased, without blanks or
// repeats.
func ParseInclude(s string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seen[p] {
			continue
		}
		if strings.Trim(p, "*?") == "" {
			return nil, &InvalidError{fmt.Sprintf("%q would include every system; leave the pattern out, or use All Systems.", p)}
		}
		seen[p] = true
		out = append(out, p)
	}
	return out, nil
}

// List returns the account's groups by name, each with up to sample members.
func (s *Store) List(ctx context.Context, accountID int64, sample int) ([]Summary, error) {
	rows, err := s.db.Query(ctx, `
		SELECT g.id, g.name, g.include, count(m.system_id), max(sy.last_seen_at)
		  FROM groups g
		  LEFT JOIN group_members m ON m.group_id = g.id
		  LEFT JOIN systems sy ON sy.id = m.system_id
		 WHERE g.account_id = $1
		 GROUP BY g.id
		 ORDER BY lower(g.name)`, accountID)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Summary, error) {
		var g Summary
		err := r.Scan(&g.ID, &g.Name, &g.Include, &g.Members, &g.LastSeen)
		return g, err
	})
	if err != nil || sample == 0 {
		return list, err
	}
	for i := range list {
		if list[i].Sample, _, err = s.Systems(ctx, accountID, list[i].ID, "", 0, sample); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// All summarises every system in the account, like a group.
func (s *Store) All(ctx context.Context, accountID int64, sample int) (*Summary, error) {
	g := &Summary{Group: Group{Name: "All Systems"}}
	if err := s.db.QueryRow(ctx, `SELECT count(*), max(last_seen_at) FROM systems WHERE account_id = $1`,
		accountID).Scan(&g.Members, &g.LastSeen); err != nil {
		return nil, err
	}
	var err error
	g.Sample, _, err = s.Systems(ctx, accountID, 0, "", 0, sample)
	return g, err
}

// Get returns a group and the IDs of the systems picked for it (not those
// included by pattern).
func (s *Store) Get(ctx context.Context, accountID, id int64) (*Group, []int64, error) {
	var g Group
	err := s.db.QueryRow(ctx, `SELECT id, name, include FROM groups WHERE account_id = $1 AND id = $2`,
		accountID, id).Scan(&g.ID, &g.Name, &g.Include)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT system_id FROM group_system WHERE group_id = $1 ORDER BY 1`, id)
	if err != nil {
		return nil, nil, err
	}
	picked, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	return &g, picked, err
}

// Save creates (id 0) or updates a group: its name, patterns and picked
// systems. Picked IDs from other accounts are ignored.
func (s *Store) Save(ctx context.Context, accountID, id int64, name string, include []string, picked []int64) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, &InvalidError{"Give the group a name."}
	}
	if strings.EqualFold(name, "All Systems") {
		return 0, &InvalidError{`"All Systems" is built in; choose another name.`}
	}
	if include == nil {
		include = []string{}
	}
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if id == 0 {
			if err := tx.QueryRow(ctx, `INSERT INTO groups (account_id, name, include) VALUES ($1, $2, $3) RETURNING id`,
				accountID, name, include).Scan(&id); err != nil {
				return err
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE groups SET name = $3, include = $4 WHERE account_id = $1 AND id = $2`,
				accountID, id, name, include)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}
			if _, err := tx.Exec(ctx, `DELETE FROM group_system WHERE group_id = $1`, id); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO group_system (account_id, group_id, system_id)
			SELECT $1, $2, id FROM systems WHERE account_id = $1 AND id = ANY($3)`, accountID, id, picked)
		return err
	})
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return 0, ErrNameTaken
	}
	return id, err
}

// Delete removes a group. Intakes that added new systems to it stop doing
// so, and its saved searches move to all systems rather than disappear.
func (s *Store) Delete(ctx context.Context, accountID, id int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		for _, q := range []string{
			`UPDATE intakes SET group_id = NULL WHERE account_id = $1 AND group_id = $2`,
			`UPDATE saved_searches SET group_id = NULL WHERE account_id = $1 AND group_id = $2`,
		} {
			if _, err := tx.Exec(ctx, q, accountID, id); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `DELETE FROM groups WHERE account_id = $1 AND id = $2`, accountID, id)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
}

// Systems lists systems by name: a group's members (groupID 0: all), whose
// names match filter (a glob; "" for any). It returns one page and the total.
func (s *Store) Systems(ctx context.Context, accountID, groupID int64, filter string, offset, limit int) ([]System, int, error) {
	where := `s.account_id = $1`
	args := []any{accountID}
	if groupID != 0 {
		args = append(args, groupID)
		where += fmt.Sprintf(` AND s.id IN (SELECT system_id FROM group_members WHERE account_id = $1 AND group_id = $%d)`, len(args))
	}
	if f := strings.ToLower(strings.TrimSpace(filter)); f != "" {
		if !strings.ContainsAny(f, "*?") {
			f = "*" + f + "*" // a plain word matches anywhere in the name
		}
		args = append(args, f)
		where += fmt.Sprintf(` AND s.name ILIKE glob_like($%d)`, len(args))
	}
	var total int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM systems s WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, offset, limit)
	rows, err := s.db.Query(ctx, fmt.Sprintf(`
		SELECT s.id, s.name, s.last_seen_at FROM systems s WHERE %s
		 ORDER BY s.name OFFSET $%d LIMIT $%d`, where, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (System, error) {
		var sy System
		err := r.Scan(&sy.ID, &sy.Name, &sy.LastSeen)
		return sy, err
	})
	return list, total, err
}

// SystemDetail is one system and the groups it's in.
type SystemDetail struct {
	System
	IPs []string
	// Picked are groups it was put in by hand (or by an intake);
	// ByPattern are groups it's in because its name matches.
	Picked    []int64
	ByPattern []int64
}

func (s *Store) System(ctx context.Context, accountID, id int64) (*SystemDetail, error) {
	var d SystemDetail
	err := s.db.QueryRow(ctx, `
		SELECT s.id, s.name, s.last_seen_at,
		       coalesce((SELECT array_agg(host(ip) ORDER BY ip) FROM system_ip WHERE system_id = s.id), '{}'),
		       coalesce((SELECT array_agg(group_id ORDER BY group_id) FROM group_system WHERE system_id = s.id), '{}'),
		       coalesce((SELECT array_agg(g.id ORDER BY g.id) FROM groups g
		                  WHERE g.account_id = s.account_id
		                    AND EXISTS (SELECT FROM unnest(g.include) p WHERE s.name ILIKE glob_like(p))), '{}')
		  FROM systems s WHERE s.account_id = $1 AND s.id = $2`, accountID, id).
		Scan(&d.ID, &d.Name, &d.LastSeen, &d.IPs, &d.Picked, &d.ByPattern)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &d, err
}

// SetSystemGroups sets the groups a system is picked for. Groups that include
// it by pattern are unaffected.
func (s *Store) SetSystemGroups(ctx context.Context, accountID, systemID int64, groupIDs []int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM systems WHERE account_id = $1 AND id = $2)`,
			accountID, systemID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx, `DELETE FROM group_system WHERE system_id = $1`, systemID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO group_system (account_id, group_id, system_id)
			SELECT $1, id, $2 FROM groups WHERE account_id = $1 AND id = ANY($3)`, accountID, systemID, groupIDs)
		return err
	})
}

// Names returns the account's groups as id → name, for menus.
func (s *Store) Names(ctx context.Context, accountID int64) ([]Group, error) {
	rows, err := s.db.Query(ctx, `SELECT id, name, include FROM groups WHERE account_id = $1 ORDER BY lower(name)`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Group, error) {
		var g Group
		err := r.Scan(&g.ID, &g.Name, &g.Include)
		return g, err
	})
}
