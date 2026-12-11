package webapp

import (
	"errors"
	"net/url"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/logwatcher/logserver/internal/accounts"
)

func loginOf(c fiber.Ctx) *accounts.Login { return c.Locals(loginKey).(*accounts.Login) }

// idParam reads a numeric route parameter; 0 if it isn't one.
func idParam(c fiber.Ctx, name string) int64 {
	id, err := strconv.ParseInt(c.Params(name), 10, 64)
	if err != nil || id < 1 {
		return 0
	}
	return id
}

// formValues returns every value of a repeated form field, such as checkboxes.
func formValues(c fiber.Ctx, name string) []string {
	var out []string
	for _, v := range c.Request().PostArgs().PeekMulti(name) {
		out = append(out, string(v))
	}
	return out
}

// formIDs is formValues as IDs, skipping anything that isn't one.
func formIDs(c fiber.Ctx, name string) []int64 {
	out := []int64{}
	for _, v := range formValues(c, name) {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// optionalID parses a select's value: "" or "0" means none.
func optionalID(v string) *int64 {
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id < 1 {
		return nil
	}
	return &id
}

// notFound renders a plain "not found" page.
func (s *Server) notFound(c fiber.Ctx, what string) error {
	return s.render(c, fiber.StatusNotFound, "notfound", fiber.Map{"Title": "Not found", "What": what})
}

// saved redirects after a successful change, with a note for the next page.
func saved(c fiber.Ctx, to, note string) error {
	u, _ := url.Parse(to)
	q := u.Query()
	q.Set("note", note)
	u.RawQuery = q.Encode()
	return c.Redirect().Status(fiber.StatusSeeOther).To(u.String())
}

// activity classes a last-seen time, as the dashboard's coloured dots show it.
func activity(t *time.Time) string {
	switch {
	case t == nil:
		return "never"
	case time.Since(*t) < time.Hour:
		return "recent"
	case time.Since(*t) < 24*time.Hour:
		return "hour"
	default:
		return "day"
	}
}

var activityText = map[string]string{
	"never":  "No events yet",
	"recent": "Recent activity",
	"hour":   "Inactive for over an hour",
	"day":    "Inactive for over a day",
}

// seenText says when events were last seen, e.g. "Events last seen 3 min ago".
func seenText(t *time.Time) string {
	if t == nil {
		return "No events yet"
	}
	return "Events last seen " + ago(*t)
}

// invalid unwraps a user-facing validation message, if err is one.
func invalid[T interface {
	*E
	error
}, E any](err error) (string, bool) {
	var e T
	if errors.As(err, &e) {
		return e.Error(), true
	}
	return "", false
}
