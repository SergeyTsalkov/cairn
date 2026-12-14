package webapp

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"cairn/internal/testdb"
)

// watchLine is a line on the Watch page.
type watchLine struct {
	New            bool
	Cursor, ID     string
	Labels, Detail string
}

var watchLineRe = regexp.MustCompile(`(?s)<details class="ev( new)?" data-cursor="([^"]+)" data-id="(\d+)">\s*<summary>(.*?)</summary>`)
var labelRe = regexp.MustCompile(`class="wl wl-\d"[^>]*>([^<]+)</a>`)

// watchLines returns the Watch page's lines by message.
func watchLines(t *testing.T, h *harness, cookie string) map[string]watchLine {
	t.Helper()
	resp, body := h.get("/watch", cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/watch: %d\n%s", resp.StatusCode, body)
	}
	out := map[string]watchLine{}
	for _, m := range watchLineRe.FindAllStringSubmatch(body, -1) {
		var labels []string
		for _, l := range labelRe.FindAllStringSubmatch(m[4], -1) {
			labels = append(labels, l[1])
		}
		msg := m[4][strings.LastIndex(m[4], `<span class="m">`)+len(`<span class="m">`):]
		msg = strings.TrimSuffix(msg, "</span>")
		out[msg] = watchLine{New: m[1] != "", Cursor: m[2], ID: m[3], Labels: strings.Join(labels, ",")}
	}
	return out
}

var topCountRe = regexp.MustCompile(`<span class="watch-count"[^>]*>([^<]+)</span>`)

// topCount is the count of new lines in the Watch page's top bar ("" for none).
func topCount(t *testing.T, h *harness, cookie string) string {
	t.Helper()
	_, body := h.get("/watch", cookie)
	m := topCountRe.FindStringSubmatch(body)
	if m == nil {
		if strings.Contains(body, "favicon-alert.svg?v") && strings.Contains(body, `<link rel="icon" href="/static/favicon-alert`) {
			t.Error("alert icon with no count")
		}
		return ""
	}
	if !strings.Contains(body, "<title>("+m[1]+") ") || !strings.Contains(body, `<link rel="icon" href="/static/favicon-alert`) {
		t.Errorf("count %s not in the title and tab icon", m[1])
	}
	return m[1]
}

func TestWatch(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	ctx := context.Background()
	if _, err := h.store.CreateLogin(ctx, "Acme", "bob@acme.com", "bobpassword1"); err != nil {
		t.Fatal(err)
	}
	bob := h.loginAs(url.Values{"email": {"bob@acme.com"}, "password": {"bobpassword1"}})
	add := func(system, msg string) int64 {
		return q(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip,
			raw_header, facility, severity, syslog_version, app_name, message)
			SELECT now(), 3, s.account_id, 0, s.id, '10.0.0.7', '', 1, 6, 0, 'app', $2 FROM systems s WHERE s.name = $1
			RETURNING id`, system, msg)
	}
	web := q(`SELECT id FROM groups WHERE name = 'web'`)

	// Nothing watched: the page explains; with no saved searches, how to make one.
	if _, body := h.get("/watch", acme); !strings.Contains(body, "There are no saved searches yet") {
		t.Fatalf("empty Watch page:\n%s", body)
	}
	if c := topCount(t, h, acme); c != "" {
		t.Errorf("count %q with nothing watched", c)
	}

	// Watching a search: its existing matches show, as already seen.
	resp, body := h.postForm("/searches", url.Values{"name": {"Fourteens"}, "query": {`"number 14"`}}, acme)
	wantRedirect(t, resp, body, "/")
	all := q(`SELECT id FROM saved_searches WHERE name = 'Fourteens'`)
	resp, body = h.postForm("/watch/searches", url.Values{"search": {id(all)}}, acme)
	wantRedirect(t, resp, body, "/watch")
	lines := watchLines(t, h, acme)
	if len(lines) != 10 || lines["message number 140"].New || lines["message number 149"].Labels != "Fourteens" {
		t.Fatalf("after watching: %+v", lines)
	}
	if c := topCount(t, h, acme); c != "" {
		t.Errorf("existing matches counted as new: %q", c)
	}
	if _, body := h.get("/watch", acme); !strings.Contains(body, `name="search" value="`+id(all)+`" checked`) {
		t.Error("the chooser doesn't show the search as watched")
	}
	if _, body := h.get("/searches/"+id(all)+"/edit", acme); strings.Contains(body, `name="watch"`) {
		t.Error("the saved search form still has a watch box")
	}

	// New matches are new, and counted; non-matches and other accounts' events don't show.
	add("db-01", "number 14 is back")
	add("web-01", "unrelated")
	add("gx-01", "GLOBEX number 14")
	if c := topCount(t, h, acme); c != "1" {
		t.Errorf("count %q, want 1", c)
	}
	lines = watchLines(t, h, acme)
	if l, ok := lines["number 14 is back"]; !ok || !l.New || len(lines) != 11 {
		t.Fatalf("new match: %+v", lines)
	}
	// Only the Watch page counts: other pages don't.
	for _, p := range []string{"/", "/logs", "/settings/profile"} {
		if _, body := h.get(p, acme); strings.Contains(body, "watch-count") || strings.Contains(body, "<title>(") ||
			strings.Contains(body, `<link rel="icon" href="/static/favicon-alert`) {
			t.Errorf("%s shows the Watch count", p)
		}
	}

	// A second search, for one group: a line matching both shows once, with both labels.
	resp, body = h.postForm("/searches", url.Values{"name": {"Web fourteens"}, "query": {`"number 14"`}, "group": {id(web)}}, acme)
	wantRedirect(t, resp, body, "/")
	resp, body = h.postForm("/watch/searches", url.Values{"search": {id(all), id(q(`SELECT id FROM saved_searches WHERE name = 'Web fourteens'`))}}, acme)
	wantRedirect(t, resp, body, "/watch")
	both := add("web-01", "number 14 on web")
	lines = watchLines(t, h, acme)
	if l := lines["number 14 on web"]; !l.New || l.Labels != "Fourteens,Web fourteens" {
		t.Errorf("line matching both: %+v", l)
	}
	if l := lines["message number 148"]; l.New || l.Labels != "Fourteens,Web fourteens" {
		t.Errorf("old line matching both: %+v", l)
	}
	if l := lines["number 14 is back"]; l.Labels != "Fourteens" {
		t.Errorf("db-01 line has labels %q", l.Labels)
	}
	if c := topCount(t, h, acme); c != "2" {
		t.Errorf("count %q, want 2", c)
	}

	// Another login in the account watches nothing; another account neither.
	for name, cookie := range map[string]string{"bob": bob, "globex": globex} {
		if c := topCount(t, h, cookie); c != "" {
			t.Errorf("%s sees count %q", name, c)
		}
		if l := watchLines(t, h, cookie); len(l) != 0 {
			t.Errorf("%s sees lines %v", name, l)
		}
	}
	if _, body := h.get("/watch", bob); strings.Contains(body, `" checked`) {
		t.Error("bob sees a search as watched")
	}
	// Globex can't watch Acme's search, or dismiss Acme's events.
	resp, body = h.postForm("/watch/searches", url.Values{"search": {id(all)}}, globex)
	wantRedirect(t, resp, body, "/watch")
	if n := q(`SELECT count(*) FROM watched_searches w JOIN logins l ON l.id = w.login_id WHERE l.email = 'hank@globex.com'`); n != 0 {
		t.Errorf("Globex watches %d searches", n)
	}
	acmeLine := lines["number 14 on web"]
	if resp, _ := h.postForm("/watch/dismiss", url.Values{"at": {acmeLine.Cursor}}, globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Globex dismissing Acme's event: %d", resp.StatusCode)
	}
	if n := q(`SELECT count(*) FROM watch_dismissed`); n != 0 {
		t.Errorf("%d dismissals stored", n)
	}

	// Mark all seen goes up to the given event only; the script gets the new count.
	req := func(path string, form url.Values, cookie string) (int, string) {
		r, b := h.do(func() *http.Request {
			rq, _ := http.NewRequest("POST", path, strings.NewReader(form.Encode()))
			rq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rq.Header.Set("X-Requested-With", "fetch")
			return rq
		}(), cookie)
		return r.StatusCode, b
	}
	if code, body := req("/watch/seen", url.Values{"upto": {lines["number 14 is back"].ID}}, acme); code != 200 || body != `{"count":1}` {
		t.Errorf("mark seen: %d %s", code, body)
	}
	// Bob marking his own (nothing) changes nothing for Acme's admin.
	if code, _ := req("/watch/seen", url.Values{"upto": {id(both)}}, bob); code != 200 {
		t.Errorf("bob mark seen: %d", code)
	}
	if c := topCount(t, h, acme); c != "1" {
		t.Errorf("count %q after marking up to the first, want 1", c)
	}
	// Without the script: back to the page. Marking past the newest event
	// stops at it, so later events are still new.
	resp, body = h.postForm("/watch/seen", url.Values{"upto": {"999999999"}}, acme)
	wantRedirect(t, resp, body, "/watch")
	if c := topCount(t, h, acme); c != "" {
		t.Errorf("count %q after marking all seen", c)
	}
	add("db-01", "number 14 later")
	if l := watchLines(t, h, acme)["number 14 later"]; !l.New {
		t.Errorf("event after marking past the newest isn't new: %+v", l)
	}

	// Dismissing one line hides it for this login only.
	resp, body = h.postForm("/watch/dismiss", url.Values{"at": {watchLines(t, h, acme)["number 14 later"].Cursor}}, acme)
	wantRedirect(t, resp, body, "/watch")
	lines = watchLines(t, h, acme)
	if _, ok := lines["number 14 later"]; ok || len(lines) != 12 {
		t.Errorf("after dismissing one: %v", lines)
	}
	if c := topCount(t, h, acme); c != "" {
		t.Errorf("dismissed line still counted: %q", c)
	}

	// Dismiss all goes up to the given event: later ones still show.
	resp, body = h.postForm("/watch/dismiss-all", url.Values{"upto": {id(both)}}, acme)
	wantRedirect(t, resp, body, "/watch")
	if l := watchLines(t, h, acme); len(l) != 0 {
		t.Errorf("after dismissing all: %v", l)
	}
	add("web-01", "number 14 after dismissing")
	lines = watchLines(t, h, acme)
	if l, ok := lines["number 14 after dismissing"]; !ok || !l.New || len(lines) != 1 {
		t.Errorf("after dismissing all, a new event: %v", lines)
	}

	// Editing a search keeps it watched; unticking it in the chooser stops
	// watching; deleting a search removes it too.
	resp, body = h.postForm("/searches/"+id(all), url.Values{"name": {"Fourteens"}, "query": {`"number 14"`}}, acme)
	wantRedirect(t, resp, body, "/")
	if n := q(`SELECT count(*) FROM watched_searches`); n != 2 {
		t.Errorf("%d watched after editing one, want 2", n)
	}
	resp, body = h.postForm("/watch/searches", url.Values{"search": {id(q(`SELECT id FROM saved_searches WHERE name = 'Web fourteens'`))}}, acme)
	wantRedirect(t, resp, body, "/watch")
	if n := q(`SELECT count(*) FROM watched_searches`); n != 1 {
		t.Errorf("%d watched after unticking one", n)
	}
	resp, body = h.postForm("/searches/"+id(q(`SELECT id FROM saved_searches WHERE name = 'Web fourteens'`))+"/delete", nil, acme)
	wantRedirect(t, resp, body, "/")
	if n := q(`SELECT count(*) FROM watched_searches`); n != 0 {
		t.Errorf("%d watched after deleting the search", n)
	}

	// The chooser lists the account's searches by group, ticked if watched,
	// and sets them all at once.
	resp, body = h.postForm("/searches", url.Values{"name": {"Zed"}, "query": {"zed"}}, acme)
	wantRedirect(t, resp, body, "/")
	resp, body = h.postForm("/searches", url.Values{"name": {"Web thing"}, "query": {"thing"}, "group": {id(web)}}, acme)
	wantRedirect(t, resp, body, "/")
	zed := q(`SELECT id FROM saved_searches WHERE name = 'Zed'`)
	thing := q(`SELECT id FROM saved_searches WHERE name = 'Web thing'`)
	_, body = h.get("/watch", acme)
	picker := body[strings.Index(body, `action="/watch/searches"`):]
	picker = picker[:strings.Index(picker, "</form>")]
	order := regexp.MustCompile(`All Systems|<i class="bi bi-collection"></i> web|value="\d+"( checked)?`).FindAllString(picker, -1)
	if strings.Join(order, " ") != `All Systems value="`+id(all)+`" value="`+id(zed)+`" <i class="bi bi-collection"></i> web value="`+id(thing)+`"` {
		t.Errorf("chooser: %v", order)
	}
	resp, body = h.postForm("/watch/searches", url.Values{"search": {id(zed), id(thing)}}, acme)
	wantRedirect(t, resp, body, "/watch")
	if n := q(`SELECT count(*) FROM watched_searches WHERE search_id IN ($1, $2)`, zed, thing); n != 2 {
		t.Errorf("%d watched after choosing 2", n)
	}
	q(`UPDATE watched_searches SET seen_upto = 7, dismissed_upto = 5 WHERE search_id = $1`, zed)
	resp, body = h.postForm("/watch/searches", url.Values{"search": {id(zed)}}, acme)
	wantRedirect(t, resp, body, "/watch")
	if n := q(`SELECT count(*) FROM watched_searches`); n != 1 || q(`SELECT seen_upto + dismissed_upto FROM watched_searches`) != 12 {
		t.Error("unticking in the chooser didn't remove one, or reset the one kept")
	}
	// Globex sending Acme's search ids, and Bob's choices, change nothing for the others.
	resp, body = h.postForm("/watch/searches", url.Values{"search": {id(zed), id(thing)}}, globex)
	wantRedirect(t, resp, body, "/watch")
	resp, body = h.postForm("/watch/searches", url.Values{"search": {id(thing)}}, bob)
	wantRedirect(t, resp, body, "/watch")
	if n := q(`SELECT count(*) FROM watched_searches w JOIN logins l ON l.id = w.login_id WHERE l.email = 'hank@globex.com'`); n != 0 {
		t.Errorf("Globex watches %d of Acme's searches", n)
	}
	if n := q(`SELECT count(*) FROM watched_searches w JOIN logins l ON l.id = w.login_id WHERE l.email = 'admin@acme.com'`); n != 1 {
		t.Errorf("admin watches %d after Bob chose", n)
	}
	if _, body := h.get("/watch", globex); strings.Contains(body, "Zed") {
		t.Error("Globex's chooser lists Acme's searches")
	}

	// Settings: how far back to look. A match two days old shows and counts
	// with 3 days, not with 1.
	q(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip,
		raw_header, facility, severity, syslog_version, app_name, message)
		SELECT now() - interval '2 days', 3, s.account_id, 0, s.id, '10.0.0.7', '', 1, 6, 0, 'app', 'zed from two days ago'
		  FROM systems s WHERE s.name = 'web-01' RETURNING id`)
	for _, c := range []struct {
		days  string
		shown bool
		count string
	}{{"1", false, ""}, {"3", true, "1"}} {
		resp, body = h.postForm("/settings/watch", url.Values{"days": {c.days}}, acme)
		wantRedirect(t, resp, body, "/settings/watch")
		if _, ok := watchLines(t, h, acme)["zed from two days ago"]; ok != c.shown {
			t.Errorf("%s days: two-day-old match shown %v", c.days, ok)
		}
		if n := topCount(t, h, acme); n != c.count {
			t.Errorf("%s days: count %q, want %q", c.days, n, c.count)
		}
	}
	if _, body := h.get("/settings/watch", acme); !strings.Contains(body, `<option value="3" selected>`) {
		t.Error("the settings page doesn't show the saved lookback")
	}
	if resp, _ := h.postForm("/settings/watch", url.Values{"days": {"5"}}, acme); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("5 days: %d", resp.StatusCode)
	}
	// Marking seen on view: off by default, and the page tells its script.
	if _, body := h.get("/watch", acme); strings.Contains(body, "data-autoseen") {
		t.Error("marking seen on view is on by default")
	}
	resp, body = h.postForm("/settings/watch", url.Values{"days": {"3"}, "auto_seen": {"1"}}, acme)
	wantRedirect(t, resp, body, "/settings/watch")
	if _, body := h.get("/watch", acme); !strings.Contains(body, `data-autoseen="1"`) {
		t.Error("marking seen on view not passed to the page")
	}
	if _, body := h.get("/watch", bob); strings.Contains(body, "data-autoseen") {
		t.Error("another login's setting applies to bob")
	}
	// Each settings page keeps the preferences set on the other.
	resp, body = h.postForm("/settings/viewer", url.Values{"link_emails": {"1"}}, acme)
	wantRedirect(t, resp, body, "/settings/viewer")
	if _, body := h.get("/settings/watch", acme); !strings.Contains(body, `<option value="3" selected>`) || !strings.Contains(body, `name="auto_seen" value="1" checked`) {
		t.Error("Watch settings lost on saving viewer settings")
	}
	if _, body := h.get("/settings/viewer", acme); !strings.Contains(body, `name="link_emails" value="1" checked`) {
		t.Error("viewer settings lost on saving Watch settings")
	}

	for _, p := range []string{"/watch", "/watch/live?after=1-1"} {
		if resp, _ := h.get(p, ""); resp.StatusCode != http.StatusSeeOther {
			t.Errorf("%s without a login: %d", p, resp.StatusCode)
		}
	}
}

func TestWatchLive(t *testing.T) {
	h, base, cookie, d := liveSetup(t)
	resp, body := h.postForm("/searches", url.Values{"name": {"Alarms"}, "query": {"alarm"}}, cookie)
	wantRedirect(t, resp, body, "/")
	var alarms int64
	if err := testdb.Pool(t).QueryRow(context.Background(), `SELECT id FROM saved_searches WHERE name = 'Alarms'`).Scan(&alarms); err != nil {
		t.Fatal(err)
	}
	resp, body = h.postForm("/watch/searches", url.Values{"search": {id(alarms)}}, cookie)
	wantRedirect(t, resp, body, "/watch")
	// The newest match is dismissed, so the page's newest line is an older
	// one, and live updates start from there. The dismissed one stays hidden.
	d.addEvent("web-01", "alarm zero")
	d.addEvent("web-01", "alarm one, dismissed")
	lines := watchLines(t, h, cookie)
	resp, body = h.postForm("/watch/dismiss", url.Values{"at": {lines["alarm one, dismissed"].Cursor}}, cookie)
	wantRedirect(t, resp, body, "/watch")
	_, body = h.get("/watch", cookie)
	i := strings.Index(body, `data-live="`)
	if i < 0 {
		t.Fatalf("no live view on the Watch page:\n%s", body)
	}
	u := body[i+len(`data-live="`):]
	s := openLive(t, base, u[:strings.Index(u, `"`)], cookie, "")

	d.addEvent("web-01", "nothing to see")
	d.addEvent("gx-01", "GLOBEX alarm")
	d.addEvent("db-01", "fire alarm")
	m, ok := s.next(3 * time.Second)
	if !ok || !strings.Contains(m.data, "fire alarm") || strings.Contains(m.data, "nothing to see") || strings.Contains(m.data, "GLOBEX") ||
		strings.Contains(m.data, "dismissed") {
		t.Fatalf("live: %+v %v", m, ok)
	}
	if !strings.Contains(m.data, `class="ev new"`) || !strings.Contains(m.data, `>Alarms</a>`) || !strings.Contains(m.data, `data-count="2"`) {
		t.Errorf("live update lacks the new mark, label or count:\n%s", m.data)
	}
}
