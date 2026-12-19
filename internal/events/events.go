// Package events reads stored log events: filtered, newest first, with keyset
// pagination on (received_at, id).
package events

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/query"
	"cairn/internal/syslog"
)

type Event struct {
	ID             int64
	ReceivedAt     time.Time
	Severity       int
	Facility       int
	SystemID       int64
	System         string
	Hostname       string
	AppName        string
	ProcID         string
	MsgID          string
	Message        string
	Raw            string // the original message, reassembled
	EventTime      *time.Time
	SourceIP       string
	SourcePort     int
	Intake         string // "" if the intake has since been deleted
	StructuredData []byte // JSON; nil if none
}

func (e Event) Cursor() Cursor { return Cursor{At: e.ReceivedAt, ID: e.ID} }

// Cursor is a position in the newest-first ordering.
type Cursor struct {
	At time.Time
	ID int64
}

// String encodes the cursor for URLs: "<unix microseconds>-<id>".
func (c Cursor) String() string {
	return fmt.Sprintf("%d-%d", c.At.UnixMicro(), c.ID)
}

func ParseCursor(s string) (Cursor, error) {
	t, id, ok := strings.Cut(s, "-")
	us, err1 := strconv.ParseInt(t, 10, 64)
	n, err2 := strconv.ParseInt(id, 10, 64)
	if !ok || err1 != nil || err2 != nil {
		return Cursor{}, fmt.Errorf("invalid cursor %q", s)
	}
	return Cursor{At: time.UnixMicro(us), ID: n}, nil
}

// Filter selects events. AccountID is required; everything else is optional.
type Filter struct {
	AccountID int64
	SystemID  int64 // 0 = any
	GroupID   int64 // 0 = any
	// Search is a parsed search query; nil matches everything.
	Search query.Node
	// From and To bound received_at: From <= received_at < To. Required, so
	// queries only touch the partitions they need.
	From, To time.Time
	// Any, if not nil, matches events that match any one of its branches,
	// each with its own group and search (the Watch page). An empty Any
	// matches nothing.
	Any []Branch
	// ExcludeIDs are events to leave out.
	ExcludeIDs []int64
}

// Branch is one alternative of Filter.Any.
type Branch struct {
	GroupID int64      // 0 = any
	Search  query.Node // nil = everything
	AfterID int64      // only events with higher ids; 0 = any
}

type Page struct {
	Events   []Event // newest first
	HasNewer bool
	HasOlder bool
}

type Store struct {
	db *pgxpool.Pool
}

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// where builds the WHERE clause for f; args are appended to. It looks up the
// systems that host: search terms name. It fails for a search with a bad
// value, such as severity:loud, or a database error.
func (s *Store) where(ctx context.Context, f Filter, args *[]any) (string, error) {
	arg := func(v any) string {
		*args = append(*args, v)
		return "$" + strconv.Itoa(len(*args))
	}
	conds := []string{
		"e.account_id = " + arg(f.AccountID),
		"e.received_at >= " + arg(f.From),
		"e.received_at < " + arg(f.To),
	}
	if f.SystemID != 0 {
		conds = append(conds, "e.system_id = "+arg(f.SystemID))
	}
	more, err := s.scope(ctx, f.AccountID, f.GroupID, f.Search, arg)
	if err != nil {
		return "", err
	}
	conds = append(conds, more...)
	if f.Any != nil {
		var alts []string
		for _, b := range f.Any {
			bc, err := s.scope(ctx, f.AccountID, b.GroupID, b.Search, arg)
			if err != nil {
				return "", err
			}
			if b.AfterID > 0 {
				bc = append(bc, "e.id > "+arg(b.AfterID))
			}
			if len(bc) == 0 {
				bc = []string{"true"}
			}
			alts = append(alts, "("+strings.Join(bc, " AND ")+")")
		}
		if len(alts) == 0 {
			alts = []string{"false"}
		}
		conds = append(conds, "("+strings.Join(alts, " OR ")+")")
	}
	if len(f.ExcludeIDs) > 0 {
		conds = append(conds, "e.id <> ALL("+arg(f.ExcludeIDs)+")")
	}
	return strings.Join(conds, " AND "), nil
}

// scope returns the conditions for a group (0: any) and a search (nil:
// any). Group members and host: systems are looked up first, so the
// planner sees the actual systems.
func (s *Store) scope(ctx context.Context, accountID, groupID int64, search query.Node, arg func(any) string) ([]string, error) {
	var conds []string
	if groupID != 0 {
		rows, err := s.db.Query(ctx, `SELECT system_id FROM group_members WHERE account_id = $1 AND group_id = $2 ORDER BY 1`,
			accountID, groupID)
		if err != nil {
			return nil, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return nil, err
		}
		switch len(ids) {
		case 0:
			conds = append(conds, "false")
		case 1:
			conds = append(conds, "e.system_id = "+arg(ids[0]))
		default:
			conds = append(conds, "e.system_id = ANY("+arg(ids)+")")
		}
	}
	if search != nil {
		hosts := func(pattern string) ([]int64, error) {
			rows, err := s.db.Query(ctx, `SELECT id FROM systems WHERE account_id = $1 AND name ILIKE $2 ORDER BY id`,
				accountID, pattern)
			if err != nil {
				return nil, err
			}
			return pgx.CollectRows(rows, pgx.RowTo[int64])
		}
		cond, err := query.SQL(search, arg, hosts)
		if err != nil {
			return nil, err
		}
		conds = append(conds, cond)
	}
	return conds, nil
}

// Count counts the events matching f, stopping at limit.
func (s *Store) Count(ctx context.Context, f Filter, limit int) (int, error) {
	var args []any
	where, err := s.where(ctx, f, &args)
	if err != nil {
		return 0, err
	}
	args = append(args, limit)
	var n int
	err = s.db.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM (SELECT 1 FROM syslog_events e WHERE %s LIMIT $%d) x`,
		where, len(args)), args...).Scan(&n)
	return n, err
}

// Matching returns which of evs match f, by id. f's time range is set from
// the events' own times.
func (s *Store) Matching(ctx context.Context, f Filter, evs []Event) (map[int64]bool, error) {
	out := make(map[int64]bool)
	if len(evs) == 0 {
		return out, nil
	}
	ids := make([]int64, len(evs))
	f.From, f.To = evs[0].ReceivedAt, evs[0].ReceivedAt
	for i, e := range evs {
		ids[i] = e.ID
		if e.ReceivedAt.Before(f.From) {
			f.From = e.ReceivedAt
		}
		if e.ReceivedAt.After(f.To) {
			f.To = e.ReceivedAt
		}
	}
	f.To = f.To.Add(time.Microsecond)
	var args []any
	where, err := s.where(ctx, f, &args)
	if err != nil {
		return nil, err
	}
	args = append(args, ids)
	rows, err := s.db.Query(ctx, fmt.Sprintf(`SELECT e.id FROM syslog_events e WHERE %s AND e.id = ANY($%d)`, where, len(args)), args...)
	if err != nil {
		return nil, err
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	for _, id := range got {
		out[id] = true
	}
	return out, err
}

const selectCols = `
	SELECT e.id, e.received_at, e.severity, e.facility, e.system_id, s.name,
	       coalesce(e.hostname, ''), coalesce(e.app_name, ''), coalesce(e.procid, ''), coalesce(e.msgid, ''),
	       e.message, e.raw_header, e.raw_full, e.event_time, host(e.source_ip), coalesce(e.source_port, 0),
	       coalesce(i.name, ''), e.structured_data
	  FROM syslog_events e
	  JOIN systems s ON s.id = e.system_id
	  LEFT JOIN intakes i ON i.id = e.intake_id`

// List returns up to limit events matching f. With before set, it returns
// the events just older than before; with after set, those just newer than
// after; with neither, the newest.
func (s *Store) List(ctx context.Context, f Filter, before, after *Cursor, limit int) (*Page, error) {
	var base []any
	baseWhere, err := s.where(ctx, f, &base)
	if err != nil {
		return nil, err
	}
	args := append([]any(nil), base...)
	where := baseWhere
	order := "DESC"
	if after != nil {
		order = "ASC"
		args = append(args, after.At, after.ID)
		where += fmt.Sprintf(" AND (e.received_at, e.id) > ($%d, $%d)", len(args)-1, len(args))
	} else if before != nil {
		args = append(args, before.At, before.ID)
		where += fmt.Sprintf(" AND (e.received_at, e.id) < ($%d, $%d)", len(args)-1, len(args))
	}
	// One extra row tells whether there's more in this direction, which saves
	// a query.
	args = append(args, limit+1)
	q := fmt.Sprintf("%s WHERE %s ORDER BY e.received_at %s, e.id %s LIMIT $%d",
		selectCols, where, order, order, len(args))

	rows, err := s.db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	evs, err := pgx.CollectRows(rows, scanEvent)
	if err != nil {
		return nil, err
	}
	more := len(evs) > limit
	if more {
		evs = evs[:limit]
	}
	if after != nil { // fetched oldest-first; display newest-first
		for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
			evs[i], evs[j] = evs[j], evs[i]
		}
	}

	p := &Page{Events: evs}
	if len(evs) > 0 {
		if after != nil {
			p.HasNewer = more
			p.HasOlder, err = s.exists(ctx, baseWhere, base, "<", evs[len(evs)-1].Cursor())
		} else {
			p.HasOlder = more
			p.HasNewer, err = s.exists(ctx, baseWhere, base, ">", evs[0].Cursor())
		}
		if err != nil {
			return nil, err
		}
	} else if after != nil {
		// Nothing newer than the cursor; there may still be older events.
		p.HasOlder = true
	}
	return p, nil
}

// exists reports whether any event matching where lies beyond c, in the
// direction op ("<" older, ">" newer).
//
// It asks for the nearest such event, in order, rather than using EXISTS:
// without an ORDER BY, Postgres tends to gather every match of a common search
// word through the trigram index (100 ms for 5M events), where walking the
// time index from the cursor finds one at once. With the order it can choose
// either way, and still picks the trigram index for rare words.
func (s *Store) exists(ctx context.Context, where string, base []any, op string, c Cursor) (bool, error) {
	args := append(append([]any(nil), base...), c.At, c.ID)
	order := "DESC"
	if op == ">" {
		order = "ASC"
	}
	q := fmt.Sprintf(`SELECT 1 FROM syslog_events e WHERE %s AND (e.received_at, e.id) %s ($%d, $%d)
		ORDER BY e.received_at %s, e.id %s LIMIT 1`, where, op, len(args)-1, len(args), order, order)
	var one int
	err := s.db.QueryRow(ctx, q, args...).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func scanEvent(row pgx.CollectableRow) (Event, error) {
	var e Event
	var header string
	var full *string
	err := row.Scan(&e.ID, &e.ReceivedAt, &e.Severity, &e.Facility, &e.SystemID, &e.System,
		&e.Hostname, &e.AppName, &e.ProcID, &e.MsgID, &e.Message, &header, &full, &e.EventTime,
		&e.SourceIP, &e.SourcePort, &e.Intake, &e.StructuredData)
	e.Raw = syslog.JoinRaw(header, e.Message, full)
	return e, err
}

func SeverityName(n int) string {
	if n >= 0 && n < len(syslog.SeverityNames) {
		return syslog.SeverityNames[n]
	}
	return strconv.Itoa(n)
}

func FacilityName(n int) string {
	if n >= 0 && n < len(syslog.FacilityNames) {
		return syslog.FacilityNames[n]
	}
	return strconv.Itoa(n)
}

// NotifyChannel is the Postgres channel the receiver notifies after storing
// a batch of events. The payload lists the IDs of the accounts that got
// events, comma separated, so the webapp wakes only the live views that care.
const NotifyChannel = "syslog_events"

// Since returns events matching f that were stored after the event at c,
// oldest first, for live views. f's time range is replaced by one starting a
// minute before c.
//
// It follows ids rather than times: the receiver has a single writer, so ids
// increase in the order events are committed, and an event committed late
// can't slip in behind the cursor. The minute of slack on received_at only
// limits which partitions and index ranges are read.
//
// If more than limit events are waiting, it returns the newest limit of them
// and skipped is true: events arrived faster than anyone could read them.
func (s *Store) Since(ctx context.Context, f Filter, c Cursor, limit int) (evs []Event, skipped bool, err error) {
	f.From = c.At.Add(-time.Minute)
	f.To = time.Now().Add(time.Hour) // allow for clock differences between hosts
	var args []any
	where, err := s.where(ctx, f, &args)
	if err != nil {
		return nil, false, err
	}
	args = append(args, c.ID, limit+1)
	q := fmt.Sprintf("%s WHERE %s AND e.id > $%d ORDER BY e.id LIMIT $%d", selectCols, where, len(args)-1, len(args))
	rows, err := s.db.Query(ctx, q, args...)
	if err != nil {
		return nil, false, err
	}
	if evs, err = pgx.CollectRows(rows, scanEvent); err != nil {
		return nil, false, err
	}
	if len(evs) <= limit {
		return evs, false, nil
	}
	// Too many: take the newest instead.
	q = fmt.Sprintf("%s WHERE %s AND e.id > $%d ORDER BY e.id DESC LIMIT $%d", selectCols, where, len(args)-1, len(args))
	args[len(args)-1] = limit
	if rows, err = s.db.Query(ctx, q, args...); err != nil {
		return nil, false, err
	}
	if evs, err = pgx.CollectRows(rows, scanEvent); err != nil {
		return nil, false, err
	}
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	return evs, true, nil
}

// lateSlack is how long after arriving an event may be stored and still be
// seen by Between and NewestID: the receiver buffers events while the
// database is unreachable and stores them with their arrival times. Events
// are followed by id; the slack only limits which partitions are read.
const lateSlack = time.Hour

// Between counts the events matching f with afterID < id <= upTo, received
// since a little before since, and returns up to limit of them, newest
// first. Take upTo from NewestID first, so events stored meanwhile are left
// for next time rather than skipped. f.From and f.To are ignored.
func (s *Store) Between(ctx context.Context, f Filter, afterID, upTo int64, since time.Time, limit int) (count int, evs []Event, err error) {
	f.From = since.Add(-lateSlack)
	f.To = time.Now().Add(time.Hour) // allow for clock differences between hosts
	var args []any
	where, err := s.where(ctx, f, &args)
	if err != nil {
		return 0, nil, err
	}
	args = append(args, afterID, upTo)
	where += fmt.Sprintf(" AND e.id > $%d AND e.id <= $%d", len(args)-1, len(args))
	if err := s.db.QueryRow(ctx, "SELECT count(*) FROM syslog_events e WHERE "+where, args...).Scan(&count); err != nil {
		return 0, nil, err
	}
	if count == 0 || limit <= 0 {
		return count, nil, nil
	}
	args = append(args, limit)
	rows, err := s.db.Query(ctx, fmt.Sprintf("%s WHERE %s ORDER BY e.id DESC LIMIT $%d", selectCols, where, len(args)), args...)
	if err != nil {
		return 0, nil, err
	}
	evs, err = pgx.CollectRows(rows, scanEvent)
	return count, evs, err
}

// NewestID returns the highest id of an account's events received since a
// little before since, or afterID if there are none above it. Checking new
// events up to it, then carrying on from it, sees every event once.
func (s *Store) NewestID(ctx context.Context, accountID, afterID int64, since time.Time) (int64, error) {
	var id *int64
	err := s.db.QueryRow(ctx, `
		SELECT max(id) FROM syslog_events
		 WHERE account_id = $1 AND received_at >= $2 AND received_at < $3 AND id > $4`,
		accountID, since.Add(-lateSlack), time.Now().Add(time.Hour), afterID).Scan(&id)
	if err != nil || id == nil {
		return afterID, err
	}
	return *id, nil
}

// scanBatch is how many events Scan reads per query. Tests lower it.
var scanBatch = 10000

// Scan calls fn with an account's events received from from until to, newest
// first, until fn returns false. intakeIDs limits it to those intakes; nil
// means any. Only the events' ID, ReceivedAt, System, AppName and Message are
// set. It reads in batches, so stopping early doesn't read the rest.
func (s *Store) Scan(ctx context.Context, accountID int64, intakeIDs []int64, from, to time.Time, fn func(Event) bool) error {
	at := Cursor{At: to} // ids start at 1, so this excludes to itself
	for {
		args := []any{accountID, from, at.At, at.ID, scanBatch}
		where := ""
		if intakeIDs != nil {
			where = " AND e.intake_id = ANY($6)"
			args = append(args, intakeIDs)
		}
		rows, err := s.db.Query(ctx, `
			SELECT e.id, e.received_at, s.name, coalesce(e.app_name, ''), e.message
			  FROM syslog_events e JOIN systems s ON s.id = e.system_id
			 WHERE e.account_id = $1 AND e.received_at >= $2 AND e.received_at <= $3
			   AND (e.received_at, e.id) < ($3, $4)`+where+`
			 ORDER BY e.received_at DESC, e.id DESC LIMIT $5`, args...)
		if err != nil {
			return err
		}
		n, more := 0, true
		for more && rows.Next() {
			var e Event
			if err := rows.Scan(&e.ID, &e.ReceivedAt, &e.System, &e.AppName, &e.Message); err != nil {
				rows.Close()
				return err
			}
			n++
			at = e.Cursor()
			more = fn(e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if !more || n < scanBatch {
			return nil
		}
	}
}
