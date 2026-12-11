package webapp

import (
	"net/url"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/deletions"
	"cairn/internal/groups"
	"cairn/internal/searches"
)

// cardSystems is how many systems a dashboard card lists before "and N more".
const cardSystems = 10

type searchLink struct {
	Name, Query, URL, EditURL string
}

type card struct {
	ID          int64 // 0: All Systems
	Name        string
	Activity    string
	ActivityTxt string
	Seen        string
	SeenAt      string
	Searches    []searchLink
	Systems     []sysLink
	More        int
	MoreURL     string
	EventsURL   string
	DetailsURL  string
	EditURL     string // "" for All Systems
	SearchURL   string // create a search for this group
	ShowSystems bool   // open on the Systems tab (when there are no searches)
}

// sysLink is a system on a dashboard card: its name opens its events, and
// a pencil its settings, as saved searches do.
type sysLink struct {
	Name, URL, EditURL, Activity string
}

// systemEventsURL is the event viewer scoped to one system, as clicking a
// system in the viewer does.
func systemEventsURL(name string) string {
	return "/logs?" + url.Values{"system": {name}}.Encode()
}

// eventsURL is the event viewer for a group (name "" for all systems),
// optionally with a search.
func eventsURL(group, q string) string {
	v := url.Values{}
	if group != "" {
		v.Set("group", group)
	}
	if q != "" {
		v.Set("q", q)
	}
	if len(v) == 0 {
		return "/logs"
	}
	return "/logs?" + v.Encode()
}

func groupPath(id int64) string {
	if id == 0 {
		return "/groups/all"
	}
	return "/groups/" + strconv.FormatInt(id, 10)
}

func newCard(g *groups.Summary, loc *time.Location) card {
	c := card{
		ID: g.ID, Name: g.Name,
		Activity: activity(g.LastSeen), Seen: seenText(g.LastSeen),
		DetailsURL: groupPath(g.ID),
	}
	c.ActivityTxt = activityText[c.Activity]
	if g.LastSeen != nil {
		c.SeenAt = formatTime(*g.LastSeen, loc)
	}
	group := ""
	if g.ID != 0 {
		group = g.Name
		c.EditURL = groupPath(g.ID) + "/edit"
		c.SearchURL = "/searches/new?group=" + strconv.FormatInt(g.ID, 10)
	} else {
		c.SearchURL = "/searches/new"
	}
	c.EventsURL = eventsURL(group, "")
	for _, sy := range g.Sample {
		c.Systems = append(c.Systems, sysLink{sy.Name, systemEventsURL(sy.Name),
			"/systems/" + strconv.FormatInt(sy.ID, 10), activity(sy.LastSeen)})
	}
	if g.Members > len(g.Sample) {
		c.More = g.Members - len(g.Sample)
		c.MoreURL = c.DetailsURL
	}
	return c
}

func newSearchLink(sr searches.Search) searchLink {
	return searchLink{
		Name: sr.Name, Query: sr.Query,
		URL:     eventsURL(sr.GroupName, sr.Query),
		EditURL: "/searches/" + strconv.FormatInt(sr.ID, 10) + "/edit",
	}
}

// dashboard shows a card per group, plus All Systems first.
func (s *Server) dashboard(c fiber.Ctx) error {
	l := loginOf(c)
	ctx := c.Context()
	loc := s.location(c)

	all, err := s.groups.All(ctx, l.AccountID, cardSystems)
	if err != nil {
		return err
	}
	list, err := s.groups.List(ctx, l.AccountID, cardSystems)
	if err != nil {
		return err
	}
	saved, err := s.searches.List(ctx, l.AccountID)
	if err != nil {
		return err
	}
	byGroup := map[int64][]searchLink{}
	for _, sr := range saved {
		if !sr.OnDashboard {
			continue
		}
		var gid int64
		if sr.GroupID != nil {
			gid = *sr.GroupID
		}
		byGroup[gid] = append(byGroup[gid], newSearchLink(sr))
	}

	cards := []card{newCard(all, loc)}
	for i := range list {
		cards = append(cards, newCard(&list[i], loc))
	}
	for i := range cards {
		cards[i].Searches = byGroup[cards[i].ID]
		cards[i].ShowSystems = len(cards[i].Searches) == 0
	}
	recent, err := s.deletions.Recent(ctx, l.AccountID)
	if err != nil {
		return err
	}
	var removing []*deletions.Deletion
	for _, d := range recent {
		if d.RemoveSystem && d.FinishedAt == nil {
			removing = append(removing, d)
		}
	}
	return s.render(c, fiber.StatusOK, "dashboard", fiber.Map{
		"Removing": removing,
		"Title":    "Dashboard",
		"Heading":  "Dashboard",
		"Nav":      "dashboard",
		"Cards":    cards,
		"Empty":    all.Members == 0,
		"Note":     c.Query("note"),
	})
}
