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

	"cairn/internal/accounts"
	"cairn/internal/events"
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

	store := events.NewStore(s.db)
	page := s.pages["logs"]
	return s.liveStream(c, l.AccountID, cursor, func(ctx context.Context, cursor events.Cursor) (string, events.Cursor, error) {
		evs, skipped, err := store.Since(ctx, f, cursor, liveBatch)
		if err != nil || len(evs) == 0 {
			return "", cursor, err
		}
		last := evs[len(evs)-1]
		var buf bytes.Buffer
		if err := page.ExecuteTemplate(&buf, "live", map[string]any{
			"Events": eventViews(evs, loc, p, prefs), "Skipped": skipped,
		}); err != nil {
			return "", cursor, err
		}
		next := events.Cursor{At: maxTime(cursor.At, last.ReceivedAt), ID: last.ID}
		return sseMessage("events", last.Cursor().String(), buf.String()), next, nil
	})
}

// liveStream runs a live view's Server-Sent Events stream: it calls poll
// when events may have arrived, and sends what poll returns, if anything.
// poll gets the cursor it last returned. The stream runs after the handler
// returns, so poll must use nothing from c.
func (s *Server) liveStream(c fiber.Ctx, accountID int64, cursor events.Cursor,
	poll func(ctx context.Context, cursor events.Cursor) (msg string, next events.Cursor, err error)) error {
	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("X-Accel-Buffering", "no") // ask proxies not to buffer

	return c.SendStreamWriter(func(w *bufio.Writer) {
		wake, unsubscribe := s.hub.subscribe(accountID)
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
			msg, next, err := poll(ctx, cursor)
			cancel()
			if err != nil {
				if s.ctx.Err() == nil {
					log.Printf("live view: %v", err)
				}
				return true // try again later
			}
			cursor = next
			return msg == "" || send(msg)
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
