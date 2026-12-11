package webapp

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/logwatcher/logserver/internal/accounts"
	"github.com/logwatcher/logserver/internal/events"
)

// Live view tuning. Variables so tests can shorten them.
var (
	liveBatch    = 500                    // most events per update; more than this skips ahead
	liveMinGap   = 300 * time.Millisecond // least time between checks, however often woken
	liveFallback = 5 * time.Second        // check this often even without a wake-up
	liveKeepFor  = 15 * time.Second       // send a comment if idle this long, so proxies keep the connection
	liveMaxAge   = 10 * time.Minute       // end the stream; the browser reconnects and is re-authenticated
)

// live streams new events matching the viewer's systems and search, as
// Server-Sent Events. Each "events" message is rendered HTML for the stream,
// with the newest event's cursor as its id. The browser sends that id back
// as Last-Event-ID when it reconnects, so nothing is missed or repeated.
func (s *Server) live(c fiber.Ctx) error {
	l := c.Locals(loginKey).(*accounts.Login)
	loc := s.location(c)
	prefs := loginOf(c).Prefs // the stream writer below must not use c
	p := logParams{System: c.Query("system"), Group: c.Query("group"), Q: strings.TrimSpace(c.Query("q"))}
	f, _, searchError, err := s.viewFilter(c.Context(), l.AccountID, p)
	if err != nil {
		return err
	}
	if searchError != "" {
		return c.Status(fiber.StatusBadRequest).SendString(searchError)
	}
	from := c.Get("Last-Event-ID")
	if from == "" {
		from = c.Query("after")
	}
	cursor, err := events.ParseCursor(from)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).SendString("missing or bad cursor")
	}

	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("X-Accel-Buffering", "no") // ask proxies not to buffer
	store := events.NewStore(s.db)
	page := s.pages["logs"]

	// The stream runs after the handler returns, so it uses nothing from c.
	return c.SendStreamWriter(func(w *bufio.Writer) {
		wake, unsubscribe := s.hub.subscribe(l.AccountID)
		defer unsubscribe()
		end := time.NewTimer(liveMaxAge)
		defer end.Stop()
		fallback := time.NewTicker(liveFallback)
		defer fallback.Stop()
		lastSent := time.Now()
		var lastCheck time.Time

		send := func(msg string) bool {
			if _, err := w.WriteString(msg); err != nil {
				return false
			}
			if err := w.Flush(); err != nil {
				return false // the browser has gone
			}
			lastSent = time.Now()
			return true
		}
		// check sends any new events; false means stop.
		check := func() bool {
			lastCheck = time.Now()
			ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
			evs, skipped, err := store.Since(ctx, f, cursor, liveBatch)
			cancel()
			if err != nil {
				if s.ctx.Err() == nil {
					log.Printf("live view: %v", err)
				}
				return true // try again later
			}
			if len(evs) == 0 {
				return true
			}
			last := evs[len(evs)-1]
			cursor = events.Cursor{At: maxTime(cursor.At, last.ReceivedAt), ID: last.ID}
			var buf bytes.Buffer
			if err := page.ExecuteTemplate(&buf, "live", map[string]any{
				"Events": eventViews(evs, loc, p, prefs), "Skipped": skipped,
			}); err != nil {
				log.Printf("live view: rendering: %v", err)
				return false
			}
			return send(sseMessage("events", last.Cursor().String(), buf.String()))
		}

		if !send("retry: 2000\n\n") || !check() {
			return
		}
		for {
			select {
			case <-wake:
				if gap := liveMinGap - time.Since(lastCheck); gap > 0 {
					select {
					case <-time.After(gap):
					case <-s.ctx.Done():
						return
					}
				}
				if !check() {
					return
				}
			case <-fallback.C:
				if !check() {
					return
				}
				if time.Since(lastSent) >= liveKeepFor && !send(": still here\n\n") {
					return
				}
			case <-end.C:
				return
			case <-s.ctx.Done():
				return
			}
		}
	})
}

// sseMessage formats one Server-Sent Event. Line breaks end a data line in
// SSE, so the HTML goes over several data lines (the browser joins them with
// newlines), and carriage returns become a character reference.
func sseMessage(event, id, data string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "event: %s\nid: %s\n", event, id)
	for _, line := range strings.Split(strings.ReplaceAll(data, "\r", "&#13;"), "\n") {
		b.WriteString("data: ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	return b.String()
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
