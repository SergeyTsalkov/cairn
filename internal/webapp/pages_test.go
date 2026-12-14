package webapp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"cairn/internal/intakes"
	"cairn/internal/partitions"
	"cairn/internal/testdb"
)

// pagesSetup seeds events (Acme: web-01, db-01 and group "web"; Globex:
// gx-01) and returns logged-in cookies for Acme and Globex.
func pagesSetup(t *testing.T) (h *harness, acme, globex string, q func(sql string, args ...any) int64) {
	h = setup(t)
	seedEvents(t, h)
	ctx := context.Background()
	if _, err := h.store.CreateLogin(ctx, "Globex", "hank@globex.com", "globexpassword"); err != nil {
		t.Fatal(err)
	}
	pool := testdb.Pool(t)
	// q runs SQL and returns the first column of the first row (0 if none).
	q = func(sql string, args ...any) int64 {
		t.Helper()
		var v int64
		rows, err := pool.Query(ctx, sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		if rows.Next() {
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return v
	}
	return h, h.loginAdmin(), h.loginAs(url.Values{"email": {"hank@globex.com"}, "password": {"globexpassword"}}), q
}

func id(n int64) string { return fmt.Sprint(n) }

func wantRedirect(t *testing.T, resp *http.Response, body, prefix string) string {
	t.Helper()
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), prefix) {
		t.Fatalf("want a redirect to %s, got %d %s\n%s", prefix, resp.StatusCode, resp.Header.Get("Location"), body)
	}
	return resp.Header.Get("Location")
}

func TestNewPagesRequireLogin(t *testing.T) {
	h := setup(t)
	for _, p := range []string{"/", "/setup", "/groups/new", "/groups/all", "/groups/1", "/groups/1/edit", "/systems/1",
		"/searches/new", "/searches/1/edit", "/settings/profile", "/settings/viewer", "/settings/watch", "/settings/members",
		"/settings/intakes", "/settings/intakes/1", "/settings/intakes/1/filters"} {
		if resp, _ := h.get(p, ""); resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
			t.Errorf("GET %s logged out: %d %s", p, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	for _, p := range []string{"/groups", "/groups/1", "/groups/1/delete", "/systems/1", "/searches", "/searches/1",
		"/searches/1/delete", "/settings/profile", "/settings/viewer", "/settings/watch", "/watch/searches", "/watch/seen", "/watch/dismiss", "/watch/dismiss-all", "/settings/intakes/1", "/settings/intakes/1/filters"} {
		// Not a redirect for a POST: the form's data would be lost anyway.
		if resp, _ := h.postForm(p, url.Values{"name": {"x"}}, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("POST %s logged out: %d", p, resp.StatusCode)
		}
	}
}

func TestGroups(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	db01 := q(`SELECT id FROM systems WHERE name = 'db-01'`)
	gx01 := q(`SELECT id FROM systems WHERE name = 'gx-01'`)

	// Create: a pattern, a picked system, and another account's system (ignored).
	resp, body := h.postForm("/groups", url.Values{"name": {"Webs"}, "include": {" WEB-*, web-*,"},
		"system": {id(db01), id(gx01)}}, acme)
	saved := wantRedirect(t, resp, body, "/groups/")
	gid := q(`SELECT id FROM groups WHERE name = 'Webs'`)
	loc := "/groups/" + id(gid)
	if saved != loc+"?note=Group+saved." {
		t.Errorf("redirected to %s", saved)
	}
	if q(`SELECT count(*) FROM group_system WHERE group_id = $1`, gid) != 1 {
		t.Error("another account's system was added to the group")
	}
	if inc := q(`SELECT cardinality(include) FROM groups WHERE id = $1`, gid); inc != 1 {
		t.Errorf("include patterns not normalised: %d", inc)
	}

	// Details: pattern members and picked ones; a system that appears later
	// joins by its name, with no edit.
	q(`INSERT INTO systems (account_id, name) SELECT account_id, 'web-02' FROM systems WHERE name = 'web-01'`)
	_, body = h.get(saved, acme)
	for _, want := range []string{"Group saved.", "web-01", "web-02", "db-01", "(3)"} {
		if !strings.Contains(body, want) {
			t.Errorf("group page lacks %q", want)
		}
	}
	if strings.Contains(body, "gx-01") {
		t.Error("group page shows another account's system")
	}
	_, body = h.get(loc+"?filter=web", acme)
	if !strings.Contains(body, "web-02") || strings.Contains(body, ">db-01<") {
		t.Error("system filter doesn't work")
	}

	// The viewer's group filter follows pattern membership too.
	q(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header,
		facility, severity, syslog_version, message)
		SELECT now(), 3, account_id, 0, id, '10.0.0.8', '', 1, 6, 0, 'from the new web box' FROM systems WHERE name = 'web-02'`)
	_, body = h.get("/logs?group=Webs", acme)
	if !strings.Contains(body, "from the new web box") || !strings.Contains(body, "message number 001") {
		t.Error("viewer's group filter misses pattern or picked members")
	}

	// The dashboard has a card per group, after All Systems.
	_, body = h.get("/", acme)
	all, webs := strings.Index(body, ">All Systems<"), strings.Index(body, ">Webs<")
	if all < 0 || webs < all || !strings.Contains(body, `href="/logs?group=Webs"`) {
		t.Error("dashboard cards missing or out of order")
	}
	// A system's name opens its events; the pencil, its settings.
	web01 := q(`SELECT id FROM systems WHERE name = 'web-01'`)
	if !strings.Contains(body, `<a href="/logs?system=web-01" title="View events">web-01</a><a class="edit" href="/systems/`+id(web01)+`"`) {
		t.Error("dashboard system links wrong")
	}

	// Validation: re-shows the form with the problem and what was typed.
	for name, form := range map[string]url.Values{
		"duplicate":   {"name": {"web"}},
		"blank":       {"name": {"  "}},
		"built in":    {"name": {"all systems"}},
		"match-all":   {"name": {"Everything"}, "include": {"*"}},
		"match-all ?": {"name": {"Everything"}, "include": {"web*, ?*"}},
	} {
		resp, body := h.postForm("/groups", form, acme)
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "alert-danger") {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}

	// Another account can't see, change or delete it.
	for _, p := range []string{loc, loc + "/edit"} {
		if resp, _ := h.get(p, globex); resp.StatusCode != http.StatusNotFound {
			t.Errorf("Globex GET %s: %d", p, resp.StatusCode)
		}
	}
	if resp, _ := h.postForm(loc, url.Values{"name": {"pwned"}}, globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Globex update: %d", resp.StatusCode)
	}
	if resp, _ := h.postForm(loc+"/delete", nil, globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Globex delete: %d", resp.StatusCode)
	}

	// Edit: rename, drop the pattern.
	resp, body = h.postForm(loc, url.Values{"name": {"Web boxes"}, "include": {""}, "system": {id(db01)}}, acme)
	wantRedirect(t, resp, body, loc)
	_, body = h.get(loc, acme)
	if !strings.Contains(body, "Web boxes") || strings.Contains(body, "web-02") {
		t.Error("edit didn't apply")
	}

	// Delete: an intake that fed it and a saved search in it survive.
	q(`INSERT INTO intakes (account_id, group_id, name, protocol, port) VALUES ((SELECT account_id FROM groups WHERE id = $1), $1, 'feeds', 'udp', 19999)`, gid)
	q(`INSERT INTO saved_searches (account_id, group_id, name, query) SELECT account_id, id, 'kept', 'x' FROM groups WHERE id = $1`, gid)
	resp, body = h.postForm(loc+"/delete", nil, acme)
	wantRedirect(t, resp, body, "/")
	if q(`SELECT count(*) FROM groups WHERE id = $1`, gid) != 0 ||
		q(`SELECT count(*) FROM intakes WHERE name = 'feeds' AND group_id IS NULL`) != 1 ||
		q(`SELECT count(*) FROM saved_searches WHERE name = 'kept' AND group_id IS NULL`) != 1 {
		t.Error("delete didn't remove the group cleanly")
	}
}

func TestSystemPage(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	web01 := q(`SELECT id FROM systems WHERE name = 'web-01'`)
	q(`INSERT INTO system_ip (system_id, ip) VALUES ($1, '10.0.0.7')`, web01)
	q(`INSERT INTO groups (account_id, name, include) SELECT account_id, 'Pattern', '{web-*}' FROM systems WHERE id = $1`, web01)
	q(`INSERT INTO groups (account_id, name) SELECT account_id, 'Other' FROM systems WHERE id = $1`, web01)
	other := q(`SELECT id FROM groups WHERE name = 'Other'`)
	page := "/systems/" + id(web01)

	_, body := h.get(page, acme)
	for _, want := range []string{"10.0.0.7", "also included by its pattern <code>web-*</code>", `value="` + id(other) + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("system page lacks %q", want)
		}
	}
	resp, body := h.postForm(page, url.Values{"group": {id(other)}}, acme)
	wantRedirect(t, resp, body, page)
	if q(`SELECT count(*) FROM group_system WHERE system_id = $1`, web01) != 1 ||
		q(`SELECT count(*) FROM group_system WHERE system_id = $1 AND group_id = $2`, web01, other) != 1 {
		t.Error("groups not saved")
	}
	if resp, _ := h.get(page, globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Globex sees Acme's system: %d", resp.StatusCode)
	}
	if resp, _ := h.postForm(page, url.Values{}, globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Globex changes Acme's system: %d", resp.StatusCode)
	}
}

func TestSavedSearches(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	web := q(`SELECT id FROM groups WHERE name = 'web'`)

	// The viewer's Save Search button carries the search, group and system.
	_, body := h.get("/logs?system=web-01&q=failed", acme)
	if !strings.Contains(body, `href="/searches/new?q=host%3Aweb-01&#43;%28failed%29"`) {
		t.Error("Save Search link doesn't carry the system and query")
	}
	_, body = h.get("/searches/new?q=boom&groupname=web", acme)
	if !strings.Contains(body, `<option value="`+id(web)+`" selected>web</option>`) || !strings.Contains(body, ">boom</textarea>") {
		t.Error("form not prefilled from the viewer")
	}

	// A broken query is refused with the parser's message.
	resp, body := h.postForm("/searches", url.Values{"name": {"Bad"}, "query": {`"open`}}, acme)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "never closed") {
		t.Errorf("bad query: %d", resp.StatusCode)
	}
	// A group from another account is refused.
	gx := q(`INSERT INTO groups (account_id, name) SELECT id, 'gx group' FROM accounts WHERE name = 'Globex' RETURNING id`)
	if resp, _ := h.postForm("/searches", url.Values{"name": {"X"}, "query": {"x"}, "group": {id(gx)}}, acme); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("another account's group: %d", resp.StatusCode)
	}

	// Saved, it's on the dashboard card and the group page, linking to the viewer.
	resp, body = h.postForm("/searches", url.Values{"name": {"Failures"}, "query": {"failed -cron"}, "group": {id(web)}, "dashboard": {"1"}}, acme)
	wantRedirect(t, resp, body, "/groups/"+id(web))
	sid := q(`SELECT id FROM saved_searches WHERE name = 'Failures'`)
	link := `href="/logs?group=web&amp;q=failed&#43;-cron"`
	_, body = h.get("/", acme)
	if !strings.Contains(body, link) || !strings.Contains(body, ">Failures<") {
		t.Error("saved search missing from the dashboard")
	}
	_, body = h.get("/groups/"+id(web), acme)
	if !strings.Contains(body, link) {
		t.Error("saved search missing from the group page")
	}

	// Hidden from the dashboard, it still shows on its group's page.
	edit := "/searches/" + id(sid)
	resp, body = h.postForm(edit, url.Values{"name": {"Failures"}, "query": {"failed"}, "group": {id(web)}}, acme)
	wantRedirect(t, resp, body, "/groups/")
	if _, body = h.get("/", acme); strings.Contains(body, ">Failures<") {
		t.Error("search hidden from the dashboard still shows there")
	}
	if _, body = h.get("/groups/"+id(web), acme); !strings.Contains(body, ">Failures<") {
		t.Error("hidden search missing from its group page")
	}

	// Another account can't see or change it.
	if resp, _ := h.get(edit+"/edit", globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Globex edit form: %d", resp.StatusCode)
	}
	if resp, _ := h.postForm(edit, url.Values{"name": {"pwned"}, "query": {"x"}}, globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Globex update: %d", resp.StatusCode)
	}
	if resp, _ := h.postForm(edit+"/delete", nil, globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Globex delete: %d", resp.StatusCode)
	}
	if _, body = h.get("/", globex); strings.Contains(body, "Failures") {
		t.Error("Globex dashboard shows Acme's search")
	}

	resp, body = h.postForm(edit+"/delete", nil, acme)
	wantRedirect(t, resp, body, "/")
	if q(`SELECT count(*) FROM saved_searches WHERE id = $1`, sid) != 0 {
		t.Error("not deleted")
	}
}

func TestSettingsPages(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	ctx := context.Background()
	h.store.CreateLogin(ctx, "Acme", "second@acme.com", "secondpassword")

	// Profile: a display name.
	resp, body := h.postForm("/settings/profile", url.Values{"name": {"Ada Admin"}}, acme)
	wantRedirect(t, resp, body, "/settings/profile")
	if _, body = h.get("/settings/profile", acme); !strings.Contains(body, `value="Ada Admin"`) {
		t.Error("name not saved")
	}

	// Members: the account's logins only.
	_, body = h.get("/settings/members", acme)
	if !strings.Contains(body, "admin@acme.com") || !strings.Contains(body, "second@acme.com") || strings.Contains(body, "globex") {
		t.Error("members page shows the wrong logins")
	}

	// Viewer preferences change which parts of messages are links.
	q(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header,
		facility, severity, syslog_version, message)
		SELECT now(), 3, account_id, 0, id, '10.0.0.8', '', 1, 6, 0, 'mail for ops@example.com from 10.1.2.3' FROM systems WHERE name = 'web-01'`)
	emailLink := `<a class="ip" href="/logs?q=ops%40example.com">ops@example.com</a>`
	ipLink := `>10.1.2.3</a>`
	if _, body = h.get("/logs", acme); strings.Contains(body, emailLink) || !strings.Contains(body, ipLink) {
		t.Error("default links wrong (want IPs, not emails)")
	}
	resp, body = h.postForm("/settings/viewer", url.Values{"link_emails": {"1"}}, acme)
	wantRedirect(t, resp, body, "/settings/viewer")
	if _, body = h.get("/logs", acme); !strings.Contains(body, emailLink) || strings.Contains(body, ipLink) {
		t.Error("saved link preferences not applied")
	}
	if strings.Contains(body, `data-favicon`) {
		t.Error("favicon preference unticked but still on")
	}
	if _, body = h.get("/logs", globex); strings.Contains(body, "ops@example") {
		t.Error("Globex sees Acme's events")
	}
}

func TestIntakeSettings(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	ctx := context.Background()
	in := q(`INSERT INTO intakes (account_id, name, protocol, port) SELECT id, 'main', 'udp', 15514 FROM accounts WHERE name = 'Acme' RETURNING id`)
	web := q(`SELECT id FROM groups WHERE name = 'web'`)
	gx := q(`INSERT INTO groups (account_id, name) SELECT id, 'gx group' FROM accounts WHERE name = 'Globex' RETURNING id`)
	page := "/settings/intakes/" + id(in)

	// Changes notify the receiver.
	conn, err := testdb.Pool(t).Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+intakes.ChangedChannel); err != nil {
		t.Fatal(err)
	}
	notified := func() bool {
		wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := conn.Conn().WaitForNotification(wctx)
		return err == nil
	}

	_, body := h.get("/settings/intakes", acme)
	if !strings.Contains(body, "example.com:15514") || !strings.Contains(body, "Accepts unrecognised senders") {
		t.Error("intake list wrong")
	}
	_, body = h.get("/setup", acme)
	if !strings.Contains(body, "*.* @example.com:15514") || !strings.Contains(body, "--udp") {
		t.Error("setup instructions wrong")
	}

	resp, body := h.postForm(page, url.Values{"name": {"Main feed"}, "group": {id(web)}, "keep_months": {"6"}}, acme)
	wantRedirect(t, resp, body, "/settings/intakes")
	if q(`SELECT count(*) FROM intakes WHERE id = $1 AND name = 'Main feed' AND NOT auto_add AND group_id = $2 AND keep_months = 6`, in, web) != 1 {
		t.Error("settings not saved")
	}
	if !notified() {
		t.Error("no notification after saving settings")
	}
	for name, form := range map[string]url.Values{
		"keep 0":        {"name": {"x"}, "keep_months": {"0"}},
		"blank name":    {"name": {""}, "keep_months": {"3"}},
		"other's group": {"name": {"x"}, "keep_months": {"3"}, "group": {id(gx)}},
	} {
		if resp, _ := h.postForm(page, form, acme); resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}

	// Filters: a bad regex is pointed out by row; blanks are dropped.
	filters := page + "/filters"
	resp, body = h.postForm(filters, url.Values{"rows": {"3"},
		"pattern0": {"noise"}, "kind0": {"string"}, "active0": {"1"},
		"pattern1": {"(unclosed"}, "kind1": {"regex"}, "active1": {"1"}}, acme)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "Filter 2: not a valid regular expression") ||
		!strings.Contains(body, `value="(unclosed"`) {
		t.Errorf("bad regex: %d", resp.StatusCode)
	}
	resp, body = h.postForm(filters, url.Values{"rows": {"4"},
		"pattern0": {"noise"}, "kind0": {"string"}, "active0": {"1"}, "description0": {"chatter"},
		"pattern1": {`^\S+ CRON`}, "kind1": {"regex"},
		"pattern2": {""}, "kind2": {"string"}, "active2": {"1"}}, acme)
	wantRedirect(t, resp, body, filters)
	if q(`SELECT count(*) FROM intake_filters WHERE intake_id = $1`, in) != 2 ||
		q(`SELECT count(*) FROM intake_filters WHERE intake_id = $1 AND pattern = '^\S+ CRON' AND is_regex AND NOT active`, in) != 1 {
		t.Error("filters not saved as entered")
	}
	if !notified() {
		t.Error("no notification after saving filters")
	}
	_, body = h.get(filters, acme)
	if !strings.Contains(body, `value="chatter"`) {
		t.Error("filters page doesn't show saved filters")
	}

	// Another account can't see or change any of it.
	for _, p := range []string{page, filters} {
		if resp, _ := h.get(p, globex); resp.StatusCode != http.StatusNotFound {
			t.Errorf("Globex GET %s: %d", p, resp.StatusCode)
		}
		if resp, _ := h.postForm(p, url.Values{"name": {"x"}, "keep_months": {"3"}, "rows": {"0"}}, globex); resp.StatusCode != http.StatusNotFound {
			t.Errorf("Globex POST %s: %d", p, resp.StatusCode)
		}
	}
	if _, body = h.get("/settings/intakes", globex); strings.Contains(body, "15514") {
		t.Error("Globex sees Acme's intake")
	}
}

func TestAddAndRemoveIntakes(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	ctx := context.Background()
	web := q(`SELECT id FROM groups WHERE name = 'web'`)
	// Another account's intake holds the first port of the range (15514-15516).
	q(`INSERT INTO intakes (account_id, name, protocol, port) SELECT id, 'gx', 'tcp', 15514 FROM accounts WHERE name = 'Globex'`)

	conn, err := testdb.Pool(t).Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	conn.Exec(ctx, "LISTEN "+intakes.ChangedChannel)
	notified := func() bool {
		wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := conn.Conn().WaitForNotification(wctx)
		return err == nil
	}

	_, body := h.get("/settings/intakes", acme)
	if !strings.Contains(body, `href="/settings/intakes/new"`) {
		t.Error("intake list has no New Intake button")
	}
	_, body = h.get("/settings/intakes/new", acme)
	if !strings.Contains(body, `action="/settings/intakes"`) || !strings.Contains(body, "Create Intake") || strings.Contains(body, "Delete this intake") {
		t.Error("new intake form wrong")
	}

	// Validation re-shows the form with what was typed.
	for name, form := range map[string]url.Values{
		"blank name":    {"name": {""}, "protocol": {"udp"}, "keep_months": {"3"}},
		"bad protocol":  {"name": {"x"}, "protocol": {"sctp"}, "keep_months": {"3"}},
		"keep 0":        {"name": {"x"}, "protocol": {"udp"}, "keep_months": {"0"}},
		"other's group": {"name": {"x"}, "protocol": {"udp"}, "keep_months": {"3"}, "group": {fmt.Sprint(q(`INSERT INTO groups (account_id, name) SELECT id, 'gx group' FROM accounts WHERE name = 'Globex' RETURNING id`))}},
	} {
		if resp, body := h.postForm("/settings/intakes", form, acme); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "alert-danger") {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	if n := q(`SELECT count(*) FROM intakes`); n != 1 {
		t.Fatalf("invalid forms created intakes: %d", n)
	}

	// Created on the lowest port no intake uses with either protocol.
	resp, body := h.postForm("/settings/intakes", url.Values{"name": {"Routers"}, "protocol": {"udp"}, "auto_add": {"1"},
		"group": {id(web)}, "keep_months": {"6"}}, acme)
	loc := wantRedirect(t, resp, body, "/settings/intakes?note=")
	if !strings.Contains(loc, "example.com%3A15515") {
		t.Errorf("note doesn't give the address: %s", loc)
	}
	routers := q(`SELECT id FROM intakes WHERE name = 'Routers' AND protocol = 'udp' AND port = 15515 AND auto_add AND group_id = $1 AND keep_months = 6`, web)
	if routers == 0 {
		t.Fatal("intake not created as entered")
	}
	if !notified() {
		t.Error("receiver not told about the new intake")
	}
	resp, body = h.postForm("/settings/intakes", url.Values{"name": {"Switches"}, "protocol": {"tcp"}, "keep_months": {"3"}}, acme)
	wantRedirect(t, resp, body, "/settings/intakes")
	if q(`SELECT count(*) FROM intakes WHERE name = 'Switches' AND protocol = 'tcp' AND port = 15516 AND NOT auto_add`) != 1 {
		t.Error("second intake didn't get the next port")
	}
	notified()
	// The range is now full.
	resp, body = h.postForm("/settings/intakes", url.Values{"name": {"One more"}, "protocol": {"udp"}, "keep_months": {"3"}}, acme)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "Every port from 15514 to 15516 is taken") {
		t.Errorf("full range: %d", resp.StatusCode)
	}

	// Delete: another account can't; the owner can, and filters go with it.
	page := "/settings/intakes/" + id(routers)
	q(`INSERT INTO intake_filters (account_id, intake_id, position, pattern) SELECT account_id, id, 0, 'x' FROM intakes WHERE id = $1`, routers)
	if resp, _ := h.postForm(page+"/delete", nil, globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("Globex delete: %d", resp.StatusCode)
	}
	_, body = h.get(page, acme)
	if !strings.Contains(body, `action="`+page+`/delete"`) || !strings.Contains(body, "data-confirm") {
		t.Error("intake page has no confirmed delete button")
	}
	resp, body = h.postForm(page+"/delete", nil, acme)
	wantRedirect(t, resp, body, "/settings/intakes?note=")
	if q(`SELECT count(*) FROM intakes WHERE id = $1`, routers) != 0 || q(`SELECT count(*) FROM intake_filters WHERE intake_id = $1`, routers) != 0 {
		t.Error("intake or its filters not deleted")
	}
	if !notified() {
		t.Error("receiver not told about the deletion")
	}
	// Its port is free again.
	h.postForm("/settings/intakes", url.Values{"name": {"Again"}, "protocol": {"tcp"}, "keep_months": {"3"}}, acme)
	if q(`SELECT count(*) FROM intakes WHERE name = 'Again' AND port = 15515`) != 1 {
		t.Error("freed port not reused")
	}
}

// Times are in the viewer's timezone without a footer saying so.
func TestNoTimezoneFooter(t *testing.T) {
	h, acme, _, _ := pagesSetup(t)
	for _, p := range []string{"/", "/settings/profile"} {
		if _, body := h.get(p, acme); strings.Contains(body, "Times shown in") {
			t.Errorf("%s still has the timezone footer", p)
		}
	}
}

func TestAlertPages(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	web := q(`SELECT id FROM groups WHERE name = 'web'`)
	search := q(`INSERT INTO saved_searches (account_id, group_id, name, query) SELECT account_id, id, 'Numbers', 'message number' FROM groups WHERE id = $1 RETURNING id`, web)
	theirs := q(`INSERT INTO saved_searches (account_id, name, query) SELECT id, 'Theirs', 'x' FROM accounts WHERE name = 'Globex' RETURNING id`)

	var posts []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		posts = append(posts, string(b))
		if strings.Contains(r.URL.Path, "broken") {
			http.Error(w, "nope", http.StatusForbidden)
		}
	}))
	defer hook.Close()

	for _, p := range []string{"/alerts", "/alerts/new", "/alerts/1"} {
		if resp, _ := h.get(p, ""); resp.StatusCode != http.StatusSeeOther {
			t.Errorf("GET %s logged out: %d", p, resp.StatusCode)
		}
	}
	for _, p := range []string{"/alerts", "/alerts/1", "/alerts/1/test", "/alerts/1/active", "/alerts/1/delete"} {
		if resp, _ := h.postForm(p, nil, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("POST %s logged out: %d", p, resp.StatusCode)
		}
	}

	_, body := h.get("/alerts", acme)
	if !strings.Contains(body, `href="/alerts"`) || !strings.Contains(body, "Create an alert") {
		t.Error("empty alerts page wrong")
	}
	_, body = h.get(fmt.Sprintf("/alerts/new?search=%d", search), acme)
	if !strings.Contains(body, fmt.Sprintf(`<option value="%d" selected>Numbers`, search)) || strings.Contains(body, "Theirs") {
		t.Error("new alert form doesn't preselect the search, or shows another account's")
	}

	form := url.Values{"search": {id(search)}, "every": {"10"}, "trigger": {"at_least"}, "threshold": {"3"},
		"timezone": {"America/Chicago"}, "url": {hook.URL + "/ok"}}
	for name, mod := range map[string]func(url.Values){
		"bad url":        func(v url.Values) { v.Set("url", "not a url") },
		"bad timezone":   func(v url.Values) { v.Set("timezone", "Nowhere/Special") },
		"bad frequency":  func(v url.Values) { v.Set("every", "7") },
		"other's search": func(v url.Values) { v.Set("search", id(theirs)) },
		"no search":      func(v url.Values) { v.Del("search") },
		"threshold 0":    func(v url.Values) { v.Set("threshold", "0") },
	} {
		v := url.Values{}
		for k, vs := range form {
			v[k] = append([]string(nil), vs...)
		}
		mod(v)
		if resp, body := h.postForm("/alerts", v, acme); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "alert-danger") {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	resp, body := h.postForm("/alerts", form, acme)
	wantRedirect(t, resp, body, "/alerts?note=")
	alert := q(`SELECT id FROM alerts WHERE search_id = $1 AND every_minutes = 10 AND threshold = 3 AND timezone = 'America/Chicago'`, search)
	if alert == 0 {
		t.Fatal("alert not created as entered")
	}
	page := "/alerts/" + id(alert)

	_, body = h.get("/alerts", acme)
	for _, want := range []string{">Numbers<", "in web", "every 10 minutes", "at least 3 new matches", "Hasn&#39;t fired yet", `href="` + page + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("alerts list lacks %q", want)
		}
	}
	if _, body = h.get("/alerts?filter=nomatch", acme); strings.Contains(body, ">Numbers<") {
		t.Error("filter doesn't filter")
	}
	_, body = h.get(page, acme)
	if !strings.Contains(body, "<code>message number</code>") || !strings.Contains(body, "Next check:") || !strings.Contains(body, "Send Test Data") {
		t.Error("edit page wrong")
	}
	_, body = h.get(fmt.Sprintf("/searches/%d/edit", search), acme)
	if !strings.Contains(body, `href="`+page+`"`) || !strings.Contains(body, "Its 1 alert will be deleted too.") {
		t.Error("saved search page doesn't show its alert")
	}

	// Send Test posts recent matches and shows what went; a refusing
	// webhook shows why.
	resp, body = h.postForm(page+"/test", nil, acme)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Test sent. The webhook answered 200 OK.") ||
		!strings.Contains(body, "Sent as <code>application/json</code>") {
		t.Errorf("test result page: %d", resp.StatusCode)
	}
	if len(posts) != 1 || !strings.Contains(posts[0], `"test":true`) || !strings.Contains(posts[0], "message number") {
		t.Fatalf("test post: %v", posts)
	}
	q(`UPDATE alerts SET url = $1 WHERE id = $2`, hook.URL+"/broken", alert)
	if _, body = h.postForm(page+"/test", nil, acme); !strings.Contains(body, "Test failed: the webhook answered 403 Forbidden: nope") {
		t.Error("test failure not shown")
	}

	// A custom request: saved, a typo refused, and the test shows the body.
	custom := url.Values{"every": {"10"}, "trigger": {"at_least"}, "threshold": {"1"}, "timezone": {"UTC"}, "url": {hook.URL},
		"body": {`{"text": "HEY GUYS! {{message}}"}`}, "body_format": {"json"}, "headers": {"X-Api-Key: k1"}, "per_match": {"1"}}
	resp, body = h.postForm(page, custom, acme)
	wantRedirect(t, resp, body, "/alerts")
	if q(`SELECT count(*) FROM alerts WHERE id = $1 AND body LIKE '%HEY GUYS%' AND headers = 'X-Api-Key: k1' AND per_match`, alert) != 1 {
		t.Error("custom request not saved")
	}
	_, body = h.get(page, acme)
	if !strings.Contains(body, `<details class="mx-1 mb-3 customize" open>`) || !strings.Contains(body, "HEY GUYS! {{message}}") {
		t.Error("customized alert doesn't open the section")
	}
	posts = nil
	if _, body = h.postForm(page+"/test", nil, acme); !strings.Contains(body, "HEY GUYS! message number") {
		t.Error("test doesn't show the custom body")
	}
	typo := url.Values{}
	for k, v := range custom {
		typo[k] = v
	}
	typo.Set("body", `{"text": "{{mesage}}"}`)
	if resp, body := h.postForm(page, typo, acme); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "Unknown placeholder {{mesage}}") {
		t.Errorf("typo: %d", resp.StatusCode)
	}

	// Edit keeps the search; deactivate and reactivate.
	edit := url.Values{"search": {id(theirs)}, "every": {"1"}, "trigger": {"none"}, "timezone": {"UTC"}, "url": {hook.URL}, "hide_messages": {"1"}}
	resp, body = h.postForm(page, edit, acme)
	wantRedirect(t, resp, body, "/alerts")
	if q(`SELECT count(*) FROM alerts WHERE id = $1 AND search_id = $2 AND every_minutes = 1 AND trigger = 'none' AND hide_messages`, alert, search) != 1 {
		t.Error("edit not saved, or the search changed")
	}
	h.postForm(page+"/active", url.Values{"active": {"0"}}, acme)
	if q(`SELECT count(*) FROM alerts WHERE id = $1 AND NOT active`, alert) != 1 {
		t.Error("not deactivated")
	}
	if _, body = h.get("/alerts", acme); !strings.Contains(body, "Deactivated") {
		t.Error("list doesn't show it's deactivated")
	}
	h.postForm(page+"/active", url.Values{"active": {"1"}}, acme)
	if q(`SELECT count(*) FROM alerts WHERE id = $1 AND active AND last_event_id IS NULL`, alert) != 1 {
		t.Error("not reactivated afresh")
	}

	// Another account can't see or touch it.
	for _, p := range []string{page} {
		if resp, _ := h.get(p, globex); resp.StatusCode != http.StatusNotFound {
			t.Errorf("Globex GET %s: %d", p, resp.StatusCode)
		}
	}
	for _, p := range []string{page, page + "/test", page + "/active", page + "/delete"} {
		if resp, _ := h.postForm(p, edit, globex); resp.StatusCode != http.StatusNotFound {
			t.Errorf("Globex POST %s: %d", p, resp.StatusCode)
		}
	}
	if _, body = h.get("/alerts", globex); strings.Contains(body, "Numbers") {
		t.Error("Globex sees Acme's alert")
	}

	resp, body = h.postForm(page+"/delete", nil, acme)
	wantRedirect(t, resp, body, "/alerts")
	if q(`SELECT count(*) FROM alerts WHERE id = $1`, alert) != 0 || q(`SELECT count(*) FROM saved_searches WHERE id = $1`, search) != 1 {
		t.Error("delete removed the wrong things")
	}
}

func TestIntakeRetentionAndStatus(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	ctx := context.Background()
	// 12 months isn't in the harness's list [1, 3, 6].
	in := q(`INSERT INTO intakes (account_id, name, protocol, port, keep_months) SELECT id, 'old', 'udp', 15514, 12 FROM accounts WHERE name = 'Acme' RETURNING id`)
	page := "/settings/intakes/" + id(in)

	_, body := h.get(page, acme)
	for _, want := range []string{`<option value="1">1 month</option>`, `<option value="6">6 months</option>`,
		`<option value="12" selected>12 months (no longer offered)</option>`,
		"No logs stored at 12 months yet.", "Logs arriving this month are deleted on",
		"Not listening yet: the receiver hasn&#39;t reported on this intake."} {
		if !strings.Contains(body, want) {
			t.Errorf("intake page lacks %q", want)
		}
	}
	if _, body := h.get("/settings/intakes", acme); !strings.Contains(body, "Keeps logs 12 months <span class=\"text-body-secondary\">(no longer offered") {
		t.Error("list doesn't mark the unlisted length")
	}

	// Saving without changing it keeps it; another unlisted length is refused.
	resp, body := h.postForm(page, url.Values{"name": {"renamed"}, "auto_add": {"1"}, "keep_months": {"12"}}, acme)
	wantRedirect(t, resp, body, "/settings/intakes")
	if q(`SELECT keep_months FROM intakes WHERE id = $1 AND name = 'renamed'`, in) != 12 {
		t.Error("unchanged unlisted length not kept")
	}
	if resp, body := h.postForm(page, url.Values{"name": {"x"}, "keep_months": {"5"}}, acme); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "Choose how long to keep logs from the list.") {
		t.Errorf("unlisted length accepted: %d", resp.StatusCode)
	}
	if resp, body := h.postForm("/settings/intakes", url.Values{"name": {"x"}, "protocol": {"udp"}, "keep_months": {"12"}}, acme); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "from the list") {
		t.Errorf("new intake with an unlisted length: %d", resp.StatusCode)
	}
	// Switching to a listed one drops the "no longer offered" choice.
	resp, body = h.postForm(page, url.Values{"name": {"renamed"}, "keep_months": {"3"}}, acme)
	wantRedirect(t, resp, body, "/settings/intakes")
	if _, body := h.get(page, acme); strings.Contains(body, "no longer offered") || !strings.Contains(body, `<option value="3" selected>`) {
		t.Error("listed length not shown as chosen")
	}
	// A new intake defaults to the longest listed length.
	if _, body := h.get("/settings/intakes/new", acme); !strings.Contains(body, `<option value="6" selected>6 months</option>`) {
		t.Error("new intake doesn't default to the longest length")
	}

	// Stored logs: the oldest month at this length, for this account only.
	at := time.Now().UTC().AddDate(0, -1, 0)
	q(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header,
	   facility, severity, syslog_version, message)
	   SELECT $1, 3, account_id, id, 1, '10.0.0.1', '', 1, 6, 0, 'x' FROM intakes WHERE id = $2 RETURNING 1`, at, in)
	month := partitions.MonthStart(at)
	_, body = h.get(page, acme)
	if want := "Oldest logs kept: " + month.Format("January 2006") + ", deleted on " + partitions.ExpiresAt(month, 3).Format("Jan 2, 2006"); !strings.Contains(body, want) {
		t.Errorf("intake page lacks %q", want)
	}

	// Status, as the receiver reports it.
	st := intakes.NewStore(testdb.Pool(t))
	st.ReportStatus(ctx, []intakes.Status{{IntakeID: in, Listening: true}})
	if _, body := h.get(page, acme); !strings.Contains(body, "bi-check-circle-fill\"></i> Listening") {
		t.Error("listening not shown")
	}
	st.ReportStatus(ctx, []intakes.Status{{IntakeID: in, Error: "listen udp 0.0.0.0:15514: bind: address already in use"}})
	if _, body := h.get("/settings/intakes", acme); !strings.Contains(body, "Not listening: listen udp 0.0.0.0:15514: bind: address already in use") {
		t.Error("listen error not shown")
	}
	q(`UPDATE intake_status SET listening = true, reported_at = now() - interval '20 minutes' WHERE intake_id = $1 RETURNING 1`, in)
	if _, body := h.get(page, acme); !strings.Contains(body, "Not listening: the receiver last reported") {
		t.Error("stale report not shown")
	}
	// Another account sees neither the intake nor its status.
	if resp, _ := h.get(page, globex); resp.StatusCode != http.StatusNotFound {
		t.Errorf("other account: %d", resp.StatusCode)
	}
	if m, _ := st.Statuses(ctx, q(`SELECT id FROM accounts WHERE name = 'Globex'`)); len(m) != 0 {
		t.Errorf("other account's statuses: %v", m)
	}
}

func TestDeleteSystemPages(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	web := q(`SELECT s.id FROM systems s JOIN accounts a ON a.id = s.account_id WHERE a.name = 'Acme' AND s.name = 'web-01'`)
	db := q(`SELECT s.id FROM systems s JOIN accounts a ON a.id = s.account_id WHERE a.name = 'Acme' AND s.name = 'db-01'`)
	gx := q(`SELECT id FROM systems WHERE name = 'gx-01'`)
	page := "/systems/" + id(web)

	// Login required; other accounts get "not found".
	if resp, _ := h.get(page+"/delete", ""); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("logged out: %d", resp.StatusCode)
	}
	for _, p := range []string{"/delete", "/delete-logs"} {
		if resp, _ := h.get(page+p, globex); resp.StatusCode != http.StatusNotFound {
			t.Errorf("other account GET %s: %d", p, resp.StatusCode)
		}
		if resp, _ := h.postForm(page+p, url.Values{"confirm": {"web-01"}}, globex); resp.StatusCode != http.StatusNotFound {
			t.Errorf("other account POST %s: %d", p, resp.StatusCode)
		}
		if resp, _ := h.postForm("/systems/"+id(gx)+p, url.Values{"confirm": {"gx-01"}}, acme); resp.StatusCode != http.StatusNotFound {
			t.Errorf("another account's system via %s: %d", p, resp.StatusCode)
		}
	}
	if q(`SELECT count(*) FROM deletions`) != 0 || q(`SELECT count(*) FROM systems WHERE id = $1`, gx) != 1 {
		t.Fatal("a refused request did something")
	}

	// The system page offers both.
	_, body := h.get(page, acme)
	if !strings.Contains(body, `href="`+page+`/delete-logs">Delete System Logs</a>`) || !strings.Contains(body, `href="`+page+`/delete">Delete System</a>`) {
		t.Error("system page lacks the delete buttons")
	}

	// Delete System Logs: confirm page with the count, then progress.
	_, body = h.get(page+"/delete-logs", acme)
	if !strings.Contains(body, "all <b>76</b> stored logs") || !strings.Contains(body, "The system stays") || strings.Contains(body, `name="confirm"`) {
		t.Errorf("delete-logs confirmation wrong")
	}
	resp, body := h.postForm(page+"/delete-logs", url.Values{"estimate": {"76"}}, acme)
	wantRedirect(t, resp, body, page)
	if q(`SELECT count(*) FROM deletions WHERE system_id = $1 AND NOT remove_system AND estimated = 76 AND requested_by = 'admin@acme.com'`, web) != 1 {
		t.Error("delete-logs request not recorded")
	}
	_, body = h.get(page, acme)
	if !strings.Contains(body, "Deleting this system's logs: 0 of about 76 deleted so far.") || !strings.Contains(body, `<meta http-equiv="refresh" content="5">`) {
		t.Error("progress not shown")
	}
	if q(`SELECT count(*) FROM systems WHERE id = $1`, web) != 1 {
		t.Error("Delete System Logs removed the system")
	}

	// Delete System needs the name typed.
	_, body = h.get("/systems/"+id(db)+"/delete", acme)
	if !strings.Contains(body, "all <b>75</b> of its stored logs") || !strings.Contains(body, `name="confirm"`) {
		t.Error("delete confirmation wrong")
	}
	resp, body = h.postForm("/systems/"+id(db)+"/delete", url.Values{"confirm": {"db-02"}}, acme)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "Type the system&#39;s name, db-01, to confirm.") {
		t.Errorf("wrong name: %d", resp.StatusCode)
	}
	if q(`SELECT count(*) FROM systems WHERE id = $1`, db) != 1 {
		t.Fatal("removed despite the wrong name")
	}
	resp, body = h.postForm("/systems/"+id(db)+"/delete", url.Values{"confirm": {" DB-01 "}, "estimate": {"75"}}, acme)
	wantRedirect(t, resp, body, "/")
	if q(`SELECT count(*) FROM systems WHERE id = $1`, db) != 0 || q(`SELECT count(*) FROM deletions WHERE system_id = $1 AND remove_system`, db) != 1 {
		t.Error("system not removed or request not recorded")
	}
	if resp, _ := h.get("/systems/"+id(db), acme); resp.StatusCode != http.StatusNotFound {
		t.Errorf("removed system's page: %d", resp.StatusCode)
	}
	_, body = h.get("/", acme)
	if !strings.Contains(body, "Deleting the logs of removed system <b>db-01</b>: 0 of about 75 so far.") {
		t.Error("dashboard doesn't show the removal under way")
	}
	if _, body := h.get("/", globex); strings.Contains(body, "db-01") {
		t.Error("another account sees the removal")
	}
}

func TestUsagePage(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	if resp, _ := h.get("/settings/usage", ""); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("logged out: %d", resp.StatusCode)
	}
	_, body := h.get("/settings/usage", acme)
	if !strings.Contains(body, "No logs in the last 30 days.") || !strings.Contains(body, `href="/settings/usage">Usage</a>`) {
		t.Error("empty usage page wrong")
	}

	web := q(`SELECT id FROM systems WHERE name = 'web-01'`)
	db := q(`SELECT id FROM systems WHERE name = 'db-01'`)
	q(`INSERT INTO usage_hourly (account_id, system_id, hour, events, bytes)
	   SELECT a.id, v.sys, date_trunc('hour', now()) - v.ago, v.events, v.bytes
	     FROM accounts a, (VALUES ($1::bigint, interval '1 hour', 1200, 3145728),
	                              ($2::bigint, interval '2 days', 300, 1048576),
	                              (999, interval '3 days', 10, 2048)) AS v(sys, ago, events, bytes)
	    WHERE a.name = 'Acme' RETURNING 1`, web, db)
	q(`INSERT INTO usage_hourly (account_id, system_id, hour, events, bytes)
	   SELECT a.id, s.id, date_trunc('hour', now()), 77777, 77777777 FROM accounts a JOIN systems s ON s.account_id = a.id
	    WHERE a.name = 'Globex' RETURNING 1`)

	_, body = h.get("/settings/usage", acme)
	for _, want := range []string{
		`<div class="usage-num">4.0 MiB</div><div class="usage-what">logged in the last 30 days</div>`,
		`<div class="usage-num">1,510</div>`,
		`<a href="/logs?system=web-01">web-01</a>`, "<td class=\"num\">3.0 MiB</td>", "<span>75.0%</span>",
		"a deleted system", "<rect class=\"today\"", "<title>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("usage page lacks %q", want)
		}
	}
	if strings.Index(body, ">web-01<") > strings.Index(body, ">db-01<") {
		t.Error("systems not largest first")
	}
	if strings.Contains(body, "77,777") || strings.Contains(body, "gx-01") {
		t.Error("another account's usage shown")
	}
	if _, body = h.get("/settings/usage", globex); !strings.Contains(body, "77,777") || strings.Contains(body, "web-01") {
		t.Error("Globex sees the wrong usage")
	}
}

func TestLogBackupsPage(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	if resp, _ := h.get("/settings/backups", ""); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("logged out: %d", resp.StatusCode)
	}
	_, body := h.get("/settings/backups", acme)
	if !strings.Contains(body, "Set up log backups") || !strings.Contains(body, "Turn On Log Backups") || !strings.Contains(body, `href="/settings/backups">Log Backups</a>`) {
		t.Fatal("empty page wrong")
	}

	// A fake bucket: accepts signed writes with key "good".
	var mu sync.Mutex
	var written []string
	bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=good/") {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			return
		}
		mu.Lock()
		written = append(written, r.Method+" "+r.URL.Path)
		mu.Unlock()
		io.Copy(io.Discard, r.Body)
		w.Header().Set("ETag", `"e"`)
	}))
	defer bucket.Close()

	form := url.Values{"endpoint": {bucket.URL}, "region": {"auto"}, "bucket": {"acme-logs"}, "access_key_id": {"good"},
		"secret_access_key": {"TOPSECRET"}, "prefix": {"cairn/logs"}}
	with := func(k, v string) url.Values {
		f := url.Values{}
		for kk, vv := range form {
			f[kk] = vv
		}
		f.Set(k, v)
		return f
	}

	withTest := func(key string) url.Values {
		f := with("action", "test")
		f.Set("access_key_id", key)
		return f
	}

	// Mistakes are shown with the form kept.
	resp, body := h.postForm("/settings/backups", with("endpoint", "acme.example.com"), acme)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "should be a URL") || !strings.Contains(body, `value="acme-logs"`) {
		t.Errorf("bad endpoint: %d", resp.StatusCode)
	}
	if _, body = h.postForm("/settings/backups", with("secret_access_key", ""), acme); !strings.Contains(body, "Enter the secret access key.") {
		t.Error("first save without a secret accepted")
	}

	// Test Connection writes the test file, without saving.
	_, body = h.postForm("/settings/backups", with("action", "test"), acme)
	if !strings.Contains(body, "Connected: wrote <code>cairn/logs/cairn-connection-test.txt</code>") || len(written) != 1 ||
		written[0] != "PUT /acme-logs/cairn/logs/cairn-connection-test.txt" {
		t.Errorf("test connection: %v", written)
	}
	if q(`SELECT count(*) FROM log_backup_configs`) != 0 {
		t.Error("testing saved the settings")
	}
	if _, body = h.postForm("/settings/backups", withTest("bad"), acme); !strings.Contains(body, "Couldn't write to the bucket: Access Denied") {
		t.Error("failed test not shown")
	}

	// Save.
	resp, _ = h.postForm("/settings/backups", with("action", "save"), acme)
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "Log+backups+saved") {
		t.Fatalf("save: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body = h.get("/settings/backups", acme)
	for _, want := range []string{"Backing up to <code>acme-logs/cairn/logs/</code>", "Saved; leave blank to keep it", "Nothing uploaded yet", "Pause", "Turn Off"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, "TOPSECRET") {
		t.Error("secret shown on the page")
	}
	if _, body = h.get("/settings/backups", globex); !strings.Contains(body, "Set up log backups") || strings.Contains(body, "acme-logs") {
		t.Error("Globex sees Acme's backups")
	}
	// Saving again with the secret left blank keeps it.
	h.postForm("/settings/backups", with("secret_access_key", ""), acme)
	if q(`SELECT count(*) FROM log_backup_configs WHERE secret_access_key = 'TOPSECRET'`) != 1 {
		t.Error("blank secret replaced the saved one")
	}

	// A wrongly pasted key ID is caught before contacting the bucket, also
	// when it's the saved secret and the secret is left blank.
	before := len(written)
	if resp, body = h.postForm("/settings/backups", withTest("ab/cd+ef="), acme); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "The access key ID can only contain") {
		t.Errorf("malformed key ID: %d", resp.StatusCode)
	}
	same := with("secret_access_key", "")
	same.Set("access_key_id", "TOPSECRET")
	if resp, body = h.postForm("/settings/backups", same, acme); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "are the same") {
		t.Errorf("key ID same as the saved secret: %d", resp.StatusCode)
	}
	if len(written) != before || q(`SELECT count(*) FROM log_backup_configs WHERE access_key_id = 'good'`) != 1 {
		t.Error("a rejected key was used or saved")
	}

	// Earlier stored logs can be backed up too: the seed's oldest is 3 hours
	// ago, so add one from 5 days ago.
	q(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header, facility, severity, syslog_version, message)
	   SELECT date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' - interval '5 days' + interval '1 hour', 3, s.account_id, 0, s.id, '10.0.0.7', '', 1, 6, 0, 'old'
	     FROM systems s WHERE s.name = 'web-01' RETURNING 1`)
	if _, body = h.get("/settings/backups", acme); !strings.Contains(body, "Back up 5 earlier days") {
		t.Error("no backfill offered")
	}
	h.postForm("/settings/backups/backfill", nil, acme)
	if _, body = h.get("/settings/backups", acme); strings.Contains(body, "Back up 5 earlier days") || !strings.Contains(body, "waiting to upload") {
		t.Error("backfill not applied")
	}

	// Uploads and failures are listed.
	q(`INSERT INTO log_backup_days (account_id, day, object, events, bytes, uploaded_at)
	   SELECT account_id, first_day, 'cairn/logs/x.log.gz', 1234, 2048, now() FROM log_backup_configs RETURNING 1`)
	q(`INSERT INTO log_backup_days (account_id, day, events, bytes, uploaded_at)
	   SELECT account_id, first_day + 1, 0, 0, now() FROM log_backup_configs RETURNING 1`)
	q(`INSERT INTO log_backup_days (account_id, day, attempts, attempted_at, error)
	   SELECT account_id, first_day + 2, 3, now(), 'The specified bucket does not exist' FROM log_backup_configs RETURNING 1`)
	_, body = h.get("/settings/backups", acme)
	for _, want := range []string{"<code>cairn/logs/x.log.gz</code>", "1,234", "2.0 KiB", "No logs that day",
		"failed at", "(3 tries): The specified bucket does not exist", "Not uploaded yet: The specified bucket does not exist"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}

	// Pause, resume, turn off.
	h.postForm("/settings/backups/pause", nil, acme)
	if _, body = h.get("/settings/backups", acme); !strings.Contains(body, "Paused: nothing is being uploaded") || !strings.Contains(body, "Resume") {
		t.Error("not paused")
	}
	h.postForm("/settings/backups/resume", nil, acme)
	if q(`SELECT count(*) FROM log_backup_configs WHERE active`) != 1 {
		t.Error("not resumed")
	}
	// Another account's buttons don't touch Acme's.
	h.postForm("/settings/backups/remove", nil, globex)
	if q(`SELECT count(*) FROM log_backup_configs`) != 1 {
		t.Error("Globex removed Acme's backups")
	}
	resp, _ = h.postForm("/settings/backups/remove", nil, acme)
	if resp.StatusCode != http.StatusSeeOther || q(`SELECT count(*) FROM log_backup_configs`) != 0 || q(`SELECT count(*) FROM log_backup_days`) != 0 {
		t.Error("not turned off")
	}
}
