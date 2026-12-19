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

func TestFilterTest(t *testing.T) {
	h, acme, globex, q := pagesSetup(t)
	const page = "/settings/filters/test"
	core := q(`INSERT INTO intakes (account_id, name, protocol, port, keep_months)
		SELECT id, 'Core', 'udp', 15514, 3 FROM accounts WHERE name = 'Acme' RETURNING id`)
	gx := q(`INSERT INTO intakes (account_id, name, protocol, port, keep_months)
		SELECT id, 'Feed', 'udp', 15515, 3 FROM accounts WHERE name = 'Globex' RETURNING id`)
	q(`UPDATE syslog_events SET intake_id = $1 WHERE message IN ('message number 003', 'message number 004')`, core)
	q(`UPDATE syslog_events SET intake_id = $1 WHERE message = 'GLOBEX SECRET'`, gx)
	q(`UPDATE syslog_events SET received_at = now() - interval '25 hours' WHERE message = 'message number 149'`)

	// Row 3 is tested; the others don't matter. Acme has 151 messages, one
	// of them too old.
	test := func(cookie, pattern, kind string, more url.Values) string {
		t.Helper()
		form := url.Values{"rows": {"5"}, "test": {"3"}, "part": {"1"}, "pattern0": {"(bad"}, "kind0": {"regex"},
			"pattern3": {pattern}, "kind3": {kind}}
		for k, v := range more {
			form[k] = v
		}
		resp, body := h.postForm(page, form, cookie)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", pattern, resp.StatusCode, body)
		}
		return strings.Join(strings.Fields(body), " ")
	}
	all := url.Values{"all3": {"1"}}
	for _, c := range []struct {
		pattern, kind string
		more          url.Values
		want          string
	}{
		{"WEB-01*number 00?", "wildcard", all, "Would have dropped <b>5</b> of the 150 messages stored in the last 24 hours."},
		{`^db-01 app: .* 00\d$`, "regex", all, "Would have dropped <b>5</b> of the 150 messages"},
		{"number", "wildcard", all, "Would have dropped <b>149</b> of the 150"},
		{"number", "wildcard", all, "The newest 20 are shown."},
		{"nothing like it", "wildcard", all, "Matches <b>none</b> of the 150 messages"},
		{"number 14", "wildcard", url.Values{"intake3": {id(core)}}, "Matches <b>none</b> of the 2 messages"},
		{"number 003", "wildcard", url.Values{"intake3": {id(core)}}, "Would have dropped <b>1</b> of the 2 messages"},
		{"secret", "wildcard", all, "Matches <b>none</b>"},
		{"secret", "wildcard", url.Values{"intake3": {id(gx)}}, "There are no messages to test against"},
		{"<script>", "wildcard", all, "web-01 &lt;script&gt;alert(1)&lt;/script&gt;"},
		{"number", "wildcard", nil, "apply to any intake"},
		{"*", "wildcard", all, "this matches every message"},
		{"(x", "regex", all, "not a valid regular expression"},
		{" ", "wildcard", all, "Enter a filter to test."},
	} {
		if body := test(acme, c.pattern, c.kind, c.more); !strings.Contains(body, c.want) || strings.Contains(body, "GLOBEX") {
			t.Errorf("%q %v: want %q in\n%s", c.pattern, c.more, c.want, body)
		}
	}
	if body := test(globex, "number", "wildcard", url.Values{"intake3": {id(core)}}); !strings.Contains(body, "no messages to test against") {
		t.Errorf("Globex can test against Acme's messages:\n%s", body)
	}

	// Without the script, the form comes back as it was, with the result.
	body := test(acme, "number 003", "wildcard", url.Values{"part": nil, "all3": {"1"}})
	for _, want := range []string{"Would have dropped <b>1</b>", `value="(bad"`, `value="number 003"`, `action="/settings/filters"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if q(`SELECT count(*) FROM log_filters`) != 0 {
		t.Error("testing saved the filters")
	}
	if resp, _ := h.postForm(page, url.Values{"rows": {"1"}}, acme); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("no row to test: %d", resp.StatusCode)
	}

	// Out of time: it reports on the newest messages, which were read.
	old := testTime
	testTime = 0
	defer func() { testTime = old }()
	q(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip, raw_header, facility, severity, syslog_version, message)
		SELECT now() - n * interval '1 second', 3, account_id, 0, id, '10.0.0.7', '', 1, 6, 0, 'bulk' FROM systems, generate_series(1, 1500) n WHERE name = 'web-01'`)
	if body := test(acme, "bulk", "wildcard", all); !strings.Contains(body, "of the newest 1,000 messages, back to ") {
		t.Errorf("out of time:\n%s", body)
	}
}
