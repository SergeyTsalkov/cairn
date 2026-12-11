// Package intakes manages intakes: the ports logs arrive on, each owned by one account.
package intakes

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound  = errors.New("intake not found")
	ErrPortInUse = errors.New("another intake already uses that protocol and port")
	ErrNoAccount = errors.New("account not found")
)

type Intake struct {
	ID          int64
	CreatedAt   time.Time
	AccountID   int64
	AccountName string
	GroupID     *int64
	GroupName   string
	Name        string
	Protocol    string // "udp" or "tcp"
	Port        int
	AutoAdd     bool
	KeepMonths  int
}

// Listen returns e.g. "udp/5514", the form intakes are identified by.
func (i Intake) Listen() string { return fmt.Sprintf("%s/%d", i.Protocol, i.Port) }

// ParseListen parses "udp/5514" or "tcp/6514".
func ParseListen(s string) (protocol string, port int, err error) {
	proto, p, ok := strings.Cut(strings.ToLower(strings.TrimSpace(s)), "/")
	if !ok || (proto != "udp" && proto != "tcp") {
		return "", 0, fmt.Errorf("listen must look like udp/5514 or tcp/5514, got %q", s)
	}
	port, err = strconv.Atoi(p)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("invalid port in %q", s)
	}
	return proto, port, nil
}

type Store struct {
	db *pgxpool.Pool
}

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// List returns intakes, optionally only one account's, ordered by port.
func (s *Store) List(ctx context.Context, accountName string) ([]Intake, error) {
	q := `SELECT i.id, i.created_at, i.account_id, a.name, i.group_id, coalesce(g.name, ''),
	             i.name, i.protocol, i.port, i.auto_add, i.keep_months
	        FROM intakes i
	        JOIN accounts a ON a.id = i.account_id
	        LEFT JOIN groups g ON g.id = i.group_id`
	var args []any
	if accountName != "" {
		q += ` WHERE lower(a.name) = lower($1)`
		args = append(args, strings.TrimSpace(accountName))
	}
	rows, err := s.db.Query(ctx, q+` ORDER BY i.port, i.protocol`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Intake, error) {
		var i Intake
		err := r.Scan(&i.ID, &i.CreatedAt, &i.AccountID, &i.AccountName, &i.GroupID, &i.GroupName,
			&i.Name, &i.Protocol, &i.Port, &i.AutoAdd, &i.KeepMonths)
		return i, err
	})
}

type NewIntake struct {
	AccountName string
	Name        string
	Listen      string // "udp/5514"
	AutoAdd     bool
	KeepMonths  int
	// GroupName, if set, is the group new systems join; created if missing.
	GroupName string
}

func (s *Store) Create(ctx context.Context, n NewIntake) (*Intake, error) {
	proto, port, err := ParseListen(n.Listen)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(n.Name) == "" {
		return nil, fmt.Errorf("intake name is required")
	}
	if n.KeepMonths < 1 || n.KeepMonths > 120 {
		return nil, fmt.Errorf("keep months must be between 1 and 120")
	}
	var id int64
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var accountID int64
		err := tx.QueryRow(ctx, `SELECT id FROM accounts WHERE lower(name) = lower($1)`,
			strings.TrimSpace(n.AccountName)).Scan(&accountID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoAccount
		}
		if err != nil {
			return err
		}
		var groupID *int64
		if g := strings.TrimSpace(n.GroupName); g != "" {
			var gid int64
			err := tx.QueryRow(ctx, `
				INSERT INTO groups (account_id, name) VALUES ($1, $2)
				ON CONFLICT (account_id, name) DO UPDATE SET name = EXCLUDED.name
				RETURNING id`, accountID, g).Scan(&gid)
			if err != nil {
				return err
			}
			groupID = &gid
		}
		return tx.QueryRow(ctx, `
			INSERT INTO intakes (account_id, group_id, name, protocol, port, auto_add, keep_months)
			VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
			accountID, groupID, strings.TrimSpace(n.Name), proto, port, n.AutoAdd, n.KeepMonths).Scan(&id)
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return nil, ErrPortInUse
	}
	if err != nil {
		return nil, err
	}
	s.Notify(ctx)
	all, err := s.List(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, i := range all {
		if i.ID == id {
			return &i, nil
		}
	}
	return nil, ErrNotFound
}

// Delete removes the intake listening on e.g. "udp/5514". Its stored logs stay
// until they expire.
func (s *Store) Delete(ctx context.Context, listen string) error {
	proto, port, err := ParseListen(listen)
	if err != nil {
		return err
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM intakes WHERE protocol = $1 AND port = $2`, proto, port)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	s.Notify(ctx)
	return nil
}
