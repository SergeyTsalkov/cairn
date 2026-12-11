package alerts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// rawHook records requests as they arrive.
type rawHook struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []rawReq
}

type rawReq struct {
	contentType, auth, ua, body string
}

func newRawHook(t *testing.T) *rawHook {
	h := &rawHook{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.reqs = append(h.reqs, rawReq{r.Header.Get("Content-Type"), r.Header.Get("Authorization"), r.Header.Get("User-Agent"), string(b)})
		h.mu.Unlock()
		io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *rawHook) take() []rawReq {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.reqs
	h.reqs = nil
	return r
}

func TestFillEscaping(t *testing.T) {
	vals := map[string]string{"message": "say \"hi\" & <b>\nbye\\", "count": "3"}
	if got := fill(`{"text": "Login: {{message}} ({{ count }})"}`, vals, FormatJSON); got != `{"text": "Login: say \"hi\" & <b>\nbye\\ (3)"}` {
		t.Errorf("json: %s", got)
	}
	var v map[string]string
	if err := json.Unmarshal([]byte(fill(`{"text": "{{message}}"}`, vals, FormatJSON)), &v); err != nil || v["text"] != vals["message"] {
		t.Errorf("json round trip: %v %q", err, v["text"])
	}
	if got := fill(`chat=42&text=Login: {{message}}`, vals, FormatForm); got != "chat=42&text=Login: "+url.QueryEscape(vals["message"]) {
		t.Errorf("form: %s", got)
	}
	if q, _ := url.ParseQuery(fill(`text={{message}}`, vals, FormatForm)); q.Get("text") != vals["message"] {
		t.Errorf("form round trip: %q", q.Get("text"))
	}
	if got := fill(`HEY GUYS! {{message}}`, vals, FormatText); got != "HEY GUYS! "+vals["message"] {
		t.Errorf("text: %s", got)
	}
}

func TestCheckBodyAndHeaders(t *testing.T) {
	for _, ok := range []string{"", `{"text": "{{message}} in {{ group }}"}`, `{"n": 1, "text": "{{messages}}"}`} {
		if err := checkBody(ok, FormatJSON); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for body, want := range map[string]string{
		`{"text": "{{mesage}}"}`: "Unknown placeholder {{mesage}}",
		`{"text": "{{ a b }}"}`:  "Unknown placeholder {{ a b }}",
		`{"text": {{message}}}`:  "isn't valid JSON",
		`{"text": "{{message}}"`: "isn't valid JSON",
	} {
		if err := checkBody(body, FormatJSON); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", body, err, want)
		}
	}
	if err := checkBody(`not json {{message}}`, FormatText); err != nil {
		t.Errorf("text body checked as JSON: %v", err)
	}
	h, err := parseHeaders("Authorization: Bearer abc:def\n\n X-Api-Key :  k1 \r")
	if err != nil || len(h) != 2 || h[0] != [2]string{"Authorization", "Bearer abc:def"} || h[1] != [2]string{"X-Api-Key", "k1"} {
		t.Errorf("headers: %v %v", h, err)
	}
	for _, bad := range []string{"no colon", "Bad Name: x", "Host: evil", "content-length: 5", ": x"} {
		if _, err := parseHeaders(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCustomRequests(t *testing.T) {
	f := setup(t)
	h := newRawHook(t)
	ctx := context.Background()
	id, err := f.store.Create(ctx, f.acct, Settings{SearchID: f.search("SSH logins", "program:sshd Accepted", 0),
		EveryMinutes: 1, Trigger: AtLeast, Threshold: 1, Timezone: "UTC", URL: h.URL,
		Body:       "{\"channel\": \"ops\", \"text\": \"HEY GUYS! New SSH login on {{system}}: {{message}}\"}",
		BodyFormat: FormatJSON, Headers: "Authorization: Bearer s3cret\nUser-Agent: my-bot", PerMatch: true})
	if err != nil {
		t.Fatal(err)
	}
	f.run()

	// Per match: one post each, oldest first, with the headers.
	f.event("web-01", "sshd", `Accepted publickey for "alice"`)
	f.event("db-01", "sshd", "Accepted password for bob")
	f.due(id)
	f.run()
	reqs := h.take()
	if len(reqs) != 2 {
		t.Fatalf("want 2 posts, got %d: %+v", len(reqs), reqs)
	}
	var first map[string]string
	if err := json.Unmarshal([]byte(reqs[0].body), &first); err != nil || first["text"] != `HEY GUYS! New SSH login on web-01: Accepted publickey for "alice"` || first["channel"] != "ops" {
		t.Errorf("first post: %v %+v", err, reqs[0])
	}
	if !strings.Contains(reqs[1].body, "on db-01: Accepted password for bob") {
		t.Errorf("second post: %s", reqs[1].body)
	}
	if reqs[0].contentType != "application/json" || reqs[0].auth != "Bearer s3cret" || reqs[0].ua != "my-bot" {
		t.Errorf("headers: %+v", reqs[0])
	}

	// More than 10: ten posts, then one standing in for the rest.
	for i := 0; i < 13; i++ {
		f.event("web-01", "sshd", "Accepted publickey for user"+string(rune('a'+i)))
	}
	f.due(id)
	f.run()
	reqs = h.take()
	if len(reqs) != 11 || !strings.Contains(reqs[0].body, "userd") || !strings.Contains(reqs[9].body, "userm") ||
		!strings.Contains(reqs[10].body, "on : …and 3 more matches") {
		t.Errorf("per-match overflow: %d posts; first %s; last %s", len(reqs), reqs[0].body, reqs[len(reqs)-1].body)
	}

	// Once per check, as form fields, with all matches as lines.
	a := f.get(id)
	set := a.Settings
	set.PerMatch, set.BodyFormat, set.Headers = false, FormatForm, ""
	set.Body = "chat_id=42&text={{text}}%0A{{messages}}&n={{count}}&newest={{message}}"
	if err := f.store.Update(ctx, f.acct, id, set); err != nil {
		t.Fatal(err)
	}
	f.event("web-01", "sshd", "Accepted publickey for carol & dave")
	f.event("web-01", "sshd", "Accepted publickey for erin")
	f.due(id)
	f.run()
	reqs = h.take()
	if len(reqs) != 1 || reqs[0].contentType != "application/x-www-form-urlencoded" {
		t.Fatalf("form post: %+v", reqs)
	}
	q, err := url.ParseQuery(reqs[0].body)
	if err != nil || q.Get("chat_id") != "42" || q.Get("n") != "2" || q.Get("newest") != "Accepted publickey for erin" ||
		!strings.HasPrefix(q.Get("text"), "SSH logins in All Systems: 2 new matches since ") ||
		!strings.Contains(q.Get("text"), "web-01 sshd: Accepted publickey for carol & dave\n") {
		t.Errorf("form fields: %v %v", q, err)
	}

	// Plain text, and Send Test shows exactly what went.
	set.BodyFormat, set.Body = FormatText, "HEY GUYS! {{count}} logins. Newest: {{message}}"
	if err := f.store.Update(ctx, f.acct, id, set); err != nil {
		t.Fatal(err)
	}
	res, err := f.runner.Test(ctx, f.get(id))
	if err != nil || res.Err != "" || res.ContentType != "text/plain; charset=utf-8" || res.Response != `{"ok":true}` ||
		!strings.HasPrefix(res.Request, "HEY GUYS! 17 logins. Newest: Accepted publickey for erin") {
		t.Errorf("test result: %+v %v", res, err)
	}
	if reqs := h.take(); len(reqs) != 1 || reqs[0].body != res.Request {
		t.Errorf("test sent something else: %+v", reqs)
	}

	// Saving catches mistakes.
	for name, mod := range map[string]func(*Settings){
		"typo":       func(s *Settings) { s.Body = "{{mesage}}" },
		"bad json":   func(s *Settings) { s.BodyFormat, s.Body = FormatJSON, `{"text": {{message}}}` },
		"bad format": func(s *Settings) { s.BodyFormat = "xml" },
		"bad header": func(s *Settings) { s.Headers = "Host: example.com" },
	} {
		bad := set
		mod(&bad)
		if _, isInvalid := f.store.Update(ctx, f.acct, id, bad).(*InvalidError); !isInvalid {
			t.Errorf("%s accepted", name)
		}
	}
}
