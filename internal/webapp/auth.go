package webapp

import (
	"errors"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/limiter"

	"github.com/logwatcher/logserver/internal/accounts"
	"github.com/logwatcher/logserver/internal/session"
)

const (
	cookieName = "logserver_session"
	loginKey   = "login"
	sessionKey = "session"
	// refreshAfter controls how often an active user's cookie is re-issued to
	// push back the inactivity expiry.
	refreshAfter = time.Hour
)

func loginLimiter() fiber.Handler {
	return limiter.New(limiter.Config{
		Max:        10,
		Expiration: time.Minute,
	})
}

func (s *Server) setSession(c fiber.Ctx, sess session.Session) error {
	v, err := s.codec.Encode(sess)
	if err != nil {
		return err
	}
	c.Cookie(&fiber.Cookie{
		Name:     cookieName,
		Value:    v,
		Path:     "/",
		MaxAge:   int(s.opts.SessionDuration.Seconds()),
		HTTPOnly: true,
		Secure:   s.opts.SecureCookies,
		SameSite: fiber.CookieSameSiteLaxMode,
	})
	return nil
}

func (s *Server) clearSession(c fiber.Ctx) {
	c.Cookie(&fiber.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HTTPOnly: true,
		Secure:   s.opts.SecureCookies,
		SameSite: fiber.CookieSameSiteLaxMode,
	})
}

// currentLogin validates the session cookie and returns its login, or nil.
// It re-issues the cookie when it's due for a refresh.
func (s *Server) currentLogin(c fiber.Ctx) (*accounts.Login, session.Session, error) {
	var sess session.Session
	v := c.Cookies(cookieName)
	if v == "" {
		return nil, sess, nil
	}
	sess, err := s.codec.Decode(v)
	if err != nil {
		return nil, sess, nil
	}
	now := time.Now()
	if now.Sub(sess.Refreshed()) > s.opts.SessionDuration {
		return nil, sess, nil // expired from inactivity
	}
	l, err := s.accounts.GetLogin(c.Context(), sess.LoginID)
	if errors.Is(err, accounts.ErrLoginNotFound) {
		return nil, sess, nil // login deleted
	}
	if err != nil {
		return nil, sess, err
	}
	if sess.IssuedAt < l.SessionsValidAfter.UnixMicro() {
		return nil, sess, nil // revoked (password changed, etc.)
	}
	if now.Sub(sess.Refreshed()) > refreshAfter {
		sess.RefreshedAt = now.UnixMicro()
		if err := s.setSession(c, sess); err != nil {
			return nil, sess, err
		}
	}
	return l, sess, nil
}

func (s *Server) requireLogin(c fiber.Ctx) error {
	l, sess, err := s.currentLogin(c)
	if err != nil {
		return err
	}
	if l == nil {
		if c.Cookies(cookieName) != "" {
			s.clearSession(c)
		}
		if c.Method() != fiber.MethodGet {
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		target := "/login"
		if p := c.OriginalURL(); p != "/" {
			target += "?next=" + url.QueryEscape(p)
		}
		return c.Redirect().To(target)
	}
	c.Locals(loginKey, l)
	c.Locals(sessionKey, sess)
	return c.Next()
}

// safeNext only allows local paths, so ?next= can't redirect off-site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	return next
}

func (s *Server) loginForm(c fiber.Ctx) error {
	if l, _, err := s.currentLogin(c); err == nil && l != nil {
		return c.Redirect().To(safeNext(c.Query("next")))
	}
	return s.render(c, fiber.StatusOK, "login", fiber.Map{"Title": "Log in", "Next": c.Query("next")})
}

func (s *Server) login(c fiber.Ctx) error {
	email := c.FormValue("email")
	next := c.FormValue("next")
	l, err := s.accounts.Authenticate(c.Context(), email, c.FormValue("password"))
	if errors.Is(err, accounts.ErrBadCredentials) {
		log.Printf("failed login for %q from %s", accounts.NormalizeEmail(email), c.IP())
		return s.render(c, fiber.StatusUnauthorized, "login", fiber.Map{
			"Title": "Log in",
			"Error": "Invalid email or password.",
			"Email": email,
			"Next":  next,
		})
	}
	if err != nil {
		return err
	}
	now := time.Now().UnixMicro()
	sess := session.Session{LoginID: l.ID, IssuedAt: now, RefreshedAt: now}
	if tz := c.FormValue("tz"); validTimezone(tz) {
		sess.TZ = tz
	}
	if err := s.setSession(c, sess); err != nil {
		return err
	}
	return c.Redirect().To(safeNext(next))
}

func (s *Server) logout(c fiber.Ctx) error {
	s.clearSession(c)
	return c.Redirect().To("/login")
}
