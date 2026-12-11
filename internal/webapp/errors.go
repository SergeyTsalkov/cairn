package webapp

import (
	"context"
	"errors"
	"log"
	"runtime/debug"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/accounts"
)

// panickedKey marks a request whose panic was already logged, with its stack.
const panickedKey = "panicked"

// handleError answers a request whose handler failed. Server errors are
// logged with their cause, and the visitor sees a generic page rather than
// the error itself. Client errors (404 and other 4xx) aren't logged.
func (s *Server) handleError(c fiber.Ctx, err error) error {
	code := fiber.StatusInternalServerError
	var fe *fiber.Error
	if errors.As(err, &fe) {
		code = fe.Code
	}
	switch {
	case code == fiber.StatusNotFound:
		return s.notFound(c, "There's nothing at this address.")
	case code < 500:
		return c.Status(code).SendString(fe.Message)
	}
	if errors.Is(err, context.Canceled) {
		return nil // the visitor left before the page was ready
	}
	if c.Locals(panickedKey) == nil {
		who := ""
		if l, ok := c.Locals(loginKey).(*accounts.Login); ok {
			who = " (" + l.Email + ")"
		}
		log.Printf("error: %s %s%s: %v", c.Method(), c.Path(), who, err)
	}
	if rerr := s.render(c, code, "error", fiber.Map{"Title": "Something went wrong"}); rerr != nil {
		c.Type("txt", "utf-8")
		return c.Status(code).SendString("Something went wrong. Please try again.")
	}
	return nil
}

// logPanic logs a recovered panic with its stack trace.
func logPanic(c fiber.Ctx, e any) {
	c.Locals(panickedKey, true)
	who := ""
	if l, ok := c.Locals(loginKey).(*accounts.Login); ok {
		who = " (" + l.Email + ")"
	}
	log.Printf("panic: %s %s%s: %v\n%s", c.Method(), c.Path(), who, e, debug.Stack())
}
