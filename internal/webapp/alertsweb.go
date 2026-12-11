package webapp

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/alerts"
)

// commonZones are offered in the alert form's timezone box; any IANA name works.
var commonZones = []string{
	"UTC", "America/New_York", "America/Chicago", "America/Denver", "America/Phoenix", "America/Los_Angeles",
	"America/Anchorage", "Pacific/Honolulu", "America/Toronto", "America/Vancouver", "America/Mexico_City",
	"America/Sao_Paulo", "Europe/London", "Europe/Dublin", "Europe/Lisbon", "Europe/Paris", "Europe/Berlin",
	"Europe/Amsterdam", "Europe/Madrid", "Europe/Rome", "Europe/Stockholm", "Europe/Warsaw", "Europe/Athens",
	"Europe/Kyiv", "Europe/Istanbul", "Europe/Moscow", "Africa/Johannesburg", "Asia/Dubai", "Asia/Kolkata",
	"Asia/Singapore", "Asia/Shanghai", "Asia/Hong_Kong", "Asia/Tokyo", "Asia/Seoul", "Australia/Perth",
	"Australia/Sydney", "Pacific/Auckland",
}

type alertView struct {
	alerts.Alert
	URL      string
	Status   string // what to show about delivery
	Problem  bool
	ShortURL string
}

func (s *Server) alertViews(c fiber.Ctx, list []alerts.Alert) []alertView {
	out := make([]alertView, 0, len(list))
	for _, a := range list {
		v := alertView{Alert: a, URL: "/alerts/" + strconv.FormatInt(a.ID, 10), ShortURL: a.URL}
		if len(v.ShortURL) > 60 {
			v.ShortURL = v.ShortURL[:57] + "…"
		}
		switch {
		case !a.Active:
			v.Status = "Deactivated"
		case a.LastError != "":
			v.Status, v.Problem = "Failing: "+a.LastError, true
		case a.LastSentAt != nil:
			v.Status = "Last sent " + ago(*a.LastSentAt)
		default:
			v.Status = "Hasn't fired yet"
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) alertList(c fiber.Ctx) error {
	l := loginOf(c)
	list, err := s.alerts.List(c.Context(), l.AccountID, 0)
	if err != nil {
		return err
	}
	filter := strings.TrimSpace(c.Query("filter"))
	if filter != "" {
		kept := list[:0]
		for _, a := range list {
			if strings.Contains(strings.ToLower(a.SearchName+" "+a.Where()), strings.ToLower(filter)) {
				kept = append(kept, a)
			}
		}
		list = kept
	}
	searchList, err := s.searches.List(c.Context(), l.AccountID)
	if err != nil {
		return err
	}
	return s.render(c, fiber.StatusOK, "alerts", fiber.Map{
		"Title": "Alerts", "Heading": "Alerts", "Nav": "alerts", "Note": c.Query("note"),
		"Alerts": s.alertViews(c, list), "Filter": filter, "HaveSearches": len(searchList) > 0,
	})
}

// alertForm shows a new alert (for ?search=ID, or with a search to choose)
// or an existing one.
func (s *Server) alertForm(c fiber.Ctx) error {
	l := loginOf(c)
	a := &alerts.Alert{Settings: alerts.Settings{
		EveryMinutes: 10, Trigger: alerts.AtLeast, Threshold: 1, Timezone: s.location(c).String(),
	}, Active: true}
	if c.Params("id") != "" {
		found, err := s.alerts.Get(c.Context(), l.AccountID, idParam(c, "id"))
		if errors.Is(err, alerts.ErrNotFound) {
			return s.notFound(c, "That alert doesn't exist.")
		}
		if err != nil {
			return err
		}
		a = found
	} else if id := optionalID(c.Query("search")); id != nil {
		a.SearchID = *id
	}
	return s.renderAlertForm(c, fiber.StatusOK, a, c.Query("problem"), nil)
}

func (s *Server) renderAlertForm(c fiber.Ctx, status int, a *alerts.Alert, problem string, test *alerts.TestResult) error {
	l := loginOf(c)
	searchList, err := s.searches.List(c.Context(), l.AccountID)
	if err != nil {
		return err
	}
	// Show the chosen search's details, as on the edit page.
	for _, sr := range searchList {
		if sr.ID == a.SearchID {
			a.SearchName, a.Query, a.GroupName = sr.Name, sr.Query, sr.GroupName
		}
	}
	title, action := "Create Alert", "/alerts"
	if a.ID != 0 {
		title, action = "Edit Alert", "/alerts/"+strconv.FormatInt(a.ID, 10)
	}
	d := fiber.Map{
		"Title": title, "Heading": title, "Nav": "alerts", "Note": c.Query("note"),
		"Alert": a, "Searches": searchList, "Action": action, "Problem": problem,
		"Frequencies": alerts.Frequencies, "Zones": commonZones, "Test": test,
		"CheckPlaceholders": alerts.CheckPlaceholders, "MatchPlaceholders": alerts.MatchPlaceholders,
		"SearchURL": "/searches/" + strconv.FormatInt(a.SearchID, 10) + "/edit",
	}
	if a.ID != 0 && a.Active {
		next := a.NextCheckAt
		if next.Before(time.Now()) {
			next = time.Now()
		}
		d["NextCheck"] = formatTime(next, s.location(c))
	}
	if a.LastSentAt != nil {
		d["LastSent"] = formatTime(*a.LastSentAt, s.location(c)) + " (" + ago(*a.LastSentAt) + ")"
	}
	return s.render(c, status, "alert_form", d)
}

func alertSettings(c fiber.Ctx) alerts.Settings {
	every, _ := strconv.Atoi(c.FormValue("every"))
	threshold, _ := strconv.Atoi(strings.TrimSpace(c.FormValue("threshold")))
	set := alerts.Settings{
		EveryMinutes: every, Trigger: c.FormValue("trigger"), Threshold: threshold,
		Timezone: c.FormValue("timezone"), URL: c.FormValue("url"), HideMessages: c.FormValue("hide_messages") != "",
		Body: c.FormValue("body"), BodyFormat: c.FormValue("body_format"), Headers: c.FormValue("headers"),
		PerMatch: c.FormValue("per_match") != "",
	}
	if id := optionalID(c.FormValue("search")); id != nil {
		set.SearchID = *id
	}
	return set
}

func (s *Server) saveAlert(c fiber.Ctx) error {
	l := loginOf(c)
	set := alertSettings(c)
	var a *alerts.Alert
	if c.Params("id") != "" {
		found, err := s.alerts.Get(c.Context(), l.AccountID, idParam(c, "id"))
		if errors.Is(err, alerts.ErrNotFound) {
			return s.notFound(c, "That alert doesn't exist.")
		}
		if err != nil {
			return err
		}
		a = found
		set.SearchID = a.SearchID // fixed once made
		err = s.alerts.Update(c.Context(), l.AccountID, a.ID, set)
		if msg, ok := invalid[*alerts.InvalidError](err); ok {
			a.Settings = set
			return s.renderAlertForm(c, fiber.StatusUnprocessableEntity, a, msg, nil)
		}
		if err != nil {
			return err
		}
		return saved(c, "/alerts", "Alert saved.")
	}
	_, err := s.alerts.Create(c.Context(), l.AccountID, set)
	if msg, ok := invalid[*alerts.InvalidError](err); ok {
		return s.renderAlertForm(c, fiber.StatusUnprocessableEntity, &alerts.Alert{Settings: set, Active: true}, msg, nil)
	}
	if err != nil {
		return err
	}
	return saved(c, "/alerts", "Alert created. It counts matches from now on, "+alerts.EveryText(set.EveryMinutes)+".")
}

// alert loads the :id alert, rendering "not found" (and returning nil) if
// it isn't this account's.
func (s *Server) alert(c fiber.Ctx) (*alerts.Alert, error) {
	a, err := s.alerts.Get(c.Context(), loginOf(c).AccountID, idParam(c, "id"))
	if errors.Is(err, alerts.ErrNotFound) {
		return nil, s.notFound(c, "That alert doesn't exist.")
	}
	return a, err
}

func (s *Server) testAlert(c fiber.Ctx) error {
	a, err := s.alert(c)
	if a == nil {
		return err
	}
	// Shown on the alert's page rather than redirected to, so the request
	// and the answer can be seen.
	res, err := s.runner.Test(c.Context(), a)
	if err != nil {
		return err
	}
	return s.renderAlertForm(c, fiber.StatusOK, a, "", res)
}

func (s *Server) setAlertActive(c fiber.Ctx) error {
	a, err := s.alert(c)
	if a == nil {
		return err
	}
	active := c.FormValue("active") == "1"
	if err := s.alerts.SetActive(c.Context(), a.AccountID, a.ID, active); err != nil {
		return err
	}
	if active {
		return saved(c, "/alerts", "Alert activated. It counts matches from now on.")
	}
	return saved(c, "/alerts", "Alert deactivated.")
}

func (s *Server) deleteAlert(c fiber.Ctx) error {
	a, err := s.alert(c)
	if a == nil {
		return err
	}
	if err := s.alerts.Delete(c.Context(), a.AccountID, a.ID); err != nil {
		return err
	}
	return saved(c, "/alerts", "Alert deleted.")
}
