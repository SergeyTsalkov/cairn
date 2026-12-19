// Package webapp is the HTTP front end: login, and (later) log viewing and search.
package webapp

import (
	"bytes"
	"context"
	"embed"
	"html/template"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // timezone names work even on hosts without tzdata installed

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/static"
	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/accounts"
	"cairn/internal/alerts"
	"cairn/internal/deletions"
	"cairn/internal/groups"
	"cairn/internal/intakes"
	"cairn/internal/searches"
	"cairn/internal/session"
	"cairn/internal/watch"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

type Options struct {
	SessionKey      []byte
	SessionDuration time.Duration
	SecureCookies   bool
	// TrustedProxies are CIDRs whose CF-Connecting-IP header is believed as the
	// client address (Cloudflare's ranges, in Cloudflare mode). Empty: use the
	// TCP peer address.
	TrustedProxies []string
	// ReceiverHost is the address senders should send syslog to, shown on the
	// Add Systems and intake pages. Empty: the host the page was requested from.
	ReceiverHost string
	// Alerts sends alert test posts. Nil: one is made, without links.
	Alerts *alerts.Runner
	// IntakePortLo and IntakePortHi bound the ports new intakes get.
	IntakePortLo, IntakePortHi int
	// RetentionMonths are the retention lengths intakes can be given, in
	// ascending order. Default [1, 2, 4].
	RetentionMonths []int
	// Context ends live views and their database listener when it's done; cancel
	// it before shutting the app down. Nil means they run until the process ends.
	Context context.Context
}

type Server struct {
	db        *pgxpool.Pool
	accounts  *accounts.Store
	groups    *groups.Store
	searches  *searches.Store
	alerts    *alerts.Store
	runner    *alerts.Runner
	intakes   *intakes.Store
	deletions *deletions.Store
	codec     *session.Codec
	opts      Options
	pages     map[string]*template.Template
	ctx       context.Context // the server's lifetime
	hub       *hub
	watch     *watch.Store
}

func New(db *pgxpool.Pool, opts Options) (*fiber.App, error) {
	codec, err := session.NewCodec(opts.SessionKey)
	if err != nil {
		return nil, err
	}
	pages, err := parseTemplates()
	if err != nil {
		return nil, err
	}
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if len(opts.RetentionMonths) == 0 {
		opts.RetentionMonths = []int{1, 2, 4}
	}
	s := &Server{
		db:        db,
		accounts:  accounts.NewStore(db),
		groups:    groups.NewStore(db),
		searches:  searches.NewStore(db),
		alerts:    alerts.NewStore(db),
		runner:    opts.Alerts,
		intakes:   intakes.NewStore(db),
		deletions: deletions.NewStore(db),
		codec:     codec,
		opts:      opts,
		pages:     pages,
		ctx:       ctx,
		hub:       newHub(db),
		watch:     watch.NewStore(db),
	}
	if s.runner == nil {
		s.runner = alerts.NewRunner(db)
	}
	go s.hub.run(ctx)

	cfg := fiber.Config{
		AppName:      "cairn-webapp",
		ErrorHandler: s.handleError,
		// fasthttp reuses request buffers; make strings from requests safe to keep.
		Immutable: true,
	}
	if len(opts.TrustedProxies) > 0 {
		cfg.ProxyHeader = "CF-Connecting-IP"
		cfg.TrustProxy = true
		cfg.TrustProxyConfig = fiber.TrustProxyConfig{Proxies: opts.TrustedProxies}
		cfg.EnableIPValidation = true
	}
	app := fiber.New(cfg)
	app.Use(recover.New(recover.Config{EnableStackTrace: true, StackTraceHandler: logPanic}))
	app.Use(securityHeaders, sameOriginPosts)

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	app.Get("/static*", static.New("", static.Config{FS: sub, MaxAge: 3600, ModifyResponse: assetCache}))
	app.Get("/healthz", s.healthz)

	app.Get("/login", s.loginForm)
	app.Post("/login", loginLimiter(), s.login)
	app.Post("/logout", s.logout)

	// Pages that need a login list s.requireLogin explicitly. (A prefix group
	// would also wrap every route registered after it, including public ones.)
	in := s.requireLogin
	app.Get("/", in, s.dashboard)
	app.Get("/logs", in, s.logs)
	app.Get("/logs/live", in, s.live)
	app.Get("/watch", in, s.watchPage)
	app.Get("/watch/live", in, s.watchLive)
	app.Post("/watch/seen", in, s.watchSeen)
	app.Post("/watch/dismiss", in, s.watchDismiss)
	app.Post("/watch/dismiss-all", in, s.watchDismissAll)
	app.Post("/watch/searches", in, s.watchSearches)
	app.Post("/session/tz", in, s.setTimezone)
	app.Get("/setup", in, s.setup)

	app.Get("/groups/new", in, s.groupForm)
	app.Post("/groups", in, s.saveGroup)
	app.Get("/groups/:id", in, s.groupDetails)
	app.Get("/groups/:id/edit", in, s.groupForm)
	app.Post("/groups/:id", in, s.saveGroup)
	app.Post("/groups/:id/delete", in, s.deleteGroup)
	app.Get("/systems/:id", in, s.system)
	app.Post("/systems/:id", in, s.saveSystem)
	app.Get("/systems/:id/delete-logs", in, s.deleteForm(false))
	app.Post("/systems/:id/delete-logs", in, s.deleteSystem(false))
	app.Get("/systems/:id/delete", in, s.deleteForm(true))
	app.Post("/systems/:id/delete", in, s.deleteSystem(true))

	app.Get("/searches/new", in, s.searchForm)
	app.Post("/searches", in, s.saveSearch)
	app.Get("/searches/:id/edit", in, s.searchForm)
	app.Post("/searches/:id", in, s.saveSearch)
	app.Post("/searches/:id/delete", in, s.deleteSearch)

	app.Get("/alerts", in, s.alertList)
	app.Get("/alerts/new", in, s.alertForm)
	app.Post("/alerts", in, s.saveAlert)
	app.Get("/alerts/:id", in, s.alertForm)
	app.Post("/alerts/:id", in, s.saveAlert)
	app.Post("/alerts/:id/test", in, s.testAlert)
	app.Post("/alerts/:id/active", in, s.setAlertActive)
	app.Post("/alerts/:id/delete", in, s.deleteAlert)

	app.Get("/settings", in, func(c fiber.Ctx) error { return c.Redirect().To("/settings/profile") })
	app.Get("/settings/profile", in, s.profile)
	app.Post("/settings/profile", in, s.saveProfile)
	app.Get("/settings/viewer", in, s.viewerSettings)
	app.Post("/settings/viewer", in, s.saveViewerSettings)
	app.Get("/settings/watch", in, s.watchSettings)
	app.Post("/settings/watch", in, s.saveWatchSettings)
	app.Get("/settings/members", in, s.members)
	app.Get("/settings/usage", in, s.usagePage)
	app.Get("/settings/backups", in, s.logBackups)
	app.Post("/settings/backups", in, s.saveLogBackups)
	app.Post("/settings/backups/backfill", in, s.backfillLogBackups)
	app.Post("/settings/backups/pause", in, s.setLogBackupsActive(false))
	app.Post("/settings/backups/resume", in, s.setLogBackupsActive(true))
	app.Post("/settings/backups/remove", in, s.removeLogBackups)
	app.Get("/settings/intakes", in, s.intakeList)
	app.Get("/settings/intakes/new", in, s.newIntakeForm) // before :id
	app.Post("/settings/intakes", in, s.addIntake)
	app.Post("/settings/intakes/:id/delete", in, s.removeIntake)
	app.Get("/settings/intakes/:id", in, s.intakeForm)
	app.Post("/settings/intakes/:id", in, s.saveIntake)
	app.Get("/settings/filters", in, s.filtersForm)
	app.Post("/settings/filters", in, s.saveFilters)
	app.Post("/settings/filters/test", in, s.testFilter)

	return app, nil
}

func parseTemplates() (map[string]*template.Template, error) {
	if err := checkAssetRefs(); err != nil {
		return nil, err
	}
	layout, err := template.New("layout.html").Funcs(template.FuncMap{
		"lower":  strings.ToLower,
		"add":    func(a, b int) int { return a + b },
		"list":   func(v ...string) []string { return v },
		"commas": commas,
		"bytes":  humanBytes,
		"asset":  assetURL,
		"watchcount": func(n int) string {
			if n >= watchCountLimit {
				return strconv.Itoa(watchCountLimit-1) + "+"
			}
			return strconv.Itoa(n)
		},
	}).ParseFS(templateFS, "templates/layout.html")
	if err != nil {
		return nil, err
	}
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, n := range names {
		base := strings.TrimSuffix(strings.TrimPrefix(n, "templates/"), ".html")
		if base == "layout" {
			continue
		}
		t, err := template.Must(layout.Clone()).ParseFS(templateFS, n)
		if err != nil {
			return nil, err
		}
		pages[base] = t
	}
	return pages, nil
}

// render executes a page template inside the layout.
func (s *Server) render(c fiber.Ctx, status int, page string, data fiber.Map) error {
	return s.renderPart(c, status, page, "layout", data)
}

// renderPart renders one named template of a page, e.g. a fragment that the
// page's script fetches, rather than the whole page.
func (s *Server) renderPart(c fiber.Ctx, status int, page, part string, data fiber.Map) error {
	if data == nil {
		data = fiber.Map{}
	}
	if l, ok := c.Locals(loginKey).(*accounts.Login); ok {
		data["Login"] = l
		data["TZ"] = s.location(c).String()
	}
	var buf bytes.Buffer
	if err := s.pages[page].ExecuteTemplate(&buf, part, data); err != nil {
		return err
	}
	c.Type("html", "utf-8")
	return c.Status(status).Send(buf.Bytes())
}

func (s *Server) healthz(c fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		return c.Status(fiber.StatusServiceUnavailable).SendString("db unavailable")
	}
	return c.SendString("ok")
}

// cdn is where Bootstrap is loaded from; templates pin exact files with SRI hashes.
const cdn = "https://cdnjs.cloudflare.com"

func securityHeaders(c fiber.Ctx) error {
	c.Set("Content-Security-Policy", "default-src 'self'; "+
		"style-src 'self' "+cdn+"; script-src 'self' "+cdn+"; font-src "+cdn+"; "+
		"img-src 'self' data:; frame-ancestors 'none'; form-action 'self'")
	c.Set("X-Content-Type-Options", "nosniff")
	c.Set("Referrer-Policy", "same-origin")
	return c.Next()
}

// sameOriginPosts rejects state-changing requests that a browser says came from
// another site. Together with SameSite=Lax cookies this covers CSRF without tokens.
func sameOriginPosts(c fiber.Ctx) error {
	switch c.Method() {
	case fiber.MethodGet, fiber.MethodHead, fiber.MethodOptions:
		return c.Next()
	}
	if site := c.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return c.Status(fiber.StatusForbidden).SendString("cross-site request refused")
	}
	if origin := c.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != c.Host() {
			return c.Status(fiber.StatusForbidden).SendString("cross-origin request refused")
		}
	}
	return c.Next()
}
