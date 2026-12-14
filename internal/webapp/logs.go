package webapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/jackc/pgx/v5"

	"cairn/internal/accounts"
	"cairn/internal/events"
	"cairn/internal/query"
)

const pageSize = 100

// searchTimeout bounds one page of results. Searches that can't use an index,
// such as a two-letter word that never matches, read every event in the time
// range; this keeps one from tying up the database. A variable for tests.
var searchTimeout = 20 * time.Second

type timeRange struct {
	Key   string
	Label string
	D     time.Duration
}

var timeRanges = []timeRange{
	{"1h", "Last hour", time.Hour},
	{"24h", "Last 24 hours", 24 * time.Hour},
	{"7d", "Last 7 days", 7 * 24 * time.Hour},
	{"30d", "Last 30 days", 30 * 24 * time.Hour},
	{"90d", "Last 90 days", 90 * 24 * time.Hour},
	{"1y", "Last year", 365 * 24 * time.Hour},
}

const defaultRange = "30d"

// untilLayout is what <input type="datetime-local"> submits.
const untilLayout = "2006-01-02T15:04"

// pickItem is one entry in the system/group picker.
type pickItem struct {
	Name, URL string
	Active    bool
}

type eventView struct {
	events.Event
	Time       string // received, in the viewer's timezone
	Short      string // the same, as shown in the stream: "Dec 10 22:02:21"
	Cursor     string // paging position, for the script that loads more
	SentAt     string // sender's claimed time, if any
	SevName    string
	FacName    string
	SD         string // pretty JSON
	ContextURL string
	SystemURL  string
	ProgramURL string    // search for this program
	Parts      []msgPart // the message, with IP addresses linked to searches
	// On the Watch page: the saved searches it matched, whether it's new,
	// and a dismiss button.
	Watch  bool
	New    bool
	Labels []watchLabel
}

// msgPart is a piece of a message: plain text, or an IP address with a link
// that searches for it.
type msgPart struct {
	Text, URL string
}

// Click-to-search: parts of messages that become links to searches for
// them, as Papertrail did. Which kinds is a per-login preference.
var (
	ipPat    = `\b(?:(?:25[0-5]|2[0-4]\d|1?\d?\d)\.){3}(?:25[0-5]|2[0-4]\d|1?\d?\d)\b`
	emailPat = `[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`
	uuidPat  = `\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`
	urlPat   = `\bhttps?://[^\s"'<>]+`
)

// linkRes caches one combined regexp per combination of preferences.
var linkRes sync.Map // accounts.Prefs (link fields only) → *regexp.Regexp

func linkRe(p accounts.Prefs) *regexp.Regexp {
	key := accounts.Prefs{LinkIPs: p.LinkIPs, LinkEmails: p.LinkEmails, LinkUUIDs: p.LinkUUIDs, LinkURLs: p.LinkURLs}
	if re, ok := linkRes.Load(key); ok {
		return re.(*regexp.Regexp)
	}
	// Longest kinds first: a URL can contain an address or an email.
	var alts []string
	for _, k := range []struct {
		on  bool
		pat string
	}{{p.LinkURLs, urlPat}, {p.LinkEmails, emailPat}, {p.LinkUUIDs, uuidPat}, {p.LinkIPs, ipPat}} {
		if k.on {
			alts = append(alts, "(?:"+k.pat+")")
		}
	}
	var re *regexp.Regexp
	if len(alts) > 0 {
		re = regexp.MustCompile(strings.Join(alts, "|"))
	}
	linkRes.Store(key, re)
	return re
}

// messageParts splits a message into plain text and links to searches.
func messageParts(msg string, prefs accounts.Prefs, search func(string) string) []msgPart {
	re := linkRe(prefs)
	if re == nil {
		return []msgPart{{Text: msg}}
	}
	var parts []msgPart
	last := 0
	for _, m := range re.FindAllStringIndex(msg, -1) {
		text := msg[m[0]:m[1]]
		if strings.Contains(text, "://") {
			// Leave trailing punctuation out of a URL, as in "see http://x/y."
			trimmed := strings.TrimRight(text, ".,;:!?)]}")
			m[1] -= len(text) - len(trimmed)
			text = trimmed
		} else if m[1] < len(msg)-1 && msg[m[1]] == '.' && msg[m[1]+1] >= '0' && msg[m[1]+1] <= '9' {
			// Skip version-like strings: an address followed by another ".digit".
			continue
		}
		if m[0] > last {
			parts = append(parts, msgPart{Text: msg[last:m[0]]})
		}
		parts = append(parts, msgPart{Text: text, URL: search(text)})
		last = m[1]
	}
	if last < len(msg) {
		parts = append(parts, msgPart{Text: msg[last:]})
	}
	return parts
}

// quoteTerm writes s as a single search term, quoting it if needed.
func quoteTerm(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'()") && !strings.HasPrefix(s, "-") &&
		s != "OR" && s != "AND" && s != "NOT" {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// logParams are the viewer's query parameters, kept to build links.
type logParams struct {
	System, Group, Q, Range, Until string
}

func (p logParams) values() url.Values {
	v := url.Values{}
	for k, s := range map[string]string{"system": p.System, "group": p.Group, "q": p.Q, "range": p.Range, "until": p.Until} {
		if s != "" {
			v.Set(k, s)
		}
	}
	return v
}

func (p logParams) url(extra ...string) string {
	v := p.values()
	for i := 0; i+1 < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	if len(v) == 0 {
		return "/logs"
	}
	return "/logs?" + v.Encode()
}

func (s *Server) logs(c fiber.Ctx) error {
	l := c.Locals(loginKey).(*accounts.Login)
	ctx := c.Context()
	loc := s.location(c)
	p := logParams{System: c.Query("system"), Group: c.Query("group"), Q: strings.TrimSpace(c.Query("q")),
		Range: c.Query("range"), Until: c.Query("until")}
	f, problems, searchError, err := s.viewFilter(ctx, l.AccountID, p)
	if err != nil {
		return err
	}
	systems, groups, err := s.systemAndGroupNames(c, l.AccountID)
	if err != nil {
		return err
	}
	rng := timeRanges[3]
	for _, r := range timeRanges {
		if r.Key == p.Range {
			rng = r
		}
	}
	if rng.Key == defaultRange {
		p.Range = ""
	}
	f.To = time.Now()
	if p.Until != "" {
		t, err := time.ParseInLocation(untilLayout, p.Until, loc)
		if err != nil {
			problems = append(problems, "Couldn't read the date to jump to; showing the latest messages.")
			p.Until = ""
		} else {
			f.To = t
		}
	}
	f.From = f.To.Add(-rng.D)

	var before, after *events.Cursor
	if v := c.Query("before"); v != "" {
		if cur, err := events.ParseCursor(v); err == nil {
			before = &cur
		}
	} else if v := c.Query("after"); v != "" {
		if cur, err := events.ParseCursor(v); err == nil {
			after = &cur
		}
	}

	page := &events.Page{}
	if searchError == "" {
		qctx, cancel := context.WithTimeout(ctx, searchTimeout)
		page, err = events.NewStore(s.db).List(qctx, f, before, after, pageSize)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			problems = append(problems, fmt.Sprintf("That took more than %d seconds, so it was stopped. "+
				"Try a shorter time range, a single system, or words of at least three letters, "+
				"which can use the search index.", int(searchTimeout.Seconds())))
			page, err = &events.Page{}, nil
		}
		if err != nil {
			return err
		}
	}
	// The page comes newest first; the stream reads top to bottom in time
	// order, like a terminal, with the newest message last.
	ordered := make([]events.Event, len(page.Events))
	for i, e := range page.Events {
		ordered[len(ordered)-1-i] = e
	}
	views := eventViews(ordered, loc, p, loginOf(c).Prefs)

	// The picker keeps the time settings and drops paging.
	keep := logParams{Q: p.Q, Range: p.Range, Until: p.Until}
	pickAll := pickItem{Name: "All Systems", URL: keep.url(), Active: p.System == "" && p.Group == ""}
	pickLabel := pickAll.Name
	var pickGroups, pickSystems []pickItem
	for _, g := range groups {
		k := keep
		k.Group = g
		pickGroups = append(pickGroups, pickItem{g, k.url(), g == p.Group && p.System == ""})
	}
	for _, n := range systems {
		k := keep
		k.System = n
		pickSystems = append(pickSystems, pickItem{n, k.url(), n == p.System})
	}
	if p.System != "" {
		pickLabel = p.System
	} else if p.Group != "" {
		pickLabel = p.Group
	}

	title := pickLabel
	if p.Q != "" {
		title = p.Q + " · " + pickLabel
	}
	data := fiber.Map{
		"Title":         title,
		"SearchError":   searchError,
		"Nav":           "logs",
		"Stream":        true,
		"Params":        p,
		"Range":         rng,
		"Ranges":        timeRanges,
		"PickAll":       pickAll,
		"PickGroups":    pickGroups,
		"PickSystems":   pickSystems,
		"PickLabel":     pickLabel,
		"Scoped":        p.System != "" || p.Group != "",
		"Events":        views,
		"Problems":      problems,
		"Paged":         before != nil || after != nil,
		"UntilLabel":    "",
		"LatestURL":     logParams{System: p.System, Group: p.Group, Q: p.Q, Range: p.Range}.url(),
		"SaveSearchURL": saveSearchURL(p),
		"ClearURL":      logParams{System: p.System, Group: p.Group, Q: p.Q}.url(),
		"ClearQURL":     logParams{System: p.System, Group: p.Group, Range: p.Range, Until: p.Until}.url(),
	}
	if p.Until != "" {
		data["UntilLabel"] = f.To.In(loc).Format("Jan 2, 2006 15:04")
	}
	// Showing the latest events: the page can follow new ones live, from the
	// newest shown (or from now, if none are).
	if before == nil && after == nil && p.Until == "" && searchError == "" {
		from := events.Cursor{At: time.Now()}
		if len(page.Events) > 0 {
			from = page.Events[0].Cursor()
		}
		lp := logParams{System: p.System, Group: p.Group, Q: p.Q}.values()
		lp.Set("after", from.String())
		data["LiveURL"] = "/logs/live?" + lp.Encode()
	}
	if len(page.Events) > 0 {
		if page.HasNewer {
			data["NewerURL"] = p.url("after", page.Events[0].Cursor().String())
		}
		if page.HasOlder {
			data["OlderURL"] = p.url("before", page.Events[len(page.Events)-1].Cursor().String())
		}
	}
	// The viewer's script asks for frag=1 when it loads more events into the
	// page as you scroll: just the events and the next paging link.
	if c.Query("frag") == "1" {
		return s.renderPart(c, fiber.StatusOK, "logs", "chunk", data)
	}
	return s.render(c, fiber.StatusOK, "logs", data)
}

// viewFilter turns the viewer's parameters into an events filter. Problems
// are things to tell the user (an unknown system); searchError is set when
// the search can't run. Only database failures are errors.
func (s *Server) viewFilter(ctx context.Context, accountID int64, p logParams) (f events.Filter, problems []string, searchError string, err error) {
	f = events.Filter{AccountID: accountID}
	if p.Q != "" {
		n, err := query.Parse(p.Q)
		if err == nil && n != nil {
			// Compile once to catch bad values like severity:loud before querying.
			_, err = query.SQL(n, func(any) string { return "$1" }, func(string) ([]int64, error) { return nil, nil })
		}
		var qe *query.Error
		if errors.As(err, &qe) {
			searchError = qe.Msg
		} else if err != nil {
			return f, nil, "", err
		}
		f.Search = n
	}
	if p.System != "" {
		if err := s.db.QueryRow(ctx, `SELECT id FROM systems WHERE account_id = $1 AND name = $2`,
			accountID, p.System).Scan(&f.SystemID); errors.Is(err, pgx.ErrNoRows) {
			problems = append(problems, fmt.Sprintf("There's no system named %q.", p.System))
			f.SystemID = -1 // match nothing
		} else if err != nil {
			return f, nil, "", err
		}
	}
	if p.Group != "" {
		if err := s.db.QueryRow(ctx, `SELECT id FROM groups WHERE account_id = $1 AND name = $2`,
			accountID, p.Group).Scan(&f.GroupID); errors.Is(err, pgx.ErrNoRows) {
			problems = append(problems, fmt.Sprintf("There's no group named %q.", p.Group))
			f.GroupID = -1
		} else if err != nil {
			return f, nil, "", err
		}
	}
	return f, problems, searchError, nil
}

// eventViews prepares events for the stream template, in the order given.
func eventViews(evs []events.Event, loc *time.Location, p logParams, prefs accounts.Prefs) []eventView {
	// Links that start a new search keep the systems and time, and drop paging.
	searchFor := func(q string) string {
		return logParams{System: p.System, Group: p.Group, Q: q, Range: p.Range, Until: p.Until}.url()
	}
	views := make([]eventView, len(evs))
	for i, e := range evs {
		v := eventView{
			Event:     e,
			Time:      e.ReceivedAt.In(loc).Format("2006-01-02 15:04:05.000"),
			Short:     e.ReceivedAt.In(loc).Format("Jan 02 15:04:05"),
			Cursor:    e.Cursor().String(),
			SevName:   events.SeverityName(e.Severity),
			FacName:   events.FacilityName(e.Facility),
			SystemURL: logParams{System: e.System, Q: p.Q, Range: p.Range, Until: p.Until}.url(),
			Parts:     messageParts(e.Message, prefs, searchFor),
			ContextURL: logParams{System: e.System, Range: "1h",
				Until: e.ReceivedAt.Add(30 * time.Minute).In(loc).Format(untilLayout)}.url(),
		}
		if e.AppName != "" {
			v.ProgramURL = searchFor("program:" + quoteTerm(e.AppName))
		}
		if e.EventTime != nil {
			v.SentAt = e.EventTime.In(loc).Format("2006-01-02 15:04:05.000 MST")
		}
		if len(e.StructuredData) > 0 {
			var buf bytes.Buffer
			if json.Indent(&buf, e.StructuredData, "", "  ") == nil {
				v.SD = buf.String()
			}
		}
		views[i] = v
	}
	return views
}

func (s *Server) systemAndGroupNames(c fiber.Ctx, accountID int64) ([]string, []string, error) {
	ctx := c.Context()
	rows, err := s.db.Query(ctx, `SELECT name FROM systems WHERE account_id = $1 ORDER BY name`, accountID)
	if err != nil {
		return nil, nil, err
	}
	systems, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, nil, err
	}
	rows, err = s.db.Query(ctx, `SELECT name FROM groups WHERE account_id = $1 ORDER BY name`, accountID)
	if err != nil {
		return nil, nil, err
	}
	groups, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return systems, groups, err
}

// saveSearchURL opens the saved search form with the viewer's search and
// group. A single system becomes part of the query, since saved searches
// belong to groups.
func saveSearchURL(p logParams) string {
	q := p.Q
	if p.System != "" {
		host := "host:" + quoteTerm(p.System)
		if q == "" {
			q = host
		} else {
			q = host + " (" + q + ")"
		}
	}
	v := url.Values{}
	if q != "" {
		v.Set("q", q)
	}
	if p.Group != "" {
		v.Set("groupname", p.Group)
	}
	if len(v) == 0 {
		return "/searches/new"
	}
	return "/searches/new?" + v.Encode()
}
