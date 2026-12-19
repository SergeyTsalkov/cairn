package intakes

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Filter drops incoming messages that match it. Filters belong to an account
// and apply to all its intakes or to chosen ones.
type Filter struct {
	Pattern     string // a wildcard pattern (see parseWildcard), or a regular expression
	Regex       bool
	Description string
	Active      bool
	AllIntakes  bool    // including ones added later
	Intakes     []int64 // if not AllIntakes; none means it applies to nothing
}

// AppliesTo reports whether the filter covers an intake of its account.
func (f Filter) AppliesTo(intakeID int64) bool {
	return f.AllIntakes || slices.Contains(f.Intakes, intakeID)
}

// Filters returns an account's filters in order.
func (s *Store) Filters(ctx context.Context, accountID int64) ([]Filter, error) {
	rows, err := s.db.Query(ctx, `
		SELECT pattern, is_regex, description, active, all_intakes,
		       ARRAY(SELECT intake_id FROM log_filter_intakes WHERE filter_id = f.id ORDER BY 1)
		  FROM log_filters f WHERE account_id = $1 ORDER BY position, id`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Filter, error) {
		var f Filter
		err := r.Scan(&f.Pattern, &f.Regex, &f.Description, &f.Active, &f.AllIntakes, &f.Intakes)
		return f, err
	})
}

// ActiveFilters returns the active filters that apply to each intake, of
// every account, by intake ID, for the receiver.
func (s *Store) ActiveFilters(ctx context.Context) (map[int64][]Filter, error) {
	rows, err := s.db.Query(ctx, `
		SELECT i.id, f.pattern, f.is_regex
		  FROM intakes i JOIN log_filters f ON f.account_id = i.account_id
		 WHERE f.active AND (f.all_intakes OR EXISTS
		       (SELECT FROM log_filter_intakes x WHERE x.filter_id = f.id AND x.intake_id = i.id))
		 ORDER BY i.id, f.position, f.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]Filter{}
	for rows.Next() {
		var id int64
		f := Filter{Active: true}
		if err := rows.Scan(&id, &f.Pattern, &f.Regex); err != nil {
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

// sampleLines have nothing in common, so a filter matching them all would
// drop about everything.
var sampleLines = []string{"x y", "8 9: 7", "host program: " + strings.Repeat("message ", 100)}

// check returns what's wrong with a filter, or "".
func (f Filter) check() string {
	if f.Regex {
		if _, err := regexp.Compile(f.Pattern); err != nil {
			return "not a valid regular expression: " + strings.TrimPrefix(err.Error(), "error parsing regexp: ")
		}
	}
	f.Active = true
	m, err := Compile([]Filter{f})
	if err != nil {
		return "not a valid regular expression (is there a \\Q without \\E?)"
	}
	for _, l := range sampleLines {
		if !m.Match(l) {
			return ""
		}
	}
	return "this matches every message, so nothing would be stored"
}

// SetFilters replaces an account's filters, after checking each one.
// Filters with a blank pattern are left out, as are intakes that aren't the
// account's.
func (s *Store) SetFilters(ctx context.Context, accountID int64, filters []Filter) error {
	var keep []Filter
	for i, f := range filters {
		if strings.TrimSpace(f.Pattern) == "" {
			continue
		}
		if msg := f.check(); msg != "" {
			return &FilterError{i, msg}
		}
		f.Description = strings.TrimSpace(f.Description)
		keep = append(keep, f)
	}
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// One save at a time, or two at once would leave both sets.
		if _, err := tx.Exec(ctx, `SELECT FROM accounts WHERE id = $1 FOR UPDATE`, accountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM log_filters WHERE account_id = $1`, accountID); err != nil {
			return err
		}
		for i, f := range keep {
			var id int64
			if err := tx.QueryRow(ctx, `
				INSERT INTO log_filters (account_id, position, pattern, is_regex, description, active, all_intakes)
				VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
				accountID, i, f.Pattern, f.Regex, f.Description, f.Active, f.AllIntakes).Scan(&id); err != nil {
				return err
			}
			if f.AllIntakes {
				continue
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO log_filter_intakes (account_id, filter_id, intake_id)
				SELECT account_id, $2, id FROM intakes WHERE account_id = $1 AND id = ANY($3)`,
				accountID, id, f.Intakes); err != nil {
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

// Matcher tests messages against a set of filters, ignoring case.
type Matcher struct {
	// Wildcard patterns without ?, in lower case: the text between the *s,
	// which must appear in this order. Much faster than a regexp.
	texts [][]string
	re    *regexp.Regexp // all other filters combined
}

// Compile builds a Matcher from the active filters; nil if there are none.
func Compile(filters []Filter) (*Matcher, error) {
	m := &Matcher{}
	var res []string
	for _, f := range filters {
		if !f.Active {
			continue
		}
		re := "(?i:" + f.Pattern + ")"
		if !f.Regex {
			var texts []string
			if texts, re = parseWildcard(f.Pattern); re == "" {
				m.texts = append(m.texts, texts)
				continue
			}
		}
		if _, err := regexp.Compile(re); err != nil {
			return nil, fmt.Errorf("filter %q: %w", f.Pattern, err)
		}
		res = append(res, re)
	}
	if len(res) > 0 {
		var err error
		if m.re, err = regexp.Compile(strings.Join(res, "|")); err != nil {
			return nil, err
		}
	}
	if m.re == nil && len(m.texts) == 0 {
		return nil, nil
	}
	return m, nil
}

// parseWildcard reads a pattern where * is any run of characters, ? is any
// one character, and \*, \? and \\ are those characters themselves. It
// returns the lower-case text between the *s, or if there's a ?, a regexp.
func parseWildcard(p string) (texts []string, re string) {
	var text, expr strings.Builder
	single := false
	rs := []rune(p)
	for i := 0; i < len(rs); i++ {
		switch c := rs[i]; {
		case c == '*':
			texts = append(texts, strings.ToLower(text.String()))
			text.Reset()
			expr.WriteString(".*")
		case c == '?':
			single = true
			expr.WriteByte('.')
		default:
			if c == '\\' && i+1 < len(rs) && strings.ContainsRune(`*?\`, rs[i+1]) {
				i++
				c = rs[i]
			}
			text.WriteRune(c)
			expr.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if single {
		return nil, "(?is:" + expr.String() + ")"
	}
	return append(texts, strings.ToLower(text.String())), ""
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
	if len(m.texts) > 0 {
		lower := strings.ToLower(line)
		for _, texts := range m.texts {
			if containsInOrder(lower, texts) {
				return true
			}
		}
	}
	return m.re != nil && m.re.MatchString(line)
}

func containsInOrder(s string, texts []string) bool {
	for _, t := range texts {
		i := strings.Index(s, t)
		if i < 0 {
			return false
		}
		s = s[i+len(t):]
	}
	return true
}
