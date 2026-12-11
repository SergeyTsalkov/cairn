package webapp

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/testdb"
)

// captureLog collects what the webapp logs during a test.
func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(logDefault) })
	return &buf
}

var logDefault = log.Writer()

func TestErrors(t *testing.T) {
	h := setup(t)
	cookie := h.loginAdmin()
	logged := captureLog(t)

	// Ordinary requests, including a 404, log nothing.
	h.get("/", cookie)
	h.get("/static/app.css", "")
	resp, body := h.get("/no/such/page", cookie)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "nothing at this address.") || !strings.Contains(body, "Back to the dashboard") {
		t.Errorf("404: %d %.200s", resp.StatusCode, body)
	}
	if logged.Len() != 0 {
		t.Errorf("logged for ordinary requests: %q", logged.String())
	}

	// A server error: the visitor gets a generic page, the log gets the cause.
	if _, err := testdb.Pool(t).Exec(context.Background(), `DROP TABLE usage_hourly`); err != nil {
		t.Fatal(err)
	}
	resp, body = h.get("/settings/usage", cookie)
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body, "Something went wrong") {
		t.Errorf("500: %d %.200s", resp.StatusCode, body)
	}
	if strings.Contains(body, "usage_hourly") || strings.Contains(body, "SQLSTATE") {
		t.Error("the error's details reached the visitor")
	}
	line := logged.String()
	if !strings.Contains(line, "error: GET /settings/usage (admin@acme.com): ") || !strings.Contains(line, `relation "usage_hourly" does not exist`) {
		t.Errorf("log: %q", line)
	}

	// A panic: logged once, with its stack, and the same generic page.
	logged.Reset()
	h.app.Get("/test-panic", func(fiber.Ctx) error { panic("something impossible") })
	resp, body = h.get("/test-panic", "")
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body, "Something went wrong") || strings.Contains(body, "impossible") {
		t.Errorf("panic: %d %.200s", resp.StatusCode, body)
	}
	if line := logged.String(); !strings.Contains(line, "panic: GET /test-panic: something impossible") || !strings.Contains(line, "goroutine") ||
		strings.Contains(line, "error: GET /test-panic") {
		t.Errorf("panic log: %q", line)
	}
}
