package webapp

import (
	"bytes"
	"context"
	"errors"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/accounts"
	"cairn/internal/events"
	"cairn/internal/watch"
)

// watchCountLimit caps counting new events; more show as "999+".
const watchCountLimit = 1000

// watchLabel marks an event on the Watch page with a saved search it matched.
type watchLabel struct {
	Name  string
	URL   string // the search in the event viewer
	Color int    // one of a few label colours, by the search's place in the list
}

const watchColors = 6

func watchDays(l *accounts.Login) int {
	if watch.ValidDays(l.Prefs.WatchDays) {
		return l.Prefs.WatchDays
	}
	return watch.DefaultDays
}

// watchCount is the number of new events on a login's Watch page. Only the
// Watch page counts, as it's meant to be left open: counting on every page
// would slow them all down whenever a watched search matches a lot. Failing
// to count shouldn't break the page, so errors are logged and count as 0.
func (s *Server) watchCount(ctx context.Context, l *accounts.Login) int {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, err := s.watch.Count(ctx, l.AccountID, l.ID, watchDays(l), watchCountLimit)
	if err != nil {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			log.Printf("counting new watched events for %s: %v", l.Email, err)
		}
		return 0
	}
	return n
}

// watchViews builds the stream lines for events on the Watch page, oldest
// first as the stream shows them, with their labels.
func (s *Server) watchViews(ctx context.Context, c fiber.Ctx, l *accounts.Login, list []watch.Watched, evs []events.Event) ([]eventView, error) {
	matched, isNew, err := watch.Annotate(ctx, events.NewStore(s.db), l.AccountID, list, evs)
	if err != nil {
		return nil, err
	}
	views := eventViews(evs, s.location(c), logParams{Range: "30d"}, l.Prefs)
	for i := range views {
		v := &views[i]
		v.Watch = true
		v.New = isNew[v.ID]
		for _, j := range matched[v.ID] {
			w := list[j]
			v.Labels = append(v.Labels, watchLabel{Name: w.Name, URL: eventsURL(w.GroupName, w.Query), Color: j % watchColors})
		}
	}
	return views, nil
}

// watchPage shows the matches of a login's watched searches, newest at the
// bottom like the event viewer, with older ones loaded as you scroll.
func (s *Server) watchPage(c fiber.Ctx) error {
	l := loginOf(c)
	ctx := c.Context()
	days := watchDays(l)
	list, err := s.watch.List(ctx, l.ID)
	if err != nil {
		return err
	}
	var before *events.Cursor
	if v := c.Query("before"); v != "" {
		cur, err := events.ParseCursor(v)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).SendString("bad cursor")
		}
		before = &cur
	}
	from := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	dismissed, err := s.watch.Dismissed(ctx, l.ID, from)
	if err != nil {
		return err
	}
	f := watch.Filter(l.AccountID, list, dismissed, false)
	f.From, f.To = from, time.Now().Add(time.Hour)

	var page *events.Page
	if len(list) > 0 {
		sctx, cancel := context.WithTimeout(ctx, searchTimeout)
		page, err = events.NewStore(s.db).List(sctx, f, before, nil, pageSize)
		cancel()
		if err != nil {
			return err
		}
	} else {
		page = &events.Page{}
	}
	oldestFirst := make([]events.Event, len(page.Events))
	for i, e := range page.Events {
		oldestFirst[len(page.Events)-1-i] = e
	}
	views, err := s.watchViews(ctx, c, l, list, oldestFirst)
	if err != nil {
		return err
	}

	var labels []watchLabel
	for i, w := range list {
		labels = append(labels, watchLabel{Name: w.Name, URL: "/searches/" + strconv.FormatInt(w.SearchID, 10) + "/edit", Color: i % watchColors})
	}
	count := s.watchCount(ctx, l)
	data := fiber.Map{
		"Title": "Watch", "Nav": "watch", "Stream": true,
		"Events": views, "Watched": labels, "Days": days, "DayChoices": watch.Days,
		"WatchCount": count, "Paged": before != nil,
	}
	if page.HasOlder {
		data["OlderURL"] = "/watch?before=" + page.Events[len(page.Events)-1].Cursor().String()
	}
	if before == nil && len(list) > 0 {
		// The newest event shown: what "Mark all seen" and "Dismiss all" go
		// up to, and where live updates start. With none shown, they start
		// from the newest event of all, as no older one can be on the page.
		var upto int64
		cur := events.Cursor{At: time.Now()}
		if len(page.Events) > 0 {
			upto = page.Events[0].ID
			cur = page.Events[0].Cursor()
		} else if upto, err = s.watch.NewestID(ctx); err != nil {
			return err
		} else {
			cur.ID = upto
		}
		data["Upto"] = upto
		data["LiveURL"] = "/watch/live?after=" + cur.String()
	}
	if c.Query("frag") == "1" {
		return s.renderPart(c, fiber.StatusOK, "watch", "wchunk", data)
	}
	picks, err := s.watchPicks(ctx, l.AccountID, list)
	if err != nil {
		return err
	}
	data["Picks"] = picks
	return s.render(c, fiber.StatusOK, "watch", data)
}

// watchPickGroup is a group's saved searches in the Watch page's chooser.
type watchPickGroup struct {
	Name     string // "" for All Systems
	Searches []watchPick
}

type watchPick struct {
	ID          int64
	Name, Query string
	Watched     bool
	Color       int // its label colour, if watched
}

// watchPicks lists the account's saved searches for the chooser: those for
// all systems first, then each group's by group name.
func (s *Server) watchPicks(ctx context.Context, accountID int64, list []watch.Watched) ([]watchPickGroup, error) {
	all, err := s.searches.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	color := map[int64]int{}
	for i, w := range list {
		color[w.SearchID] = i%watchColors + 1 // 0: not watched
	}
	byGroup := map[string][]watchPick{}
	var names []string
	for _, sr := range all {
		if _, ok := byGroup[sr.GroupName]; !ok && sr.GroupName != "" {
			names = append(names, sr.GroupName)
		}
		c := color[sr.ID]
		byGroup[sr.GroupName] = append(byGroup[sr.GroupName], watchPick{sr.ID, sr.Name, sr.Query, c > 0, c - 1})
	}
	sort.Slice(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
	var out []watchPickGroup
	if g, ok := byGroup[""]; ok {
		out = append(out, watchPickGroup{"", g})
	}
	for _, n := range names {
		out = append(out, watchPickGroup{n, byGroup[n]})
	}
	return out, nil
}

// watchSearches sets which of the account's saved searches the login
// watches: those ticked in the chooser. Searches newly ticked count their
// existing matches as seen; those still ticked keep their state.
func (s *Server) watchSearches(c fiber.Ctx) error {
	l := loginOf(c)
	ctx := c.Context()
	on := map[int64]bool{}
	for _, id := range formIDs(c, "search") {
		on[id] = true
	}
	all, err := s.searches.List(ctx, l.AccountID)
	if err != nil {
		return err
	}
	for _, sr := range all { // only the account's own searches, whatever was sent
		if err := s.watch.Set(ctx, l.AccountID, l.ID, sr.ID, on[sr.ID]); err != nil {
			return err
		}
	}
	return c.Redirect().Status(fiber.StatusSeeOther).To("/watch")
}

// watchLive streams new matches of the login's watched searches. Each
// update also carries the count of new events, for the title and tab icon.
func (s *Server) watchLive(c fiber.Ctx) error {
	l := loginOf(c)
	from := c.Get("Last-Event-ID")
	if from == "" {
		from = c.Query("after")
	}
	cursor, err := events.ParseCursor(from)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).SendString("missing or bad cursor")
	}
	login := *l // the stream must not use c
	loc := s.location(c)
	store := events.NewStore(s.db)
	page := s.pages["watch"]
	return s.liveStream(c, l.AccountID, cursor, func(ctx context.Context, cursor events.Cursor) (string, events.Cursor, error) {
		// Read the list each time: searches may have been added or removed.
		list, err := s.watch.List(ctx, login.ID)
		if err != nil || len(list) == 0 {
			return "", cursor, err
		}
		// Lines dismissed one by one can be newer than the page's newest line,
		// where updates start.
		dismissed, err := s.watch.Dismissed(ctx, login.ID, cursor.At.Add(-time.Hour))
		if err != nil {
			return "", cursor, err
		}
		evs, skipped, err := store.Since(ctx, watch.Filter(login.AccountID, list, dismissed, false), cursor, liveBatch)
		if err != nil || len(evs) == 0 {
			return "", cursor, err
		}
		matched, isNew, err := watch.Annotate(ctx, store, login.AccountID, list, evs)
		if err != nil {
			return "", cursor, err
		}
		views := eventViews(evs, loc, logParams{Range: "30d"}, login.Prefs)
		for i := range views {
			v := &views[i]
			v.Watch, v.New = true, isNew[v.ID]
			for _, j := range matched[v.ID] {
				w := list[j]
				v.Labels = append(v.Labels, watchLabel{Name: w.Name, URL: eventsURL(w.GroupName, w.Query), Color: j % watchColors})
			}
		}
		n, err := s.watch.Count(ctx, login.AccountID, login.ID, watchDays(&login), watchCountLimit)
		if err != nil {
			return "", cursor, err
		}
		last := evs[len(evs)-1]
		var buf bytes.Buffer
		if err := page.ExecuteTemplate(&buf, "wlive", map[string]any{
			"Events": views, "Skipped": skipped, "Count": n, "Upto": last.ID,
		}); err != nil {
			return "", cursor, err
		}
		next := events.Cursor{At: maxTime(cursor.At, last.ReceivedAt), ID: last.ID}
		return sseMessage("events", last.Cursor().String(), buf.String()), next, nil
	})
}

// watchDone answers a change made on the Watch page: the new count for the
// page's script, or else back to the page.
func (s *Server) watchDone(c fiber.Ctx, note string) error {
	if c.Get("X-Requested-With") == "fetch" {
		l := loginOf(c)
		return c.JSON(fiber.Map{"count": s.watchCount(c.Context(), l)})
	}
	if note == "" {
		return c.Redirect().Status(fiber.StatusSeeOther).To("/watch")
	}
	return saved(c, "/watch", note)
}

func formID(c fiber.Ctx, key string) (int64, bool) {
	n, err := strconv.ParseInt(c.FormValue(key), 10, 64)
	return n, err == nil && n >= 0
}

// watchSeen marks events up to the given one as seen.
func (s *Server) watchSeen(c fiber.Ctx) error {
	upto, ok := formID(c, "upto")
	if !ok {
		return c.Status(fiber.StatusBadRequest).SendString("bad upto")
	}
	if err := s.watch.MarkSeen(c.Context(), loginOf(c).ID, upto); err != nil {
		return err
	}
	return s.watchDone(c, "")
}

// watchDismissAll hides events up to the given one.
func (s *Server) watchDismissAll(c fiber.Ctx) error {
	upto, ok := formID(c, "upto")
	if !ok {
		return c.Status(fiber.StatusBadRequest).SendString("bad upto")
	}
	if err := s.watch.DismissAll(c.Context(), loginOf(c).ID, upto); err != nil {
		return err
	}
	return s.watchDone(c, "")
}

// watchDismiss hides one event, given by its cursor.
func (s *Server) watchDismiss(c fiber.Ctx) error {
	l := loginOf(c)
	at, err := events.ParseCursor(c.FormValue("at"))
	if err != nil {
		return c.Status(fiber.StatusBadRequest).SendString("bad cursor")
	}
	err = s.watch.Dismiss(c.Context(), l.AccountID, l.ID, at)
	if errors.Is(err, watch.ErrNotFound) {
		return s.notFound(c, "That event doesn't exist.")
	}
	if err != nil {
		return err
	}
	return s.watchDone(c, "")
}

// watchSettings shows the Watch page's settings.
func (s *Server) watchSettings(c fiber.Ctx) error {
	d := settingsData(c, "watch", "Watch settings")
	d["Days"], d["DayChoices"] = watchDays(loginOf(c)), watch.Days
	return s.render(c, fiber.StatusOK, "settings_watch", d)
}

func (s *Server) saveWatchSettings(c fiber.Ctx) error {
	l := loginOf(c)
	d, err := strconv.Atoi(c.FormValue("days"))
	if err != nil || !watch.ValidDays(d) {
		return c.Status(fiber.StatusBadRequest).SendString("bad number of days")
	}
	p := l.Prefs // keeping the preferences set elsewhere
	p.WatchDays = d
	p.WatchAutoSeen = c.FormValue("auto_seen") != ""
	if err := s.accounts.SetPrefs(c.Context(), l.ID, p); err != nil {
		return err
	}
	return saved(c, "/settings/watch", "Watch settings saved.")
}
