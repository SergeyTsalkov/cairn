package webapp

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/logwatcher/logserver/internal/accounts"
	"github.com/logwatcher/logserver/internal/session"
	"github.com/logwatcher/logserver/internal/testdb"
)

var testKey = bytes.Repeat([]byte{7}, 32)

type harness struct {
	t     *testing.T
	app   *fiber.App
	store *accounts.Store
	codec *session.Codec
	login *accounts.Login
	stop  context.CancelFunc // ends live views, as at shutdown
}

func setup(t *testing.T) *harness {
	pool := testdb.New(t)
	life, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	app, err := New(pool, Options{SessionKey: testKey, SessionDuration: 24 * time.Hour, Quiet: true, Context: life,
		ReceiverHost: "example.com", IntakePortLo: 15514, IntakePortHi: 15516})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := accounts.NewStore(pool)
	if _, err := store.CreateAccount(ctx, "Acme"); err != nil {
		t.Fatal(err)
	}
	l, err := store.CreateLogin(ctx, "Acme", "admin@acme.com", "hunter2hunter2")
	if err != nil {
		t.Fatal(err)
	}
	codec, _ := session.NewCodec(testKey)
	return &harness{t: t, app: app, store: store, codec: codec, login: l, stop: stop}
}

func (h *harness) do(req *http.Request, cookie string) (*http.Response, string) {
	h.t.Helper()
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	}
	resp, err := h.app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		h.t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(body)
}

func (h *harness) get(path, cookie string) (*http.Response, string) {
	return h.do(httptest.NewRequest("GET", path, nil), cookie)
}

func (h *harness) postForm(path string, form url.Values, cookie string) (*http.Response, string) {
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return h.do(req, cookie)
}

func sessionCookie(resp *http.Response) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	return nil
}

func (h *harness) loginAs(form url.Values) string {
	h.t.Helper()
	resp, body := h.postForm("/login", form, "")
	if resp.StatusCode != http.StatusSeeOther {
		h.t.Fatalf("login: status %d, body %s", resp.StatusCode, body)
	}
	c := sessionCookie(resp)
	if c == nil || c.Value == "" {
		h.t.Fatal("login did not set a session cookie")
	}
	return c.Value
}

func (h *harness) loginAdmin() string {
	return h.loginAs(url.Values{"email": {"admin@acme.com"}, "password": {"hunter2hunter2"}})
}

func TestUnauthenticated(t *testing.T) {
	h := setup(t)
	resp, _ := h.get("/", "")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("GET / without login: %d → %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, _ := h.get("/", "garbage-cookie"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("GET / with garbage cookie: %d", resp.StatusCode)
	}
	resp, body := h.get("/login", "")
	if resp.StatusCode != 200 || !strings.Contains(body, `name="password"`) || !strings.Contains(body, "bootstrap.min.css") {
		t.Fatalf("GET /login: %d", resp.StatusCode)
	}
	// Non-GET requests get 401 rather than a redirect.
	if resp, _ := h.postForm("/session/tz", url.Values{"tz": {"UTC"}}, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /session/tz without login: %d", resp.StatusCode)
	}
}

func TestLoginFlow(t *testing.T) {
	h := setup(t)

	resp, body := h.postForm("/login", url.Values{"email": {"admin@acme.com"}, "password": {"wrong"}}, "")
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "Invalid email or password") {
		t.Fatalf("bad password: %d", resp.StatusCode)
	}
	if sessionCookie(resp) != nil {
		t.Fatal("bad password set a cookie")
	}

	cookie := h.loginAs(url.Values{"email": {"Admin@Acme.com"}, "password": {"hunter2hunter2"}})
	resp, body = h.get("/", cookie)
	if resp.StatusCode != 200 || !strings.Contains(body, "admin@acme.com") || !strings.Contains(body, "Acme") {
		t.Fatalf("GET / logged in: %d", resp.StatusCode)
	}

	if resp, _ := h.get("/login", cookie); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("GET /login while logged in: %d", resp.StatusCode)
	}

	resp, _ = h.postForm("/logout", nil, cookie)
	if c := sessionCookie(resp); c == nil || c.Value != "" {
		t.Fatalf("logout did not clear cookie: %+v", c)
	}
}

func TestNextRedirect(t *testing.T) {
	h := setup(t)
	resp, _ := h.get("/?x=1", "")
	if loc := resp.Header.Get("Location"); loc != "/login?next=%2F%3Fx%3D1" {
		t.Fatalf("redirect location %q", loc)
	}
	for next, want := range map[string]string{
		"/?x=1":              "/?x=1",
		"//evil.example.com": "/",
		"https://evil.com":   "/",
		"/\\evil.com":        "/",
	} {
		resp, _ := h.postForm("/login", url.Values{
			"email": {"admin@acme.com"}, "password": {"hunter2hunter2"}, "next": {next},
		}, "")
		if loc := resp.Header.Get("Location"); loc != want {
			t.Errorf("next=%q redirected to %q, want %q", next, loc, want)
		}
	}
}

func TestPasswordChangeRevokesSessions(t *testing.T) {
	h := setup(t)
	cookie := h.loginAdmin()
	if err := h.store.SetPassword(context.Background(), "admin@acme.com", "brand new pw"); err != nil {
		t.Fatal(err)
	}
	if resp, _ := h.get("/", cookie); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("old session still valid after password change: %d", resp.StatusCode)
	}
	cookie = h.loginAs(url.Values{"email": {"admin@acme.com"}, "password": {"brand new pw"}})
	if resp, _ := h.get("/", cookie); resp.StatusCode != 200 {
		t.Fatalf("new session rejected: %d", resp.StatusCode)
	}
}

func TestDeletedLoginRejected(t *testing.T) {
	h := setup(t)
	cookie := h.loginAdmin()
	if err := h.store.DeleteLogin(context.Background(), "admin@acme.com"); err != nil {
		t.Fatal(err)
	}
	if resp, _ := h.get("/", cookie); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("deleted login's session still valid: %d", resp.StatusCode)
	}
}

func TestExpiryAndRefresh(t *testing.T) {
	h := setup(t)
	now := time.Now()

	// Inactive for 25h with a 24h limit: expired.
	stale, _ := h.codec.Encode(session.Session{LoginID: h.login.ID, IssuedAt: now.UnixMicro(),
		RefreshedAt: now.Add(-25 * time.Hour).UnixMicro()})
	if resp, _ := h.get("/", stale); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("stale session accepted: %d", resp.StatusCode)
	}

	// Last refreshed 2h ago: valid, and re-issued with a fresh RefreshedAt.
	issued := now.UnixMicro()
	old, _ := h.codec.Encode(session.Session{LoginID: h.login.ID, IssuedAt: issued,
		RefreshedAt: now.Add(-2 * time.Hour).UnixMicro(), TZ: "Asia/Tokyo"})
	resp, _ := h.get("/", old)
	if resp.StatusCode != 200 {
		t.Fatalf("2h-old session rejected: %d", resp.StatusCode)
	}
	c := sessionCookie(resp)
	if c == nil {
		t.Fatal("session older than refreshAfter was not re-issued")
	}
	s, err := h.codec.Decode(c.Value)
	if err != nil || s.IssuedAt != issued || s.TZ != "Asia/Tokyo" || time.Since(s.Refreshed()) > time.Minute {
		t.Fatalf("refreshed session wrong: %+v %v", s, err)
	}
}

func TestTimezone(t *testing.T) {
	h := setup(t)

	// Captured at login.
	cookie := h.loginAs(url.Values{"email": {"admin@acme.com"}, "password": {"hunter2hunter2"},
		"tz": {"America/Chicago"}})
	_, body := h.get("/", cookie)
	if !strings.Contains(body, `data-tz="America/Chicago"`) {
		t.Fatal("login timezone not applied")
	}

	// An invalid timezone at login falls back to UTC.
	bad := h.loginAs(url.Values{"email": {"admin@acme.com"}, "password": {"hunter2hunter2"},
		"tz": {"Mars/Olympus_Mons"}})
	if _, body := h.get("/", bad); !strings.Contains(body, `data-tz="UTC"`) {
		t.Fatal("invalid timezone did not fall back to UTC")
	}

	// Updated later by the page script.
	resp, _ := h.postForm("/session/tz", url.Values{"tz": {"Europe/Berlin"}}, cookie)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /session/tz: %d", resp.StatusCode)
	}
	cookie = sessionCookie(resp).Value
	if _, body := h.get("/", cookie); !strings.Contains(body, `data-tz="Europe/Berlin"`) {
		t.Fatal("timezone update not applied")
	}
	for _, tz := range []string{"", "Local", "../../etc/passwd", "Nope/Nope"} {
		if resp, _ := h.postForm("/session/tz", url.Values{"tz": {tz}}, cookie); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("tz %q: got %d, want 400", tz, resp.StatusCode)
		}
	}
}

func TestAccountsSeeOnlyTheirOwnData(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.store.CreateAccount(ctx, "Globex")
	h.store.CreateLogin(ctx, "Globex", "hank@globex.com", "globexpassword")
	pool := testdb.Pool(t)
	pool.Exec(ctx, `INSERT INTO systems (account_id, name) SELECT id, 'acme-web-1' FROM accounts WHERE name = 'Acme'`)
	pool.Exec(ctx, `INSERT INTO systems (account_id, name) SELECT id, 'globex-db-1' FROM accounts WHERE name = 'Globex'`)
	pool.Exec(ctx, `INSERT INTO intakes (account_id, name, protocol, port, keep_months)
	                SELECT id, 'globex-main', 'udp', 15514, 12 FROM accounts WHERE name = 'Globex'`)

	gx := h.loginAs(url.Values{"email": {"hank@globex.com"}, "password": {"globexpassword"}})
	_, acme := h.get("/", h.loginAdmin())
	_, globex := h.get("/", gx)
	_, globexIntakes := h.get("/settings/intakes", gx)
	_, acmeIntakes := h.get("/settings/intakes", h.loginAdmin())

	if !strings.Contains(acme, "acme-web-1") || strings.Contains(acme, "globex") {
		t.Error("Acme dashboard shows the wrong systems")
	}
	if !strings.Contains(globex, "globex-db-1") || strings.Contains(globex, "acme-web-1") {
		t.Error("Globex dashboard shows the wrong systems")
	}
	if !strings.Contains(globexIntakes, ":15514") || !strings.Contains(globexIntakes, "Keeps logs 12 months") ||
		strings.Contains(acmeIntakes, "15514") {
		t.Error("intakes page shows the wrong intakes")
	}
}

func TestCrossSitePostRefused(t *testing.T) {
	h := setup(t)
	req := httptest.NewRequest("POST", "/logout", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	if resp, _ := h.do(req, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST: %d", resp.StatusCode)
	}
	req = httptest.NewRequest("POST", "/logout", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if resp, _ := h.do(req, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Sec-Fetch-Site cross-site POST: %d", resp.StatusCode)
	}
}

func TestStaticAndHealth(t *testing.T) {
	h := setup(t)
	if resp, body := h.get("/static/app.js", ""); resp.StatusCode != 200 || !strings.Contains(body, "/session/tz") {
		t.Fatalf("static js: %d", resp.StatusCode)
	}
	resp, body := h.get("/healthz", "")
	if resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("healthz: %d %q", resp.StatusCode, body)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "https://cdnjs.cloudflare.com") {
		t.Errorf("CSP doesn't allow cdnjs: %s", csp)
	}
}

// clientIP runs the app on a real socket (app.Test has no peer address) and
// reports what c.IP() sees for a request carrying CF-Connecting-IP.
func clientIP(t *testing.T, trusted []string) string {
	pool := testdb.Pool(t)
	app, err := New(pool, Options{SessionKey: testKey, SessionDuration: time.Hour, Quiet: true, TrustedProxies: trusted})
	if err != nil {
		t.Fatal(err)
	}
	app.Get("/_ip", func(c fiber.Ctx) error { return c.SendString(c.IP()) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	t.Cleanup(func() { app.Shutdown() })

	req, _ := http.NewRequest("GET", "http://"+ln.Addr().String()+"/_ip", nil)
	req.Header.Set("CF-Connecting-IP", "203.0.113.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestCFConnectingIPTrust(t *testing.T) {
	if got := clientIP(t, []string{"127.0.0.0/8"}); got != "203.0.113.9" {
		t.Errorf("from trusted proxy: c.IP() = %q, want header value", got)
	}
	if got := clientIP(t, []string{"10.0.0.0/8"}); got != "127.0.0.1" {
		t.Errorf("from untrusted peer: c.IP() = %q, want peer address", got)
	}
	if got := clientIP(t, nil); got != "127.0.0.1" {
		t.Errorf("proxy trust off: c.IP() = %q, want peer address", got)
	}
}
