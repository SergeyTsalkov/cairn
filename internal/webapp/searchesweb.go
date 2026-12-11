package webapp

import (
	"errors"
	"strconv"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/alerts"
	"cairn/internal/searches"
)

// searchForm shows the create form (prefilled from ?q= and ?group=, as the
// viewer's Save Search button and the dashboard link) or the edit form.
func (s *Server) searchForm(c fiber.Ctx) error {
	l := loginOf(c)
	sr := searches.Search{OnDashboard: true, Query: c.Query("q"), GroupID: optionalID(c.Query("group"))}
	if gname := c.Query("groupname"); gname != "" && sr.GroupID == nil {
		// From the viewer, which knows groups by name.
		if names, err := s.groups.Names(c.Context(), l.AccountID); err == nil {
			for _, g := range names {
				if g.Name == gname {
					id := g.ID
					sr.GroupID = &id
				}
			}
		}
	}
	if c.Params("id") != "" {
		id := idParam(c, "id")
		found, err := s.searches.Get(c.Context(), l.AccountID, id)
		if errors.Is(err, searches.ErrNotFound) || id == 0 {
			return s.notFound(c, "That saved search doesn't exist.")
		}
		if err != nil {
			return err
		}
		sr = *found
	}
	return s.renderSearchForm(c, fiber.StatusOK, sr, "")
}

func (s *Server) renderSearchForm(c fiber.Ctx, status int, sr searches.Search, problem string) error {
	names, err := s.groups.Names(c.Context(), loginOf(c).AccountID)
	if err != nil {
		return err
	}
	title, action := "Create saved search", "/searches"
	if sr.ID != 0 {
		title, action = "Edit saved search", "/searches/"+strconv.FormatInt(sr.ID, 10)
	}
	var gid int64
	if sr.GroupID != nil {
		gid = *sr.GroupID
	}
	var alertList []alerts.Alert
	if sr.ID != 0 {
		if alertList, err = s.alerts.List(c.Context(), loginOf(c).AccountID, sr.ID); err != nil {
			return err
		}
	}
	return s.render(c, status, "search_form", fiber.Map{
		"Title": title, "Heading": title, "Nav": "dashboard",
		"Search": sr, "GroupID": gid, "Groups": names, "Action": action, "Problem": problem,
		"EventsURL": eventsURL(sr.GroupName, sr.Query), "Alerts": s.alertViews(c, alertList),
	})
}

func (s *Server) saveSearch(c fiber.Ctx) error {
	l := loginOf(c)
	sr := searches.Search{
		Name:        c.FormValue("name"),
		Query:       c.FormValue("query"),
		GroupID:     optionalID(c.FormValue("group")),
		OnDashboard: c.FormValue("dashboard") != "",
	}
	if c.Params("id") != "" {
		if sr.ID = idParam(c, "id"); sr.ID == 0 {
			return s.notFound(c, "That saved search doesn't exist.")
		}
	}
	id, err := s.searches.Save(c.Context(), l.AccountID, sr)
	if msg, ok := invalid[*searches.InvalidError](err); ok {
		return s.renderSearchForm(c, fiber.StatusUnprocessableEntity, sr, msg)
	}
	if errors.Is(err, searches.ErrNotFound) {
		return s.notFound(c, "That saved search doesn't exist.")
	}
	if err != nil {
		return err
	}
	to := "/groups/all"
	if sr.GroupID != nil {
		to = groupPath(*sr.GroupID)
	}
	_ = id
	return saved(c, to, "Saved search \""+sr.Name+"\" saved.")
}

func (s *Server) deleteSearch(c fiber.Ctx) error {
	l := loginOf(c)
	err := s.searches.Delete(c.Context(), l.AccountID, idParam(c, "id"))
	if errors.Is(err, searches.ErrNotFound) {
		return s.notFound(c, "That saved search doesn't exist.")
	}
	if err != nil {
		return err
	}
	return saved(c, "/", "Saved search deleted.")
}
