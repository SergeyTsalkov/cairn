package webapp

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/session"
)

// The browser reports its timezone (static/app.js): on the login form, and
// again whenever it no longer matches the session, e.g. after travelling.

func validTimezone(tz string) bool {
	if tz == "" || tz == "Local" || len(tz) > 64 {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

// location returns the logged-in user's timezone, defaulting to UTC.
func (s *Server) location(c fiber.Ctx) *time.Location {
	if sess, ok := c.Locals(sessionKey).(session.Session); ok && sess.TZ != "" {
		if loc, err := time.LoadLocation(sess.TZ); err == nil {
			return loc
		}
	}
	return time.UTC
}

func (s *Server) setTimezone(c fiber.Ctx) error {
	tz := c.FormValue("tz")
	if !validTimezone(tz) {
		return c.SendStatus(fiber.StatusBadRequest)
	}
	sess := c.Locals(sessionKey).(session.Session)
	sess.TZ = tz
	if err := s.setSession(c, sess); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// formatTime renders a timestamp in the viewer's timezone.
func formatTime(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02 15:04 MST")
}

// ago renders how long ago t was, coarsely: "just now", "5 min ago", "3 h ago", "12 d ago".
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d d ago", int(d.Hours()/24))
	}
}

// commas formats n with thousands separators: 12,345.
func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		s = "-" + s
	}
	return s
}
