// Package accounts manages tenants (accounts) and the people who log in to them (logins).
//
// An account owns all data; a login belongs to exactly one account and can do
// anything within it. Both are created only through cairnctl.
package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

const MinPasswordLength = 8

var (
	ErrAccountNotFound = errors.New("account not found")
	ErrAccountExists   = errors.New("an account with that name already exists")
	ErrAccountInUse    = errors.New("account still has logins, systems, groups or intakes")
	ErrLoginNotFound   = errors.New("login not found")
	ErrLoginExists     = errors.New("a login with that email already exists")
	ErrBadCredentials  = errors.New("invalid email or password")
)

type Account struct {
	ID        int64
	CreatedAt time.Time
	Name      string
}

// AccountSummary is an account with counts of what it owns.
type AccountSummary struct {
	Account
	Logins, Systems, Groups, Intakes int
}

func (s AccountSummary) Empty() bool {
	return s.Logins+s.Systems+s.Groups+s.Intakes == 0
}

type Login struct {
	ID                 int64
	CreatedAt          time.Time
	AccountID          int64
	AccountName        string
	Email              string
	SessionsValidAfter time.Time
	Name               string // optional display name, set on the profile page
	Prefs              Prefs
}

// Prefs are a login's event viewer preferences.
type Prefs struct {
	// Which parts of messages become search links.
	LinkIPs    bool `json:"link_ips"`
	LinkEmails bool `json:"link_emails"`
	LinkUUIDs  bool `json:"link_uuids"`
	LinkURLs   bool `json:"link_urls"`
	// Favicon marks the tab when live events arrive while it's in the background.
	Favicon bool `json:"favicon"`
	// WatchDays is how far back the Watch page looks, in days.
	WatchDays int `json:"watch_days"`
	// WatchAutoSeen marks new lines seen while the Watch page is in view.
	WatchAutoSeen bool `json:"watch_auto_seen"`
}

// DefaultPrefs apply to settings a login hasn't changed.
func DefaultPrefs() Prefs { return Prefs{LinkIPs: true, Favicon: true, WatchDays: 7} }

// Display is the name to show for a login: its name, or else its email.
func (l *Login) Display() string {
	if l.Name != "" {
		return l.Name
	}
	return l.Email
}

type Store struct {
	db *pgxpool.Pool
}

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// NormalizeEmail trims and lowercases an email so lookups are case-insensitive.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// ---- accounts ----

func (s *Store) CreateAccount(ctx context.Context, name string) (*Account, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return nil, fmt.Errorf("account name must be 1-200 characters")
	}
	var a Account
	err := s.db.QueryRow(ctx,
		`INSERT INTO accounts (name) VALUES ($1) RETURNING id, created_at, name`, name,
	).Scan(&a.ID, &a.CreatedAt, &a.Name)
	if isUniqueViolation(err) {
		return nil, ErrAccountExists
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) ListAccounts(ctx context.Context) ([]AccountSummary, error) {
	rows, err := s.db.Query(ctx, `
		SELECT a.id, a.created_at, a.name,
		       (SELECT count(*) FROM logins  WHERE account_id = a.id),
		       (SELECT count(*) FROM systems WHERE account_id = a.id),
		       (SELECT count(*) FROM groups  WHERE account_id = a.id),
		       (SELECT count(*) FROM intakes WHERE account_id = a.id)
		  FROM accounts a ORDER BY lower(a.name)`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AccountSummary, error) {
		var a AccountSummary
		err := r.Scan(&a.ID, &a.CreatedAt, &a.Name, &a.Logins, &a.Systems, &a.Groups, &a.Intakes)
		return a, err
	})
}

func (s *Store) accountSummary(ctx context.Context, name string) (*AccountSummary, error) {
	list, err := s.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range list {
		if strings.EqualFold(a.Name, strings.TrimSpace(name)) {
			return &a, nil
		}
	}
	return nil, ErrAccountNotFound
}

// DeleteAccount removes an account. Unless purge is set, it refuses when the
// account still owns anything; with purge, everything it owns is deleted too.
func (s *Store) DeleteAccount(ctx context.Context, name string, purge bool) error {
	a, err := s.accountSummary(ctx, name)
	if err != nil {
		return err
	}
	if !purge && !a.Empty() {
		return fmt.Errorf("%w (%d logins, %d systems, %d groups, %d intakes)",
			ErrAccountInUse, a.Logins, a.Systems, a.Groups, a.Intakes)
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// syslog_events has no foreign keys (see its migration), so delete
		// its rows explicitly; everything else cascades from accounts.
		if _, err := tx.Exec(ctx, `DELETE FROM syslog_events WHERE account_id = $1`, a.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM accounts WHERE id = $1`, a.ID)
		return err
	})
}

// ---- logins ----

func validatePassword(password string) error {
	if len(password) < MinPasswordLength {
		return fmt.Errorf("password must be at least %d characters", MinPasswordLength)
	}
	if len(password) > 72 {
		// bcrypt silently ignores bytes past 72; refuse rather than surprise.
		return fmt.Errorf("password must be at most 72 bytes")
	}
	return nil
}

func hash(password string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(h), err
}

const loginCols = `l.id, l.created_at, l.account_id, a.name, l.email, l.sessions_valid_after, l.name, l.prefs`
const loginFrom = ` FROM logins l JOIN accounts a ON a.id = l.account_id `

func scanLogin(row pgx.Row, extra ...any) (*Login, error) {
	var l Login
	var prefs []byte
	dest := append([]any{&l.ID, &l.CreatedAt, &l.AccountID, &l.AccountName, &l.Email, &l.SessionsValidAfter,
		&l.Name, &prefs}, extra...)
	err := row.Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrLoginNotFound
	}
	if err != nil {
		return nil, err
	}
	l.Prefs = DefaultPrefs() // keys missing from the stored JSON keep these
	if err := json.Unmarshal(prefs, &l.Prefs); err != nil {
		return nil, fmt.Errorf("login %d preferences: %w", l.ID, err)
	}
	return &l, nil
}

func (s *Store) CreateLogin(ctx context.Context, accountName, email, password string) (*Login, error) {
	email = NormalizeEmail(email)
	if !strings.Contains(email, "@") {
		return nil, fmt.Errorf("invalid email %q", email)
	}
	if err := validatePassword(password); err != nil {
		return nil, err
	}
	var accountID int64
	err := s.db.QueryRow(ctx, `SELECT id FROM accounts WHERE lower(name) = lower($1)`,
		strings.TrimSpace(accountName)).Scan(&accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAccountNotFound
	}
	if err != nil {
		return nil, err
	}
	h, err := hash(password)
	if err != nil {
		return nil, err
	}
	var id int64
	err = s.db.QueryRow(ctx,
		`INSERT INTO logins (account_id, email, password) VALUES ($1, $2, $3) RETURNING id`,
		accountID, email, h).Scan(&id)
	if isUniqueViolation(err) {
		return nil, ErrLoginExists
	}
	if err != nil {
		return nil, err
	}
	return s.GetLogin(ctx, id)
}

func (s *Store) GetLogin(ctx context.Context, id int64) (*Login, error) {
	return scanLogin(s.db.QueryRow(ctx, `SELECT `+loginCols+loginFrom+`WHERE l.id = $1`, id))
}

// ListLogins lists logins, optionally only those of one account.
func (s *Store) ListLogins(ctx context.Context, accountName string) ([]Login, error) {
	q := `SELECT ` + loginCols + loginFrom
	args := []any{}
	if accountName != "" {
		if _, err := s.accountSummary(ctx, accountName); err != nil {
			return nil, err
		}
		q += `WHERE lower(a.name) = lower($1) `
		args = append(args, strings.TrimSpace(accountName))
	}
	rows, err := s.db.Query(ctx, q+`ORDER BY lower(a.name), l.email`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Login
	for rows.Next() {
		l, err := scanLogin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// SetPassword changes a login's password and revokes all its sessions.
func (s *Store) SetPassword(ctx context.Context, email, password string) error {
	if err := validatePassword(password); err != nil {
		return err
	}
	h, err := hash(password)
	if err != nil {
		return err
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE logins SET password = $2, sessions_valid_after = clock_timestamp() WHERE lower(email) = $1`,
		NormalizeEmail(email), h)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLoginNotFound
	}
	return nil
}

// RevokeSessions logs a login out everywhere.
func (s *Store) RevokeSessions(ctx context.Context, loginID int64) error {
	_, err := s.db.Exec(ctx,
		`UPDATE logins SET sessions_valid_after = clock_timestamp() WHERE id = $1`, loginID)
	return err
}

func (s *Store) DeleteLogin(ctx context.Context, email string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM logins WHERE lower(email) = $1`, NormalizeEmail(email))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLoginNotFound
	}
	return nil
}

// dummyHash is compared against when the email doesn't exist, so a login attempt
// takes about the same time either way and doesn't reveal which emails are registered.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("not-a-real-password"), bcrypt.DefaultCost)

// Authenticate checks an email/password pair.
func (s *Store) Authenticate(ctx context.Context, email, password string) (*Login, error) {
	var h string
	l, err := scanLogin(s.db.QueryRow(ctx,
		`SELECT `+loginCols+`, l.password`+loginFrom+`WHERE lower(l.email) = $1`,
		NormalizeEmail(email)), &h)
	if errors.Is(err, ErrLoginNotFound) {
		bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return nil, ErrBadCredentials
	}
	if err != nil {
		return nil, err
	}
	if bcrypt.CompareHashAndPassword([]byte(h), []byte(password)) != nil {
		return nil, ErrBadCredentials
	}
	return l, nil
}

// AccountLogins lists an account's logins by email.
func (s *Store) AccountLogins(ctx context.Context, accountID int64) ([]Login, error) {
	rows, err := s.db.Query(ctx, `SELECT `+loginCols+loginFrom+`WHERE l.account_id = $1 ORDER BY l.email`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Login
	for rows.Next() {
		l, err := scanLogin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// SetName sets a login's display name ("" for none).
func (s *Store) SetName(ctx context.Context, loginID int64, name string) error {
	name = strings.TrimSpace(name)
	if len(name) > 200 {
		return fmt.Errorf("name is too long")
	}
	_, err := s.db.Exec(ctx, `UPDATE logins SET name = $2 WHERE id = $1`, loginID, name)
	return err
}

// SetPrefs saves a login's viewer preferences.
func (s *Store) SetPrefs(ctx context.Context, loginID int64, p Prefs) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE logins SET prefs = $2 WHERE id = $1`, loginID, b)
	return err
}
