package webapp

import (
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/logwatcher/logserver/internal/accounts"
)

type systemRow struct {
	Name     string
	Groups   []string
	IPs      string
	LastSeen string // relative, e.g. "3 min ago"; "" if never
	SeenAt   string // absolute, in the viewer's timezone
}

type intakeRow struct {
	Name       string
	Protocol   string
	Port       int
	Group      string
	AutoAdd    bool
	KeepMonths int
	Created    string
}

// home is a placeholder dashboard: it lists what the account has, as a smoke test
// that login and data access work. The log viewer replaces it in a later milestone.
func (s *Server) home(c fiber.Ctx) error {
	l := c.Locals(loginKey).(*accounts.Login)
	ctx := c.Context()
	loc := s.location(c)

	rows, err := s.db.Query(ctx, `
		SELECT s.name,
		       coalesce((SELECT array_agg(g.name ORDER BY g.name)
		                   FROM group_system gs JOIN groups g ON g.id = gs.group_id
		                  WHERE gs.system_id = s.id), '{}'),
		       coalesce((SELECT string_agg(host(ip), ', ' ORDER BY ip)
		                   FROM system_ip WHERE system_id = s.id), ''),
		       s.last_seen_at
		  FROM systems s
		 WHERE s.account_id = $1
		 ORDER BY s.name`, l.AccountID)
	if err != nil {
		return err
	}
	var systems []systemRow
	for rows.Next() {
		var r systemRow
		var seen *time.Time
		if err := rows.Scan(&r.Name, &r.Groups, &r.IPs, &seen); err != nil {
			return err
		}
		if seen != nil {
			r.LastSeen, r.SeenAt = ago(*seen), formatTime(*seen, loc)
		}
		systems = append(systems, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = s.db.Query(ctx, `
		SELECT i.name, i.protocol, i.port, coalesce(g.name, ''), i.auto_add, i.keep_months, i.created_at
		  FROM intakes i LEFT JOIN groups g ON g.id = i.group_id
		 WHERE i.account_id = $1
		 ORDER BY i.port`, l.AccountID)
	if err != nil {
		return err
	}
	var intakes []intakeRow
	for rows.Next() {
		var r intakeRow
		var created time.Time
		if err := rows.Scan(&r.Name, &r.Protocol, &r.Port, &r.Group, &r.AutoAdd, &r.KeepMonths, &created); err != nil {
			return err
		}
		r.Created = formatTime(created, loc)
		intakes = append(intakes, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	var groups int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM groups WHERE account_id = $1`, l.AccountID).Scan(&groups); err != nil {
		return err
	}

	return s.render(c, fiber.StatusOK, "home", fiber.Map{
		"Title":   "Dashboard",
		"Nav":     "overview",
		"Systems": systems,
		"Intakes": intakes,
		"Groups":  groups,
	})
}
