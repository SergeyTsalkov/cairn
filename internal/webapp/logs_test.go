package webapp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"cairn/internal/accounts"
	"cairn/internal/query"
	"cairn/internal/testdb"
)

// seedEvents gives Acme 150 events (web-01 and db-01, in group "web" and not)
// over the last 150 minutes, and Globex one event that must never show.
func seedEvents(t *testing.T, h *harness) {
	ctx := context.Background()
	pool := testdb.Pool(t)
	exec := func(sql string, args ...any) {
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE ev_all PARTITION OF syslog_events FOR VALUES FROM (MINVALUE) TO (MAXVALUE)`)
	exec(`INSERT INTO accounts (name) VALUES ('Globex')`)
	exec(`INSERT INTO systems (account_id, name) SELECT id, 'web-01' FROM accounts WHERE name = 'Acme'`)
	exec(`INSERT INTO systems (account_id, name) SELECT id, 'db-01' FROM accounts WHERE name = 'Acme'`)
	exec(`INSERT INTO systems (account_id, name) SELECT id, 'gx-01' FROM accounts WHERE name = 'Globex'`)
	exec(`INSERT INTO groups (account_id, name) SELECT id, 'web' FROM accounts WHERE name = 'Acme'`)
	exec(`INSERT INTO group_system SELECT g.account_id, g.id, s.id FROM groups g JOIN systems s ON s.account_id = g.account_id AND s.name = 'web-01'`)
	exec(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip,
		raw_header, facility, severity, syslog_version, message)
		SELECT now(), 3, s.account_id, 0, s.id, '10.0.0.9', '', 1, 6, 0, 'GLOBEX SECRET' FROM systems s WHERE s.name = 'gx-01'`)
	exec(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip,
		raw_header, facility, severity, syslog_version, message, structured_data)
		SELECT now() - interval '3 hours', 3, s.account_id, 0, s.id, '10.0.0.7', '<13>', 1, 6, 0,
		       '<script>alert(1)</script>', '{"meta@1": {"env": "prod"}}' FROM systems s WHERE s.name = 'web-01'`)
	now := time.Now()
	// Oldest first, so ids increase with time, as they do from the receiver
	// (live views follow ids).
	for i := 149; i >= 0; i-- {
		sys := "web-01"
		if i%2 == 1 {
			sys = "db-01"
		}
		exec(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip,
			raw_header, facility, severity, syslog_version, app_name, message)
			SELECT $1, 3, s.account_id, 0, s.id, '10.0.0.7', '<13>Dec 10 12:00:00 x app: ', 1, $2, 0, 'app', $3
			  FROM systems s WHERE s.name = $4`,
			now.Add(-time.Duration(i)*time.Minute), i%8, fmt.Sprintf("message number %03d", i), sys)
	}
}

var msgRe = regexp.MustCompile(`message number (\d{3})`)

func messages(body string) []string {
	var out []string
	for _, m := range msgRe.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}

var hrefRe = regexp.MustCompile(`data-pager="(\w+)" href="(/logs[^"]*)"`)

// pagerLinks returns the stream's paging links: older, newer and latest.
func pagerLinks(body string) map[string]string {
	links := map[string]string{}
	for _, m := range hrefRe.FindAllStringSubmatch(body, -1) {
		links[m[1]] = strings.ReplaceAll(m[2], "&amp;", "&")
	}
	return links
}

func TestLogsPaging(t *testing.T) {
	h := setup(t)
	seedEvents(t, h)
	cookie := h.loginAdmin()

	resp, body := h.get("/logs", cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /logs: %d", resp.StatusCode)
	}
	// Each message appears twice (summary row and raw); count unique.
	// The stream reads in time order, so the newest (000) comes last.
	page1 := unique(messages(body))
	if len(page1) != 100 || page1[0] != "099" || page1[99] != "000" {
		t.Fatalf("page 1: %d messages, first %v", len(page1), page1[:3])
	}
	if strings.Contains(body, "GLOBEX SECRET") {
		t.Fatal("another account's event is visible")
	}
	links := pagerLinks(body)
	if links["newer"] != "" || links["older"] == "" || links["latest"] != "/logs" {
		t.Fatalf("page 1 links: %v", links)
	}

	_, body = h.get(links["older"], cookie)
	page2 := unique(messages(body))
	if len(page2) != 50 || page2[0] != "149" || page2[49] != "100" {
		t.Fatalf("page 2: %d messages, first %v", len(page2), page2[:1])
	}
	// Page 2 also holds the 151st event (the <script> one), so it's the last page.
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Error("page 2 is missing the oldest event")
	}
	links = pagerLinks(body)
	if links["older"] != "" || links["newer"] == "" || links["latest"] != "/logs" {
		t.Fatalf("page 2 links: %v", links)
	}
	_, body = h.get(links["newer"], cookie)
	if back := unique(messages(body)); len(back) != 100 || back[99] != "000" {
		t.Fatalf("back to newer: %d messages", len(back))
	}
}

func TestLogsFilters(t *testing.T) {
	h := setup(t)
	seedEvents(t, h)
	cookie := h.loginAdmin()

	_, body := h.get("/logs?system=db-01", cookie)
	got := unique(messages(body))
	if len(got) != 75 || got[74] != "001" {
		t.Errorf("system=db-01: %d messages", len(got))
	}
	_, body = h.get("/logs?group=web&range=1h", cookie)
	got = unique(messages(body))
	if len(got) != 30 || got[29] != "000" { // web-01 is every other minute; 60 min window
		t.Errorf("group=web, 1h: %d messages", len(got))
	}
	_, body = h.get("/logs?q=severity:err", cookie)
	for _, m := range unique(messages(body)) {
		n, _ := strconv.Atoi(m) // not Sscan: it reads "048" as octal
		if n%8 > 3 {
			t.Errorf("severity:err included message %s (severity %d)", m, n%8)
		}
	}
	// Jump back in time: ending 100 minutes ago.
	until := time.Now().Add(-100 * time.Minute).UTC().Format(untilLayout)
	_, body = h.get("/logs?until="+url.QueryEscape(until), cookie)
	if got := unique(messages(body)); len(got) == 0 || got[len(got)-1] < "099" {
		t.Errorf("until 100 min ago: newest message %v", got[len(got)-1:])
	}

	resp, body := h.get("/logs?system=nope", cookie)
	if resp.StatusCode != 200 || !strings.Contains(body, "no system named") || len(messages(body)) != 0 {
		t.Errorf("unknown system: %d", resp.StatusCode)
	}
	// Another account's system name finds nothing either.
	if _, body := h.get("/logs?system=gx-01", cookie); strings.Contains(body, "GLOBEX") || !strings.Contains(body, "no system named") {
		t.Error("other account's system name was accepted")
	}
	// Garbage parameters don't break the page.
	for _, q := range []string{"until=yesterday", "before=garbage", "after=1-x", "range=forever"} {
		if resp, _ := h.get("/logs?"+q, cookie); resp.StatusCode != 200 {
			t.Errorf("/logs?%s: %d", q, resp.StatusCode)
		}
	}
}

func TestLogsEscapingAndDetails(t *testing.T) {
	h := setup(t)
	seedEvents(t, h)
	cookie := h.loginAdmin()
	_, body := h.get("/logs?system=web-01&range=24h", cookie)
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatal("message HTML was not escaped")
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatal("escaped message missing")
	}
	if !strings.Contains(body, `&#34;env&#34;: &#34;prod&#34;`) {
		t.Error("structured data not shown")
	}
	if !strings.Contains(body, "&lt;13&gt;Dec 10 12:00:00 x app: message number 000") {
		t.Error("reassembled original message not shown")
	}
}

func TestLogsRequiresLogin(t *testing.T) {
	h := setup(t)
	resp, _ := h.get("/logs?system=web-01", "")
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login?next=") {
		t.Fatalf("anonymous /logs: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func unique(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// The viewer script fetches frag=1 to load more events in place: just the
// events and paging links, without the page around them.
func TestLogsFragment(t *testing.T) {
	h := setup(t)
	seedEvents(t, h)
	cookie := h.loginAdmin()

	_, body := h.get("/logs", cookie)
	older := pagerLinks(body)["older"]
	resp, frag := h.get(older+"&frag=1", cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("fragment: %d", resp.StatusCode)
	}
	if strings.Contains(frag, "<html") || strings.Contains(frag, "bottombar") || strings.Contains(frag, "topbar") {
		t.Error("fragment includes the page around the events")
	}
	if got := unique(messages(frag)); len(got) != 50 || got[49] != "100" {
		t.Errorf("fragment: %d messages", len(got))
	}
	if n := strings.Count(frag, `data-cursor="`); n != 51 {
		t.Errorf("fragment: %d events with cursors, want 51", n)
	}
	// The last page has nothing older; it says so instead of linking.
	if links := pagerLinks(frag); links["older"] != "" || !strings.Contains(frag, "stream-edge") {
		t.Errorf("fragment links: %v", links)
	}
	if strings.Contains(frag, "GLOBEX") {
		t.Error("another account's event in the fragment")
	}
	// Logged out, the fragment redirects to login like any page.
	if resp, _ := h.get(older+"&frag=1", ""); resp.StatusCode != 303 {
		t.Errorf("fragment while logged out: %d", resp.StatusCode)
	}
}

func TestLogsSearch(t *testing.T) {
	h := setup(t)
	seedEvents(t, h)
	cookie := h.loginAdmin()

	search := func(q string) (int, string, []string) {
		resp, body := h.get("/logs?q="+url.QueryEscape(q), cookie)
		return resp.StatusCode, body, unique(messages(body))
	}

	if _, _, got := search(`"number 04"`); len(got) != 10 || got[0] != "049" || got[9] != "040" {
		t.Errorf(`"number 04": %v`, got)
	}
	if _, _, got := search(`"number 04" -host:db-01`); len(got) != 5 {
		t.Errorf(`"number 04" -host:db-01: %v`, got)
	}
	if _, body, got := search("GLOBEX"); len(got) != 0 || strings.Contains(body, "GLOBEX SECRET") {
		t.Error("search found another account's event")
	}

	// Paging keeps the search: all 150 numbered events match, over two pages.
	_, body, got := search("number")
	if len(got) != 100 {
		t.Fatalf("number: %d on page 1", len(got))
	}
	older := pagerLinks(body)["older"]
	if !strings.Contains(older, "q=number") {
		t.Fatalf("older link drops the search: %s", older)
	}
	if _, body = h.get(older, cookie); len(unique(messages(body))) != 50 || strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("number page 2: %d messages", len(unique(messages(body))))
	}
	// The system picker keeps the search too.
	if !strings.Contains(body, `href="/logs?q=number&amp;system=db-01"`) {
		t.Error("picker link drops the search")
	}

	// A broken search explains itself and runs nothing.
	code, body, got := search(`"open`)
	if code != 200 || !strings.Contains(body, "Couldn't run that search") || len(got) != 0 {
		t.Errorf(`"open: %d, %d messages`, code, len(got))
	}
	if code, body, _ = search("severity:loud"); code != 200 || !strings.Contains(body, "isn&#39;t a severity") {
		t.Errorf("severity:loud: %d", code)
	}
	// The query is echoed into the box, escaped.
	if _, body, _ = search(`<b>"x`); !strings.Contains(body, `value="&lt;b&gt;&#34;x"`) {
		t.Error("query not escaped in the search box")
	}
	// No matches: says so, with the query.
	if _, body, _ = search("zzzz"); !strings.Contains(body, "No events matching <code>zzzz</code>") {
		t.Error("no-match message missing")
	}

	// Programs link to a search for them.
	if _, body, _ = search(`"number 001"`); !strings.Contains(body, `<a class="p" href="/logs?q=program%3Aapp">app:</a>`) {
		t.Error("program link missing")
	}
}

func TestMessageParts(t *testing.T) {
	link := func(s string) string { return "/s/" + s }
	render := func(msg string, p accounts.Prefs) string {
		var b strings.Builder
		for _, p := range messageParts(msg, p, link) {
			if p.URL != "" {
				fmt.Fprintf(&b, "[%s|%s]", p.Text, p.URL)
			} else {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	ips := accounts.DefaultPrefs()
	for in, want := range map[string]string{
		"Failed password from 192.168.4.20 port 22": "Failed password from [192.168.4.20|/s/192.168.4.20] port 22",
		"10.0.0.1->10.0.0.2":                        "[10.0.0.1|/s/10.0.0.1]->[10.0.0.2|/s/10.0.0.2]",
		"version 1.2.3.4.5 released":                "version 1.2.3.4.5 released",
		"256.1.1.1 is not an address":               "256.1.1.1 is not an address",
		"ends with 8.8.8.8":                         "ends with [8.8.8.8|/s/8.8.8.8]",
		"no addresses here":                         "no addresses here",
		"mail to bob@example.com":                   "mail to bob@example.com", // emails off by default
	} {
		if got := render(in, ips); got != want {
			t.Errorf("%q:\n got %s\nwant %s", in, got, want)
		}
	}

	all := accounts.Prefs{LinkIPs: true, LinkEmails: true, LinkUUIDs: true, LinkURLs: true}
	for in, want := range map[string]string{
		"to <bob.smith@mail.example.com>, relay=x":      "to <[bob.smith@mail.example.com|/s/bob.smith@mail.example.com]>, relay=x",
		"req 3f2c1a9e-0b7d-4c1e-9a55-2f1e0c9b8a77 done": "req [3f2c1a9e-0b7d-4c1e-9a55-2f1e0c9b8a77|/s/3f2c1a9e-0b7d-4c1e-9a55-2f1e0c9b8a77] done",
		// A URL is one link, even with an address inside; trailing punctuation stays out.
		"see http://10.0.0.5:8080/health?x=1.": "see [http://10.0.0.5:8080/health?x=1|/s/http://10.0.0.5:8080/health?x=1].",
		"from 10.0.0.5 to ops@example.com":     "from [10.0.0.5|/s/10.0.0.5] to [ops@example.com|/s/ops@example.com]",
	} {
		if got := render(in, all); got != want {
			t.Errorf("%q:\n got %s\nwant %s", in, got, want)
		}
	}
	if got := render("from 10.0.0.5", accounts.Prefs{}); got != "from 10.0.0.5" {
		t.Errorf("all links off: %s", got)
	}
}

func TestQuoteTerm(t *testing.T) {
	for in, want := range map[string]string{
		"sshd": "sshd", "postfix/smtp": "postfix/smtp", "my app": `"my app"`,
		`a"b`: `"a\"b"`, "-x": `"-x"`, "OR": `"OR"`, "f(x)": `"f(x)"`,
	} {
		if got := quoteTerm(in); got != want {
			t.Errorf("quoteTerm(%q) = %s, want %s", in, got, want)
		}
		// Whatever it writes must parse back to the same program term.
		n, err := query.Parse("program:" + quoteTerm(in))
		if err != nil || query.String(n) != query.String(query.Term{Field: "program", Value: in}) {
			t.Errorf("program:%s parses to %s (%v)", quoteTerm(in), query.String(n), err)
		}
	}
}

// A search that runs too long is stopped, with advice instead of an error page.
func TestLogsSearchTimeout(t *testing.T) {
	h := setup(t)
	seedEvents(t, h)
	cookie := h.loginAdmin()
	old := searchTimeout
	searchTimeout = time.Nanosecond
	defer func() { searchTimeout = old }()

	resp, body := h.get("/logs?q=zz", cookie)
	if resp.StatusCode != 200 || !strings.Contains(body, "so it was stopped") || len(messages(body)) != 0 {
		t.Errorf("timeout: %d", resp.StatusCode)
	}
}

// Narrowed to a system or group, the picker is highlighted with an × back to
// all systems, and the search box says what it searches. System links
// everywhere open that scope, not a host: search.
func TestViewerScope(t *testing.T) {
	h, acme, _, q := pagesSetup(t)
	web01 := q(`SELECT id FROM systems WHERE name = 'web-01'`)

	_, body := h.get("/logs", acme)
	if strings.Contains(body, "bar-systems scoped") || strings.Contains(body, `class="bar-clear"`) {
		t.Error("unscoped view shows a scope")
	}
	for _, u := range []string{"/logs?system=web-01&q=message", "/logs?group=web"} {
		_, body = h.get(u, acme)
		name := "web-01"
		if strings.Contains(u, "group") {
			name = "web"
		}
		if !strings.Contains(body, `<details class="pop bar-systems scoped">`) ||
			!strings.Contains(body, `<a class="bar-clear" href="/logs?q=message" title="Show all systems"`) && !strings.Contains(body, `<a class="bar-clear" href="/logs" title="Show all systems"`) ||
			!strings.Contains(body, `placeholder='Search `+name+`, e.g.`) {
			t.Errorf("%s: scope not shown", u)
		}
	}
	// The × keeps the search.
	if _, body = h.get("/logs?system=web-01&q=message", acme); !strings.Contains(body, `<a class="bar-clear" href="/logs?q=message"`) {
		t.Error("× drops the search")
	}

	// In the stream, on the system page and on the group page, a system's
	// link is its scope.
	if _, body = h.get("/logs", acme); !strings.Contains(body, `<a class="h" href="/logs?system=web-01">web-01</a>`) {
		t.Error("stream system link")
	}
	if _, body = h.get("/systems/"+id(web01), acme); !strings.Contains(body, `href="/logs?system=web-01">View Events</a>`) {
		t.Error("system page View Events")
	}
	if _, body = h.get("/groups/"+id(q(`SELECT id FROM groups WHERE name = 'web'`)), acme); !strings.Contains(body, `<a class="name" href="/logs?system=web-01" title="View events">web-01</a>`) {
		t.Error("group page system link")
	}
	if strings.Contains(body, "host%3Aweb-01") {
		t.Error("a host: link is left")
	}
}
