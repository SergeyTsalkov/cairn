package webapp

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestLogFilters(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	const page = "/settings/filters"
	intake := func(account, name string, port int) int64 {
		return q(`INSERT INTO intakes (account_id, name, protocol, port, keep_months)
			SELECT id, $2, 'udp', $3, 3 FROM accounts WHERE name = $1 RETURNING id`, account, name, port)
	}
	core, nodes, gx := intake("Acme", "Core", 15514), intake("Acme", "Nodes", 15515), intake("Globex", "Secret feed", 15516)

	// Bad filters are pointed out by row, and nothing is saved.
	for pattern, want := range map[string]string{
		"(unclosed": "Filter 2: not a valid regular expression",
		".*":        "Filter 2: this matches every message",
	} {
		resp, body := h.postForm(page, url.Values{"rows": {"4"},
			"pattern1": {"noise"}, "kind1": {"wildcard"}, "active1": {"1"}, "all1": {"1"},
			"pattern3": {pattern}, "kind3": {"regex"}, "active3": {"1"}, "intake3": {id(nodes)}}, acme)
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, want) ||
			!strings.Contains(body, `value="`+pattern+`"`) || !strings.Contains(body, ">Nodes</summary>") {
			t.Errorf("%s: %d\n%s", pattern, resp.StatusCode, body)
		}
	}
	if n := q(`SELECT count(*) FROM log_filters`); n != 0 {
		t.Errorf("%d filters saved along with a bad one", n)
	}

	// Saved as entered: all intakes, chosen ones (only the account's own),
	// and gaps left by removed rows don't matter.
	resp, body := h.postForm(page, url.Values{"rows": {"6"},
		"pattern0": {"cron*session"}, "kind0": {"wildcard"}, "active0": {"1"}, "all0": {"1"}, "description0": {"chatter"},
		"pattern2": {`^\S+ CRON`}, "kind2": {"regex"}, "intake2": {id(nodes), id(gx)},
		"pattern3": {""}, "active3": {"1"}, "all3": {"1"},
		"pattern5": {"debug"}, "kind5": {"wildcard"}, "active5": {"1"}, "intake5": {id(core), id(nodes)}}, acme)
	wantRedirect(t, resp, body, page)
	if q(`SELECT count(*) FROM log_filters`) != 3 ||
		q(`SELECT count(*) FROM log_filters WHERE pattern = 'cron*session' AND all_intakes AND active AND NOT is_regex`) != 1 ||
		q(`SELECT count(*) FROM log_filters WHERE pattern = '^\S+ CRON' AND NOT all_intakes AND NOT active AND is_regex`) != 1 {
		t.Error("filters not saved as entered")
	}
	if q(`SELECT count(*) FROM log_filter_intakes WHERE intake_id = $1`, gx) != 0 || q(`SELECT count(*) FROM log_filter_intakes`) != 3 {
		t.Error("wrong intakes saved")
	}
	_, body = h.get(page, acme)
	for _, want := range []string{`type="hidden" name="description0" value="chatter"`, ">All intakes</summary>", ">Nodes</summary>", ">Core, Nodes</summary>"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Contains(body, "Secret feed") {
		t.Error("Acme's page offers Globex's intake")
	}

	// The intake list counts the active filters that apply to each.
	if _, body = h.get("/settings/intakes", acme); strings.Count(body, "2 log filters</a> active") != 2 {
		t.Error("intake list counts the wrong filters")
	}

	// Another account sees none of it, and saving its own changes nothing here.
	if _, body = h.get(page, globex); strings.Contains(body, "chatter") || strings.Contains(body, "Core") {
		t.Error("Globex sees Acme's filters or intakes")
	}
	if _, body = h.get("/settings/intakes", globex); strings.Contains(body, "log filter") && strings.Contains(body, "</a> active") {
		t.Error("Acme's filter for all intakes applies to Globex's")
	}
	resp, body = h.postForm(page, url.Values{"rows": {"0"}}, globex)
	wantRedirect(t, resp, body, page)
	if q(`SELECT count(*) FROM log_filters`) != 3 {
		t.Error("Globex's save changed Acme's filters")
	}

	// A form without its row count isn't taken as "no filters".
	if resp, _ := h.postForm(page, url.Values{}, acme); resp.StatusCode != http.StatusBadRequest || q(`SELECT count(*) FROM log_filters`) != 3 {
		t.Errorf("no row count: %d", resp.StatusCode)
	}
}
