package intakes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ChangedChannel is the Postgres notification channel that tells the
// receiver to reload intakes and their filters.
const ChangedChannel = "intakes_changed"

// Notify tells a running receiver that intakes changed. It's best effort: the
// receiver also reloads every few minutes.
func (s *Store) Notify(ctx context.Context) {
	if _, err := s.db.Exec(ctx, `SELECT pg_notify($1, '')`, ChangedChannel); err != nil {
		log.Printf("notifying the receiver of intake changes: %v", err)
	}
}

// ForAccount returns one account's intakes, ordered by port.
func (s *Store) ForAccount(ctx context.Context, accountID int64) ([]Intake, error) {
	all, err := s.List(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []Intake
	for _, i := range all {
		if i.AccountID == accountID {
			out = append(out, i)
		}
	}
	return out, nil
}

// Get returns one of an account's intakes.
func (s *Store) Get(ctx context.Context, accountID, id int64) (*Intake, error) {
	list, err := s.ForAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	for _, i := range list {
		if i.ID == id {
			return &i, nil
		}
	}
	return nil, ErrNotFound
}

// InvalidError is a problem with what the user entered.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

// Settings are the parts of an intake its account can change. The protocol
// and port are fixed once it's made.
type Settings struct {
	Name       string
	AutoAdd    bool
	GroupID    *int64
	KeepMonths int
}

func (s *Store) Update(ctx context.Context, accountID, id int64, set Settings) error {
	set.Name = strings.TrimSpace(set.Name)
	if set.Name == "" {
		return &InvalidError{"Give the intake a description."}
	}
	if set.KeepMonths < 1 || set.KeepMonths > 120 {
		return &InvalidError{"Keep logs for between 1 and 120 months."}
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE intakes SET name = $3, auto_add = $4, group_id = $5, keep_months = $6
		 WHERE account_id = $1 AND id = $2`, accountID, id, set.Name, set.AutoAdd, set.GroupID, set.KeepMonths)
	if err != nil {
		var fk interface{ SQLState() string }
		if errors.As(err, &fk) && fk.SQLState() == "23503" {
			return &InvalidError{"That group no longer exists."}
		}
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	s.Notify(ctx)
	return nil
}

// Add creates an intake for an account from the web app. Its port is the
// lowest in [lo, hi] that no intake uses with either protocol, so a port
// number always means one intake.
func (s *Store) Add(ctx context.Context, accountID int64, protocol string, set Settings, lo, hi int) (*Intake, error) {
	set.Name = strings.TrimSpace(set.Name)
	if set.Name == "" {
		return nil, &InvalidError{"Give the intake a description."}
	}
	if protocol != "udp" && protocol != "tcp" {
		return nil, &InvalidError{"Choose UDP or TCP."}
	}
	if set.KeepMonths < 1 || set.KeepMonths > 120 {
		return nil, &InvalidError{"Keep logs for between 1 and 120 months."}
	}
	var id int64
	for try := 0; ; try++ {
		err := s.db.QueryRow(ctx, `
			INSERT INTO intakes (account_id, group_id, name, protocol, port, auto_add, keep_months)
			SELECT $1, $2, $3, $4, p, $5, $6
			  FROM generate_series($7::int, $8::int) p
			 WHERE NOT EXISTS (SELECT FROM intakes WHERE port = p)
			 ORDER BY p LIMIT 1
			RETURNING id`,
			accountID, set.GroupID, set.Name, protocol, set.AutoAdd, set.KeepMonths, lo, hi).Scan(&id)
		var st interface{ SQLState() string }
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, &InvalidError{fmt.Sprintf("Every port from %d to %d is taken. Your administrator can widen intake_ports in the webapp's config.", lo, hi)}
		case errors.As(err, &st) && st.SQLState() == "23503":
			return nil, &InvalidError{"That group no longer exists."}
		case errors.As(err, &st) && st.SQLState() == "23505" && try < 5:
			continue // someone else took the same port at the same moment
		case err != nil:
			return nil, err
		}
		break
	}
	s.Notify(ctx)
	return s.Get(ctx, accountID, id)
}

// Remove deletes one of an account's intakes. Its stored logs stay until
// they expire.
func (s *Store) Remove(ctx context.Context, accountID, id int64) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM intakes WHERE account_id = $1 AND id = $2`, accountID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	s.Notify(ctx)
	return nil
}

// Filter drops incoming messages that match it.
type Filter struct {
	Pattern     string
	Regex       bool
	Description string
	Active      bool
}

// Filters returns an intake's filters in order.
func (s *Store) Filters(ctx context.Context, accountID, intakeID int64) ([]Filter, error) {
	rows, err := s.db.Query(ctx, `
		SELECT pattern, is_regex, description, active FROM intake_filters
		 WHERE account_id = $1 AND intake_id = $2 ORDER BY position`, accountID, intakeID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Filter, error) {
		var f Filter
		err := r.Scan(&f.Pattern, &f.Regex, &f.Description, &f.Active)
		return f, err
	})
}

// AllFilters returns every intake's filters, by intake ID, for the receiver.
func (s *Store) AllFilters(ctx context.Context) (map[int64][]Filter, error) {
	rows, err := s.db.Query(ctx, `SELECT intake_id, pattern, is_regex, description, active
		FROM intake_filters ORDER BY intake_id, position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]Filter{}
	for rows.Next() {
		var id int64
		var f Filter
		if err := rows.Scan(&id, &f.Pattern, &f.Regex, &f.Description, &f.Active); err != nil {
			return nil, err
		}
		out[id] = append(out[id], f)
	}
	return out, rows.Err()
}

// FilterError says which filter is wrong.
type FilterError struct {
	Index int // 0-based
	Msg   string
}

func (e *FilterError) Error() string { return fmt.Sprintf("filter %d: %s", e.Index+1, e.Msg) }

// SetFilters replaces an intake's filters, after checking each compiles.
// Filters with a blank pattern are left out.
func (s *Store) SetFilters(ctx context.Context, accountID, intakeID int64, filters []Filter) error {
	var keep []Filter
	for i, f := range filters {
		if strings.TrimSpace(f.Pattern) == "" {
			continue
		}
		if f.Regex {
			if _, err := regexp.Compile(f.Pattern); err != nil {
				return &FilterError{i, "not a valid regular expression: " + strings.TrimPrefix(err.Error(), "error parsing regexp: ")}
			}
		}
		f.Description = strings.TrimSpace(f.Description)
		keep = append(keep, f)
	}
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM intakes WHERE account_id = $1 AND id = $2)`,
			accountID, intakeID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx, `DELETE FROM intake_filters WHERE intake_id = $1`, intakeID); err != nil {
			return err
		}
		for i, f := range keep {
			if _, err := tx.Exec(ctx, `
				INSERT INTO intake_filters (account_id, intake_id, position, pattern, is_regex, description, active)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				accountID, intakeID, i, f.Pattern, f.Regex, f.Description, f.Active); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.Notify(ctx)
	}
	return err
}

// Matcher tests messages against an intake's active filters.
type Matcher struct {
	substrings []string
	re         *regexp.Regexp // all regex filters combined
}

// Compile builds a Matcher from the active filters; nil if there are none.
func Compile(filters []Filter) (*Matcher, error) {
	m := &Matcher{}
	var res []string
	for _, f := range filters {
		if !f.Active {
			continue
		}
		if !f.Regex {
			m.substrings = append(m.substrings, f.Pattern)
			continue
		}
		if _, err := regexp.Compile(f.Pattern); err != nil {
			return nil, fmt.Errorf("filter %q: %w", f.Pattern, err)
		}
		res = append(res, "(?:"+f.Pattern+")")
	}
	if len(res) > 0 {
		m.re = regexp.MustCompile(strings.Join(res, "|"))
	}
	if m.re == nil && len(m.substrings) == 0 {
		return nil, nil
	}
	return m, nil
}

// Line is the text filters are matched against: the line as the viewer
// shows it, without the time.
func Line(host, program, message string) string {
	if program == "" {
		return host + " " + message
	}
	return host + " " + program + ": " + message
}

// Match reports whether line should be dropped. A nil Matcher matches nothing.
func (m *Matcher) Match(line string) bool {
	if m == nil {
		return false
	}
	for _, s := range m.substrings {
		if strings.Contains(line, s) {
			return true
		}
	}
	return m.re != nil && m.re.MatchString(line)
}
