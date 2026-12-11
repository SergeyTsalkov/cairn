package intakes

import (
	"context"
	"slices"
	"time"
)

// StatusStale is how old the receiver's last report can be before the
// receiver is taken to be stopped. It reports every few minutes (see
// receiver.reloadEvery), so this allows for one missed report.
const StatusStale = 12 * time.Minute

// Status is what the receiver last said about an intake.
type Status struct {
	IntakeID   int64
	Listening  bool
	Error      string // why it isn't listening
	ReportedAt time.Time
}

// State sums a status up for people, as of now. Problem is set when the
// intake isn't taking logs.
func (st *Status) State(now time.Time) (text string, problem bool) {
	switch {
	case st == nil:
		return "Not listening yet: the receiver hasn't reported on this intake. Is cairn-receiver running?", true
	case now.Sub(st.ReportedAt) > StatusStale:
		return "Not listening: the receiver last reported " + st.ReportedAt.UTC().Format("Jan 2 15:04 MST") + ". Is cairn-receiver running?", true
	case !st.Listening:
		return "Not listening: " + st.Error, true
	}
	return "Listening", false
}

// ReportStatus records the receiver's view of each intake, replacing
// earlier reports.
func (s *Store) ReportStatus(ctx context.Context, list []Status) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]int64, len(list))
	listening := make([]bool, len(list))
	errs := make([]string, len(list))
	for i, st := range list {
		ids[i], listening[i], errs[i] = st.IntakeID, st.Listening, st.Error
	}
	// Intakes deleted in the meantime are skipped by the join.
	_, err := s.db.Exec(ctx, `
		INSERT INTO intake_status (intake_id, listening, error, reported_at)
		SELECT r.id, r.listening, r.error, now()
		  FROM unnest($1::bigint[], $2::boolean[], $3::text[]) AS r(id, listening, error)
		  JOIN intakes i ON i.id = r.id
		ON CONFLICT (intake_id) DO UPDATE
		   SET listening = excluded.listening, error = excluded.error, reported_at = excluded.reported_at`,
		ids, listening, errs)
	return err
}

// Statuses returns the account's intakes' statuses, by intake ID. Intakes
// the receiver hasn't reported on are missing.
func (s *Store) Statuses(ctx context.Context, accountID int64) (map[int64]*Status, error) {
	rows, err := s.db.Query(ctx, `
		SELECT st.intake_id, st.listening, st.error, st.reported_at
		  FROM intake_status st JOIN intakes i ON i.id = st.intake_id
		 WHERE i.account_id = $1`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]*Status{}
	for rows.Next() {
		st := &Status{}
		if err := rows.Scan(&st.IntakeID, &st.Listening, &st.Error, &st.ReportedAt); err != nil {
			return nil, err
		}
		out[st.IntakeID] = st
	}
	return out, rows.Err()
}

// WarnRetention logs intakes whose retention length isn't among offered,
// the lengths the config lists. They keep working; the warning is so a
// shortened list isn't forgotten.
func (s *Store) WarnRetention(ctx context.Context, offered []int, logf func(string, ...any)) error {
	list, err := s.List(ctx, "")
	if err != nil {
		return err
	}
	for _, in := range list {
		if !slices.Contains(offered, in.KeepMonths) {
			logf("intake %s (%s, account %q) keeps logs %d months, which intakes.retention_months no longer lists (%v); it keeps working, and can be changed on its settings page",
				in.Listen(), in.Name, in.AccountName, in.KeepMonths, offered)
		}
	}
	return nil
}
