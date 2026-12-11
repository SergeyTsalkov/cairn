package webapp

import (
	"bufio"
	"context"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/logwatcher/logserver/internal/testdb"
)

// liveServer serves the harness's app on a real socket: streams need one.
func liveServer(t *testing.T, h *harness) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go h.app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	t.Cleanup(func() {
		h.stop() // end live streams first, or shutdown waits for them
		h.app.Shutdown()
	})
	return "http://" + ln.Addr().String()
}

// sseStream reads Server-Sent Events from a live view.
type sseStream struct {
	resp *http.Response
	msgs chan sseMsg
}

type sseMsg struct{ event, id, data string }

func openLive(t *testing.T, base, path, cookie, lastID string) *sseStream {
	req, _ := http.NewRequest("GET", base+path, nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	s := &sseStream{resp: resp, msgs: make(chan sseMsg, 100)}
	go func() {
		defer close(s.msgs)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var m sseMsg
		var data []string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if m.event != "" {
					m.data = strings.Join(data, "\n")
					s.msgs <- m
				}
				m, data = sseMsg{}, nil
			case strings.HasPrefix(line, "event: "):
				m.event = line[7:]
			case strings.HasPrefix(line, "id: "):
				m.id = line[4:]
			case strings.HasPrefix(line, "data: "):
				data = append(data, line[6:])
			}
		}
	}()
	return s
}

// next waits for the next events message; ok is false on timeout or close.
func (s *sseStream) next(wait time.Duration) (sseMsg, bool) {
	select {
	case m, ok := <-s.msgs:
		return m, ok
	case <-time.After(wait):
		return sseMsg{}, false
	}
}

type liveDB struct {
	t    *testing.T
	exec func(sql string, args ...any)
}

// addEvent stores an event for a system and notifies, as the receiver does.
func (d liveDB) addEvent(system, msg string) {
	d.exec(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip,
		raw_header, facility, severity, syslog_version, app_name, message)
		SELECT now(), 3, s.account_id, 0, s.id, '10.0.0.7', '', 1, 6, 0, 'app', $2 FROM systems s WHERE s.name = $1`, system, msg)
	d.exec(`SELECT pg_notify('syslog_events', string_agg(account_id::text, ',')) FROM systems WHERE name = $1`, system)
}

func liveSetup(t *testing.T) (*harness, string, string, liveDB) {
	// Without a notification, views would only notice new events after this;
	// the tests expect them sooner, so they show the notifications work.
	old := liveFallback
	liveFallback = time.Minute
	t.Cleanup(func() { liveFallback = old })

	listening := make(chan struct{}, 1)
	oldHook := hubListening
	hubListening = func() {
		select {
		case listening <- struct{}{}:
		default:
		}
	}
	t.Cleanup(func() { hubListening = oldHook })

	h := setup(t)
	select {
	case <-listening:
	case <-time.After(5 * time.Second):
		t.Fatal("the hub never started listening")
	}
	seedEvents(t, h)
	pool := testdb.Pool(t)
	d := liveDB{t, func(sql string, args ...any) {
		if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}}
	return h, liveServer(t, h), h.loginAdmin(), d
}

// liveURL gets the live URL the viewer page would use.
func liveURL(t *testing.T, h *harness, cookie, query string) string {
	_, body := h.get("/logs"+query, cookie)
	i := strings.Index(body, `data-live="`)
	if i < 0 {
		t.Fatalf("/logs%s offers no live view", query)
	}
	u := body[i+len(`data-live="`):]
	return html.UnescapeString(u[:strings.Index(u, `"`)])
}

func TestLive(t *testing.T) {
	h, base, cookie, d := liveSetup(t)
	s := openLive(t, base, liveURL(t, h, cookie, ""), cookie, "")
	if ct := s.resp.Header.Get("Content-Type"); s.resp.StatusCode != 200 || ct != "text/event-stream" {
		t.Fatalf("live: %d %s", s.resp.StatusCode, ct)
	}

	// Nothing new yet: no message.
	if m, ok := s.next(500 * time.Millisecond); ok {
		t.Fatalf("unexpected message before any new event: %+v", m)
	}
	// New events arrive promptly, on the notification.
	start := time.Now()
	d.addEvent("web-01", "first live event")
	m, ok := s.next(3 * time.Second)
	if !ok || m.event != "events" || !strings.Contains(m.data, "first live event") {
		t.Fatalf("first live event: %+v %v", m, ok)
	}
	t.Logf("delivered in %s", time.Since(start).Round(time.Millisecond))
	if !strings.Contains(m.data, `<details class="ev" data-cursor="`+m.id+`"`) {
		t.Error("message id isn't the newest event's cursor")
	}
	// Another account's events never show, even when its notification wakes the hub.
	d.addEvent("gx-01", "GLOBEX LIVE SECRET")
	d.addEvent("db-01", "second live event")
	m, ok = s.next(3 * time.Second)
	if !ok || !strings.Contains(m.data, "second live event") || strings.Contains(m.data, "GLOBEX") {
		t.Fatalf("second message: %+v %v", m, ok)
	}
	lastID := m.id

	// Reconnecting with Last-Event-ID resumes exactly after it.
	d.addEvent("web-01", "while away")
	s2 := openLive(t, base, liveURL(t, h, cookie, "")+"&after=1-1", cookie, lastID) // the header wins
	m, ok = s2.next(3 * time.Second)
	if !ok || !strings.Contains(m.data, "while away") || strings.Contains(m.data, "second live event") ||
		strings.Contains(m.data, "message number") {
		t.Fatalf("resume: %+v %v", m, ok)
	}

	// Ending the server's lifetime (shutdown) ends the streams.
	h.stop()
	for {
		if _, ok := s.next(3 * time.Second); !ok {
			break
		}
	}
	select {
	case _, open := <-s.msgs:
		if open {
			t.Error("stream still open after shutdown")
		}
	default:
		t.Error("stream still open after shutdown")
	}
}

func TestLiveFiltersAndSkips(t *testing.T) {
	h, base, cookie, d := liveSetup(t)

	// A search and a system filter apply to live events too.
	s := openLive(t, base, liveURL(t, h, cookie, "?system=web-01&q="+url.QueryEscape(`"wanted thing"`)), cookie, "")
	d.addEvent("web-01", "unwanted")
	d.addEvent("db-01", "a wanted thing on the wrong system")
	d.addEvent("web-01", "the wanted thing")
	m, ok := s.next(3 * time.Second)
	if !ok || !strings.Contains(m.data, "the wanted thing") || strings.Contains(m.data, "unwanted") ||
		strings.Contains(m.data, "wrong system") {
		t.Fatalf("filtered: %+v %v", m, ok)
	}

	// More waiting than one update holds: the newest, with a note.
	old := liveBatch
	liveBatch = 5
	defer func() { liveBatch = old }()
	s = openLive(t, base, liveURL(t, h, cookie, ""), cookie, "")
	// One statement, so it commits at once, like one receiver batch.
	d.exec(`INSERT INTO syslog_events (received_at, keep_months, account_id, intake_id, system_id, source_ip,
		raw_header, facility, severity, syslog_version, message)
		SELECT now(), 3, s.account_id, 0, s.id, '10.0.0.7', '', 1, 6, 0, format('burst %s', lpad(g::text, 2, '0'))
		  FROM systems s, generate_series(0, 11) g WHERE s.name = 'web-01' ORDER BY g`)
	d.exec(`SELECT pg_notify('syslog_events', account_id::text) FROM systems WHERE name = 'web-01'`)
	m, ok = s.next(3 * time.Second)
	if !ok || !strings.Contains(m.data, "stream-skip") || strings.Count(m.data, `class="ev"`) != 5 ||
		!strings.Contains(m.data, "burst 11") || strings.Contains(m.data, "burst 06") {
		t.Fatalf("skip ahead: %v, %d events", ok, strings.Count(m.data, `class="ev"`))
	}
}

func TestLiveRefusals(t *testing.T) {
	h, base, cookie, _ := liveSetup(t)
	u := liveURL(t, h, cookie, "")
	// Logged out: sent to the login page, not a stream (EventSource then stops).
	if s := openLive(t, base, u, "", ""); s.resp.StatusCode != 303 {
		t.Errorf("logged out: %d", s.resp.StatusCode)
	}
	if s := openLive(t, base, "/logs/live?after=garbage", cookie, ""); s.resp.StatusCode != 400 {
		t.Errorf("bad cursor: %d", s.resp.StatusCode)
	}
	if s := openLive(t, base, `/logs/live?after=1-1&q=%22open`, cookie, ""); s.resp.StatusCode != 400 {
		t.Errorf("bad search: %d", s.resp.StatusCode)
	}
	// Only the latest events can go live: not paged or jumped-back views.
	for _, q := range []string{"?until=2026-01-01T00:00", "?q=%22open"} {
		if _, body := h.get("/logs"+q, cookie); strings.Contains(body, "data-live=") {
			t.Errorf("/logs%s offers a live view", q)
		}
	}
}

func TestSSEMessage(t *testing.T) {
	got := sseMessage("events", "5-9", "<a>\nline\rtwo</a>")
	want := "event: events\nid: 5-9\ndata: <a>\ndata: line&#13;two</a>\n\n"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}
