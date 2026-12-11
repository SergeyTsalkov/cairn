// Package alerts runs saved searches on a schedule and posts what they find
// to webhooks.
package alerts

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrNotFound = errors.New("alert not found")

// InvalidError is a problem with what the user entered.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

const (
	AtLeast = "at_least" // fire when at least Threshold new events match
	None    = "none"     // fire when no new events match
)

// Frequencies are the allowed check intervals, in minutes.
var Frequencies = []int{1, 10, 60, 1440}

// EveryText describes a frequency: "every 10 minutes".
func EveryText(minutes int) string {
	switch minutes {
	case 1:
		return "every minute"
	case 60:
		return "every hour"
	case 1440:
		return "every day"
	}
	return fmt.Sprintf("every %d minutes", minutes)
}

// Settings are what a user chooses for an alert.
type Settings struct {
	SearchID     int64
	EveryMinutes int
	Trigger      string
	Threshold    int
	Timezone     string
	URL          string
	HideMessages bool
	// Body is a custom request body with {{placeholders}}; empty sends the
	// standard JSON payload. BodyFormat is FormatJSON, FormatForm or FormatText.
	Body       string
	BodyFormat string
	// Headers are extra request headers, one "Name: value" per line.
	Headers string
	// PerMatch posts each match separately, up to 10 per check.
	PerMatch bool
}

// Customized reports whether the request differs from the standard one.
func (s Settings) Customized() bool {
	return strings.TrimSpace(s.Body) != "" || strings.TrimSpace(s.Headers) != "" || s.PerMatch
}

type Alert struct {
	ID        int64
	AccountID int64
	Settings
	Active bool

	// From the saved search.
	SearchName string
	Query      string
	GroupID    *int64
	GroupName  string // "" for all systems

	LastEventID *int64
	CheckedAt   *time.Time
	NextCheckAt time.Time
	LastSentAt  *time.Time
	LastError   string
	Failures    int
	// QuietSent: a "no new matches" alert has posted about the current
	// quiet spell.
	QuietSent bool
}

// Where is the alert's scope: its group, or "All Systems".
func (a Alert) Where() string {
	if a.GroupName == "" {
		return "All Systems"
	}
	return a.GroupName
}

// Every describes how often it's checked: "every 10 minutes".
func (a Alert) Every() string { return EveryText(a.EveryMinutes) }

// TriggerText describes when it fires: "at least 5 new matches".
func (a Alert) TriggerText() string {
	if a.Trigger == None {
		return "no new matches"
	}
	// (A "no new matches" alert posts once per quiet spell; see Runner.check.)
	if a.Threshold == 1 {
		return "at least 1 new match"
	}
	return fmt.Sprintf("at least %d new matches", a.Threshold)
}

// Slack reports whether the webhook is a Slack incoming webhook.
func (a Alert) Slack() bool {
	u, err := url.Parse(a.URL)
	return err == nil && strings.EqualFold(u.Hostname(), "hooks.slack.com")
}

type Store struct {
	db *pgxpool.Pool
}

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

const selectAlert = `
	SELECT a.id, a.account_id, a.search_id, a.every_minutes, a.trigger, a.threshold, a.timezone, a.url,
	       a.hide_messages, a.body, a.body_format, a.headers, a.per_match, a.active, s.name, s.query, s.group_id, coalesce(g.name, ''),
	       a.last_event_id, a.checked_at, a.next_check_at, a.last_sent_at, a.last_error, a.failures, a.quiet_sent
	  FROM alerts a
	  JOIN saved_searches s ON s.id = a.search_id
	  LEFT JOIN groups g ON g.id = s.group_id`

func scanAlert(r pgx.CollectableRow) (Alert, error) {
	var a Alert
	err := r.Scan(&a.ID, &a.AccountID, &a.SearchID, &a.EveryMinutes, &a.Trigger, &a.Threshold, &a.Timezone, &a.URL,
		&a.HideMessages, &a.Body, &a.BodyFormat, &a.Headers, &a.PerMatch, &a.Active, &a.SearchName, &a.Query, &a.GroupID, &a.GroupName,
		&a.LastEventID, &a.CheckedAt, &a.NextCheckAt, &a.LastSentAt, &a.LastError, &a.Failures, &a.QuietSent)
	return a, err
}

// List returns an account's alerts, by search name. searchID, if not 0,
// limits it to one saved search's.
func (s *Store) List(ctx context.Context, accountID, searchID int64) ([]Alert, error) {
	rows, err := s.db.Query(ctx, selectAlert+`
		 WHERE a.account_id = $1 AND ($2 = 0 OR a.search_id = $2)
		 ORDER BY lower(s.name), lower(coalesce(g.name, '')), a.id`, accountID, searchID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanAlert)
}

func (s *Store) Get(ctx context.Context, accountID, id int64) (*Alert, error) {
	rows, err := s.db.Query(ctx, selectAlert+` WHERE a.account_id = $1 AND a.id = $2`, accountID, id)
	if err != nil {
		return nil, err
	}
	a, err := pgx.CollectExactlyOneRow(rows, scanAlert)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &a, err
}

func (set *Settings) validate() error {
	set.URL = strings.TrimSpace(set.URL)
	set.Timezone = strings.TrimSpace(set.Timezone)
	ok := false
	for _, f := range Frequencies {
		ok = ok || set.EveryMinutes == f
	}
	if !ok {
		return &InvalidError{"Choose how often to check."}
	}
	switch set.Trigger {
	case AtLeast:
		if set.Threshold < 1 || set.Threshold > 1000000 {
			return &InvalidError{"The number of matches must be between 1 and 1,000,000."}
		}
	case None:
		set.Threshold = 1
	default:
		return &InvalidError{"Choose when the alert fires."}
	}
	if set.Timezone == "" {
		set.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(set.Timezone); err != nil || set.Timezone == "Local" {
		return &InvalidError{fmt.Sprintf("%q isn't a timezone. Use a name like America/Chicago or UTC.", set.Timezone)}
	}
	u, err := url.Parse(set.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(set.URL) > 2000 {
		return &InvalidError{"Enter the webhook's full URL, starting with https:// or http://."}
	}
	if set.BodyFormat == "" {
		set.BodyFormat = FormatJSON
	}
	if _, ok := contentTypes[set.BodyFormat]; !ok {
		return &InvalidError{"Choose JSON, form fields or plain text for the body."}
	}
	set.Body = strings.TrimSpace(strings.ReplaceAll(set.Body, "\r\n", "\n"))
	if len(set.Body) > 20000 {
		return &InvalidError{"The body is too long (20,000 characters at most)."}
	}
	if err := checkBody(set.Body, set.BodyFormat); err != nil {
		return err
	}
	set.Headers = strings.TrimSpace(strings.ReplaceAll(set.Headers, "\r\n", "\n"))
	if len(set.Headers) > 5000 {
		return &InvalidError{"The headers are too long (5,000 characters at most)."}
	}
	if _, err := parseHeaders(set.Headers); err != nil {
		return err
	}
	return nil
}

// fkError turns a reference to another account's (or a deleted) saved
// search into a message.
func fkError(err error) error {
	var st interface{ SQLState() string }
	if errors.As(err, &st) && st.SQLState() == "23503" {
		return &InvalidError{"That saved search no longer exists."}
	}
	return err
}

// Create adds an alert. Its first check, right away, notes where new events
// start; only events after that count.
func (s *Store) Create(ctx context.Context, accountID int64, set Settings) (int64, error) {
	if err := set.validate(); err != nil {
		return 0, err
	}
	var id int64
	err := s.db.QueryRow(ctx, `
		INSERT INTO alerts (account_id, search_id, every_minutes, trigger, threshold, timezone, url, hide_messages,
		                    body, body_format, headers, per_match)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING id`,
		accountID, set.SearchID, set.EveryMinutes, set.Trigger, set.Threshold, set.Timezone, set.URL, set.HideMessages,
		set.Body, set.BodyFormat, set.Headers, set.PerMatch).Scan(&id)
	return id, fkError(err)
}

// Update changes an alert's settings. Where checking has got to is kept, so
// no events are skipped or repeated; a new frequency applies from the last
// check.
func (s *Store) Update(ctx context.Context, accountID, id int64, set Settings) error {
	if err := set.validate(); err != nil {
		return err
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE alerts SET search_id = $3, every_minutes = $4, trigger = $5, threshold = $6, timezone = $7,
		       url = $8, hide_messages = $9, body = $10, body_format = $11, headers = $12, per_match = $13,
		       next_check_at = coalesce(checked_at + make_interval(mins => $4), now()),
		       quiet_sent = quiet_sent AND trigger = $5
		 WHERE account_id = $1 AND id = $2`,
		accountID, id, set.SearchID, set.EveryMinutes, set.Trigger, set.Threshold, set.Timezone, set.URL, set.HideMessages,
		set.Body, set.BodyFormat, set.Headers, set.PerMatch)
	if err != nil {
		return fkError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetActive turns an alert on or off. Turned back on, it starts afresh from
// new events, rather than reporting everything since it was turned off.
func (s *Store) SetActive(ctx context.Context, accountID, id int64, active bool) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE alerts SET active = $3,
		       last_event_id = CASE WHEN $3 AND NOT active THEN NULL ELSE last_event_id END,
		       next_check_at = CASE WHEN $3 AND NOT active THEN now() ELSE next_check_at END,
		       last_error = CASE WHEN $3 AND NOT active THEN '' ELSE last_error END,
		       failures = CASE WHEN $3 AND NOT active THEN 0 ELSE failures END,
		       quiet_sent = CASE WHEN $3 AND NOT active THEN false ELSE quiet_sent END
		 WHERE account_id = $1 AND id = $2`, accountID, id, active)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) Delete(ctx context.Context, accountID, id int64) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM alerts WHERE account_id = $1 AND id = $2`, accountID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
