package webapp

import (
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/groups"
)

// groupPageSize is how many systems a group's page lists at a time.
const groupPageSize = 50

type sysRow struct {
	ID       int64
	Name     string
	URL      string
	Activity string
	Seen     string
	SeenAt   string
	Events   string
}

type pageLink struct {
	N       int
	URL     string
	Current bool
}

// groupDetails lists a group's saved searches and systems; /groups/all is
// every system.
func (s *Server) groupDetails(c fiber.Ctx) error {
	l := loginOf(c)
	ctx := c.Context()
	loc := s.location(c)

	var id int64
	name, groupName := "All Systems", ""
	if c.Params("id") != "all" {
		id = idParam(c, "id")
		g, _, err := s.groups.Get(ctx, l.AccountID, id)
		if errors.Is(err, groups.ErrNotFound) || id == 0 {
			return s.notFound(c, "That group doesn't exist.")
		}
		if err != nil {
			return err
		}
		name, groupName = g.Name, g.Name
	}

	filter := strings.TrimSpace(c.Query("filter"))
	page, _ := strconv.Atoi(c.Query("page"))
	if page < 1 {
		page = 1
	}
	list, total, err := s.groups.Systems(ctx, l.AccountID, id, filter, (page-1)*groupPageSize, groupPageSize)
	if err != nil {
		return err
	}
	var rows []sysRow
	for _, sy := range list {
		r := sysRow{ID: sy.ID, Name: sy.Name, URL: "/systems/" + strconv.FormatInt(sy.ID, 10),
			Activity: activity(sy.LastSeen), Events: eventsURL("", "host:"+quoteTerm(sy.Name))}
		if sy.LastSeen != nil {
			r.Seen, r.SeenAt = "last seen "+ago(*sy.LastSeen), formatTime(*sy.LastSeen, loc)
		} else {
			r.Seen = "no events yet"
		}
		rows = append(rows, r)
	}
	pages := (total + groupPageSize - 1) / groupPageSize
	var links []pageLink
	if pages > 1 {
		for n := 1; n <= pages; n++ {
			v := url.Values{}
			if filter != "" {
				v.Set("filter", filter)
			}
			v.Set("page", strconv.Itoa(n))
			links = append(links, pageLink{n, groupPath(id) + "?" + v.Encode(), n == page})
		}
	}

	all, err := s.searches.List(ctx, l.AccountID)
	if err != nil {
		return err
	}
	var saved []searchLink
	for _, sr := range all {
		if (sr.GroupID == nil && id == 0) || (sr.GroupID != nil && *sr.GroupID == id) {
			saved = append(saved, newSearchLink(sr))
		}
	}
	searchURL := "/searches/new"
	if id != 0 {
		searchURL += "?group=" + strconv.FormatInt(id, 10)
	}
	data := fiber.Map{
		"Title": name, "Heading": name, "Nav": "dashboard",
		"GroupID": id, "Searches": saved, "Systems": rows, "Total": total,
		"Filter": filter, "Pages": links, "Page": page, "PageCount": pages,
		"EventsURL": eventsURL(groupName, ""), "SearchURL": searchURL,
		"Note": c.Query("note"),
	}
	if page > 1 && len(links) > 0 {
		data["PrevURL"] = links[page-2].URL
	}
	if page < pages {
		data["NextURL"] = links[page].URL
	}
	if id != 0 {
		data["EditURL"] = groupPath(id) + "/edit"
	}
	return s.render(c, fiber.StatusOK, "group", data)
}

type pick struct {
	ID      int64
	Name    string
	Checked bool
}

// groupForm shows the create or edit form.
func (s *Server) groupForm(c fiber.Ctx) error {
	l := loginOf(c)
	var g groups.Group
	var picked []int64
	if c.Params("id") != "" {
		id := idParam(c, "id")
		gp, p, err := s.groups.Get(c.Context(), l.AccountID, id)
		if errors.Is(err, groups.ErrNotFound) || id == 0 {
			return s.notFound(c, "That group doesn't exist.")
		}
		if err != nil {
			return err
		}
		g, picked = *gp, p
	}
	return s.renderGroupForm(c, fiber.StatusOK, g, picked, "")
}

func (s *Server) renderGroupForm(c fiber.Ctx, status int, g groups.Group, picked []int64, problem string) error {
	l := loginOf(c)
	all, _, err := s.groups.Systems(c.Context(), l.AccountID, 0, "", 0, 100000)
	if err != nil {
		return err
	}
	isPicked := map[int64]bool{}
	for _, id := range picked {
		isPicked[id] = true
	}
	var picks []pick
	for _, sy := range all {
		picks = append(picks, pick{sy.ID, sy.Name, isPicked[sy.ID]})
	}
	title := "Create group"
	action := "/groups"
	if g.ID != 0 {
		title = g.Name + " settings"
		action = groupPath(g.ID)
	}
	return s.render(c, status, "group_form", fiber.Map{
		"Title": title, "Heading": title, "Nav": "dashboard",
		"Group": g, "Include": strings.Join(g.Include, ", "), "Picks": picks,
		"Action": action, "Problem": problem,
	})
}

// saveGroup handles both create (POST /groups) and update (POST /groups/:id).
func (s *Server) saveGroup(c fiber.Ctx) error {
	l := loginOf(c)
	var id int64
	if c.Params("id") != "" {
		if id = idParam(c, "id"); id == 0 {
			return s.notFound(c, "That group doesn't exist.")
		}
	}
	g := groups.Group{ID: id, Name: c.FormValue("name")}
	picked := formIDs(c, "system")
	include, err := groups.ParseInclude(c.FormValue("include"))
	if err == nil {
		g.Include = include
		id, err = s.groups.Save(c.Context(), l.AccountID, id, g.Name, include, picked)
	}
	if msg, ok := invalid[*groups.InvalidError](err); ok {
		return s.renderGroupFormRaw(c, g, picked, msg)
	}
	if errors.Is(err, groups.ErrNameTaken) {
		return s.renderGroupFormRaw(c, g, picked, "Another group is already called that.")
	}
	if errors.Is(err, groups.ErrNotFound) {
		return s.notFound(c, "That group doesn't exist.")
	}
	if err != nil {
		return err
	}
	return saved(c, groupPath(id), "Group saved.")
}

// renderGroupFormRaw re-shows the form with what was typed, and a problem.
func (s *Server) renderGroupFormRaw(c fiber.Ctx, g groups.Group, picked []int64, problem string) error {
	if g.Include == nil {
		g.Include = []string{strings.TrimSpace(c.FormValue("include"))}
	}
	return s.renderGroupForm(c, fiber.StatusUnprocessableEntity, g, picked, problem)
}

func (s *Server) deleteGroup(c fiber.Ctx) error {
	l := loginOf(c)
	err := s.groups.Delete(c.Context(), l.AccountID, idParam(c, "id"))
	if errors.Is(err, groups.ErrNotFound) {
		return s.notFound(c, "That group doesn't exist.")
	}
	if err != nil {
		return err
	}
	return saved(c, "/", "Group deleted.")
}

type groupPick struct {
	ID        int64
	Name      string
	Checked   bool
	ByPattern string // the patterns that include it, if any
}

// system shows one system: when it was last seen, its addresses and groups.
func (s *Server) system(c fiber.Ctx) error {
	l := loginOf(c)
	id := idParam(c, "id")
	d, err := s.groups.System(c.Context(), l.AccountID, id)
	if errors.Is(err, groups.ErrNotFound) || id == 0 {
		return s.notFound(c, "That system doesn't exist.")
	}
	if err != nil {
		return err
	}
	names, err := s.groups.Names(c.Context(), l.AccountID)
	if err != nil {
		return err
	}
	in := func(ids []int64, id int64) bool {
		for _, x := range ids {
			if x == id {
				return true
			}
		}
		return false
	}
	var picks []groupPick
	for _, g := range names {
		p := groupPick{ID: g.ID, Name: g.Name, Checked: in(d.Picked, g.ID)}
		if in(d.ByPattern, g.ID) {
			p.ByPattern = strings.Join(g.Include, ", ")
		}
		picks = append(picks, p)
	}
	data := fiber.Map{
		"Title": d.Name, "Heading": d.Name, "Nav": "dashboard",
		"System": d, "Groups": picks, "Activity": activity(d.LastSeen),
		"EventsURL": eventsURL("", "host:"+quoteTerm(d.Name)),
		"Note":      c.Query("note"),
		"URL":       "/systems/" + strconv.FormatInt(id, 10),
	}
	del, err := s.deletions.ForSystem(c.Context(), l.AccountID, id)
	if err != nil {
		return err
	}
	if del != nil {
		data["Deleting"] = del
		data["Refresh"] = 5 // show progress without any script
	}
	if d.LastSeen != nil {
		data["Seen"], data["SeenAt"] = ago(*d.LastSeen), formatTime(*d.LastSeen, s.location(c))
	}
	return s.render(c, fiber.StatusOK, "system", data)
}

func (s *Server) saveSystem(c fiber.Ctx) error {
	l := loginOf(c)
	id := idParam(c, "id")
	err := s.groups.SetSystemGroups(c.Context(), l.AccountID, id, formIDs(c, "group"))
	if errors.Is(err, groups.ErrNotFound) {
		return s.notFound(c, "That system doesn't exist.")
	}
	if err != nil {
		return err
	}
	return saved(c, "/systems/"+strconv.FormatInt(id, 10), "Groups saved.")
}
