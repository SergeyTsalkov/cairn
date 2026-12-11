package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/events"
	"cairn/internal/query"
)

// sampleSize is how many matching events a webhook post carries.
const sampleSize = 20

// textLines is how many of them the message text shows.
const textLines = 10

// Runner checks alerts when they're due. Several webapps can each run one:
// an alert being checked is locked, and the others skip it.
type Runner struct {
	db     *pgxpool.Pool
	events *events.Store
	client *http.Client
	// PublicURL, e.g. "https://logs.example.com", makes posts link to the
	// matching events. Empty: no link.
	PublicURL string
	// Logf reports checks that fire and delivery problems.
	Logf func(format string, args ...any)
}

func NewRunner(db *pgxpool.Pool) *Runner {
	return &Runner{
		db: db, events: events.NewStore(db),
		client: &http.Client{Timeout: 10 * time.Second},
		Logf:   log.Printf,
	}
}

// Run checks due alerts every few seconds until ctx is done.
func (r *Runner) Run(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		if _, err := r.RunDue(ctx); err != nil && ctx.Err() == nil {
			r.Logf("alerts: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RunDue checks every alert that's due, returning how many it checked.
func (r *Runner) RunDue(ctx context.Context) (int, error) {
	n := 0
	for ctx.Err() == nil {
		ok, err := r.checkNext(ctx)
		if err != nil || !ok {
			return n, err
		}
		n++
	}
	return n, nil
}

// checkNext checks the most overdue alert, if any is due. The alert's row
// stays locked until it's done, so no other runner checks it meanwhile.
func (r *Runner) checkNext(ctx context.Context) (bool, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.Background())
	rows, err := tx.Query(ctx, selectAlert+`
		 WHERE a.active AND a.next_check_at <= now()
		 ORDER BY a.next_check_at LIMIT 1
		   FOR UPDATE OF a SKIP LOCKED`)
	if err != nil {
		return false, err
	}
	a, err := pgx.CollectExactlyOneRow(rows, scanAlert)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := r.check(ctx, tx, &a); err != nil {
		return false, fmt.Errorf("checking alert %d: %w", a.ID, err)
	}
	return true, tx.Commit(ctx)
}

func (r *Runner) check(ctx context.Context, tx pgx.Tx, a *Alert) error {
	now := time.Now()
	next := now.Add(time.Duration(a.EveryMinutes) * time.Minute)
	if a.LastEventID == nil || a.CheckedAt == nil {
		// First check: start from here.
		newest, err := r.events.NewestID(ctx, a.AccountID, 0, now)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE alerts SET last_event_id = $2, checked_at = $3, next_check_at = $4 WHERE id = $1`,
			a.ID, newest, now, next)
		return err
	}

	f, err := filter(a)
	if err != nil {
		// The saved query no longer parses; nothing can be sent until it's fixed.
		return r.failed(ctx, tx, a, next, "The saved search's query is invalid: "+err.Error())
	}
	upTo, err := r.events.NewestID(ctx, a.AccountID, *a.LastEventID, *a.CheckedAt)
	if err != nil {
		return err
	}
	limit := sampleSize
	if a.HideMessages || a.Trigger == None {
		limit = 0
	}
	count, evs, err := r.events.Between(ctx, f, *a.LastEventID, upTo, *a.CheckedAt, limit)
	if err != nil {
		return err
	}
	// "No new matches" posts once when things go quiet, then stays silent
	// until a check finds matches again.
	fire := (a.Trigger == AtLeast && count >= a.Threshold) || (a.Trigger == None && count == 0 && !a.QuietSent)
	quiet := a.Trigger == None && count == 0
	if fire {
		for _, req := range r.requests(a, batch{count: count, evs: evs, from: *a.CheckedAt, to: now}) {
			if _, _, err := r.send(ctx, a, req); err != nil {
				// Posts already made in this check are made again next
				// time, with the rest.
				r.Logf("alert %d (%s in %s): %v", a.ID, a.SearchName, a.Where(), err)
				return r.failed(ctx, tx, a, next, err.Error())
			}
		}
	}
	_, err = tx.Exec(ctx, `
		UPDATE alerts SET last_event_id = $2, checked_at = $3, next_check_at = $4,
		       last_sent_at = CASE WHEN $5 THEN $3 ELSE last_sent_at END,
		       last_error = CASE WHEN $5 THEN '' ELSE last_error END,
		       failures = CASE WHEN $5 THEN 0 ELSE failures END,
		       quiet_sent = $6
		 WHERE id = $1`, a.ID, upTo, now, next, fire, quiet)
	return err
}

// failed records a problem. Where checking has got to is kept, so the same
// events are tried again at the next check.
func (r *Runner) failed(ctx context.Context, tx pgx.Tx, a *Alert, next time.Time, msg string) error {
	_, err := tx.Exec(ctx, `UPDATE alerts SET last_error = $2, failures = failures + 1, next_check_at = $3 WHERE id = $1`,
		a.ID, msg, next)
	return err
}

func filter(a *Alert) (events.Filter, error) {
	f := events.Filter{AccountID: a.AccountID}
	if a.GroupID != nil {
		f.GroupID = *a.GroupID
	}
	n, err := query.Parse(a.Query)
	if err != nil {
		return f, err
	}
	f.Search = n
	return f, nil
}

// TestResult is what Send Test did.
type TestResult struct {
	Request     string // the body sent
	ContentType string
	Status      string // the webhook's answer, e.g. "200 OK"; empty if it wasn't reached
	Response    string // the start of the answer's body
	Err         string // why it failed; empty if it worked
	// Posts is how many requests a real check with these matches would
	// make; a test sends only the first.
	Posts int
}

// Test posts one sample request built from the last hour's matches, marked
// as a test. It doesn't change where checking has got to.
func (r *Runner) Test(ctx context.Context, a *Alert) (*TestResult, error) {
	res := &TestResult{}
	f, err := filter(a)
	if err != nil {
		res.Err = "The saved search's query is invalid: " + err.Error()
		return res, nil
	}
	now := time.Now()
	upTo, err := r.events.NewestID(ctx, a.AccountID, 0, now)
	if err != nil {
		return nil, err
	}
	limit := sampleSize
	if a.HideMessages {
		limit = 0
	}
	// Between reads from an hour before its "since".
	count, evs, err := r.events.Between(ctx, f, 0, upTo, now, limit)
	if err != nil {
		return nil, err
	}
	reqs := r.requests(a, batch{count: count, evs: evs, from: now.Add(-time.Hour), to: now, test: true})
	res.Posts = len(reqs)
	res.Request, res.ContentType = string(reqs[0].body), reqs[0].contentType
	res.Status, res.Response, err = r.send(ctx, a, reqs[0])
	if err != nil {
		res.Err = err.Error()
	}
	return res, nil
}

// batch is what one check found.
type batch struct {
	count    int
	evs      []events.Event // newest first, up to sampleSize
	from, to time.Time
	test     bool
}

// request is one post to the webhook.
type request struct {
	body        []byte
	contentType string
}

// requests builds the posts for b: one, or with PerMatch one per match (up
// to perMatchLimit, then one saying how many more there were).
func (r *Runner) requests(a *Alert, b batch) []request {
	if !a.PerMatch || len(b.evs) == 0 {
		var newest *events.Event
		if len(b.evs) > 0 {
			newest = &b.evs[0]
		}
		return []request{r.build(a, b, newest, 0, false)}
	}
	shown := b.evs
	if len(shown) > perMatchLimit {
		shown = shown[:perMatchLimit]
	}
	var out []request
	for i := len(shown) - 1; i >= 0; i-- { // oldest first
		out = append(out, r.build(a, b, &shown[i], 0, true))
	}
	if rest := b.count - len(shown); rest > 0 {
		out = append(out, r.build(a, b, nil, rest, true))
	}
	return out
}

// build makes one request. e is the match it's about (nil for none); rest,
// with perMatch, means it's the last post, standing in for rest more matches.
func (r *Runner) build(a *Alert, b batch, e *events.Event, rest int, perMatch bool) request {
	if strings.TrimSpace(a.Body) == "" {
		var p Payload
		switch {
		case perMatch && e != nil:
			p = r.payload(a, batch{count: 1, evs: []events.Event{*e}, from: b.from, to: b.to, test: b.test}, false)
			p.Count = b.count
		case perMatch:
			p = r.payload(a, batch{count: rest, from: b.from, to: b.to, test: b.test}, true)
			p.Count = b.count
		default:
			p = r.payload(a, b, false)
		}
		body, _ := json.Marshal(p)
		return request{body: body, contentType: "application/json"}
	}
	return request{
		body:        []byte(fill(a.Body, r.values(a, b, e, rest), a.BodyFormat)),
		contentType: contentTypes[a.BodyFormat],
	}
}

func location(a *Alert) *time.Location {
	if loc, err := time.LoadLocation(a.Timezone); err == nil {
		return loc
	}
	return time.UTC
}

// viewerURL links to the matching events, if PublicURL is set.
func (r *Runner) viewerURL(a *Alert) string {
	if r.PublicURL == "" {
		return ""
	}
	v := url.Values{"q": {a.Query}}
	if a.GroupName != "" {
		v.Set("group", a.GroupName)
	}
	return strings.TrimRight(r.PublicURL, "/") + "/logs?" + v.Encode()
}

// summary is the one-line description of a check: "SSH failures in Web: 3
// new matches since Dec 11 10:00 CST." With more, it describes the rest of
// the matches after per-match posts. bold marks the search name for Slack.
func summary(a *Alert, count int, from time.Time, more, bold bool) string {
	name, where := a.SearchName, a.Where()
	if bold {
		name, where = "*"+slackEscape.Replace(name)+"*", slackEscape.Replace(where)
	}
	since := from.In(location(a)).Format("Jan 2 15:04 MST")
	var what string
	switch {
	case more:
		what = fmt.Sprintf("…and %d more new matches since %s.", count, since)
	case count == 0:
		what = "no new matches since " + since + "."
	case count == 1:
		what = "1 new match since " + since + "."
	default:
		what = fmt.Sprintf("%d new matches since %s.", count, since)
	}
	s := name + " in " + where + ": " + what
	return s
}

// line renders an event as the viewer shows it.
func line(e events.Event, loc *time.Location) string {
	s := e.ReceivedAt.In(loc).Format("Jan _2 15:04:05") + " " + e.System + " "
	if e.AppName != "" {
		s += e.AppName + ": "
	}
	return s + e.Message
}

// values are the placeholders' values for one request.
func (r *Runner) values(a *Alert, b batch, e *events.Event, rest int) map[string]string {
	loc := location(a)
	v := map[string]string{
		"search": a.SearchName, "group": a.Where(), "query": a.Query, "count": fmt.Sprint(b.count),
		"from": b.from.In(loc).Format("Jan 2 15:04 MST"), "to": b.to.In(loc).Format("Jan 2 15:04 MST"),
		"url": r.viewerURL(a), "text": summary(a, b.count, b.from, false, false),
	}
	if b.test {
		v["text"] = "[Test] " + v["text"]
	}
	if !a.HideMessages {
		var lines []string
		for i := len(b.evs) - 1; i >= 0; i-- {
			lines = append(lines, line(b.evs[i], loc))
		}
		v["messages"] = strings.Join(lines, "\n")
	}
	switch {
	case e != nil:
		v["system"], v["program"], v["source_ip"] = e.System, e.AppName, e.SourceIP
		v["time"] = e.ReceivedAt.In(loc).Format("Jan 2 15:04:05 MST")
		v["severity"], v["facility"] = events.SeverityName(e.Severity), events.FacilityName(e.Facility)
		if !a.HideMessages {
			v["message"] = e.Message
		}
	case rest > 0:
		v["message"] = fmt.Sprintf("…and %d more matches", rest)
	}
	return v
}

// Payload is the standard JSON body posted to the webhook. Text is a
// ready-made message (Slack's incoming webhooks show it); the other fields
// are for programs.
type Payload struct {
	Text   string      `json:"text"`
	Test   bool        `json:"test,omitempty"`
	Alert  AlertInfo   `json:"alert"`
	Count  int         `json:"count"`
	From   string      `json:"from"`
	To     string      `json:"to"`
	Events []EventInfo `json:"events"`
	// More is how many matches aren't in Events.
	More int    `json:"more"`
	URL  string `json:"url,omitempty"`
}

type AlertInfo struct {
	ID      int64  `json:"id"`
	Search  string `json:"search"`
	Query   string `json:"query"`
	Group   string `json:"group"`
	Every   string `json:"every"`
	Trigger string `json:"trigger"`
}

type EventInfo struct {
	ID         int64  `json:"id"`
	ReceivedAt string `json:"received_at"`
	System     string `json:"system"`
	Program    string `json:"program"`
	SourceIP   string `json:"source_ip"`
	Facility   string `json:"facility"`
	Severity   string `json:"severity"`
	Message    string `json:"message"`
}

// slackEscape escapes what Slack's message format reserves.
var slackEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// payload builds the standard body. more marks the closing post of a
// per-match check, standing in for b.count further matches.
func (r *Runner) payload(a *Alert, b batch, more bool) Payload {
	loc := location(a)
	p := Payload{
		Test: b.test,
		Alert: AlertInfo{ID: a.ID, Search: a.SearchName, Query: a.Query, Group: a.Where(),
			Every: strings.TrimPrefix(EveryText(a.EveryMinutes), "every "), Trigger: a.TriggerText()},
		Count:  b.count,
		From:   b.from.In(loc).Format(time.RFC3339),
		To:     b.to.In(loc).Format(time.RFC3339),
		Events: []EventInfo{},
		URL:    r.viewerURL(a),
	}
	for i := len(b.evs) - 1; i >= 0; i-- { // oldest first
		e := b.evs[i]
		p.Events = append(p.Events, EventInfo{
			ID: e.ID, ReceivedAt: e.ReceivedAt.In(loc).Format(time.RFC3339), System: e.System, Program: e.AppName,
			SourceIP: e.SourceIP, Facility: events.FacilityName(e.Facility), Severity: events.SeverityName(e.Severity),
			Message: e.Message,
		})
	}
	if more {
		p.More = b.count
	} else if p.More = b.count - len(p.Events); p.More < 0 {
		p.More = 0
	}

	var t strings.Builder
	if b.test {
		t.WriteString("[Test] ")
	}
	t.WriteString(summary(a, b.count, b.from, more, true))
	if len(b.evs) > 0 {
		shown := b.evs
		if len(shown) > textLines {
			shown = shown[:textLines]
		}
		t.WriteString("\n```")
		for i := len(shown) - 1; i >= 0; i-- { // oldest first
			msg := []rune(line(shown[i], loc))
			if len(msg) > 300 {
				msg = append(msg[:300], '…')
			}
			t.WriteString("\n" + strings.ReplaceAll(slackEscape.Replace(string(msg)), "```", "'''"))
		}
		t.WriteString("\n```")
		if hidden := b.count - len(shown); hidden > 0 {
			fmt.Fprintf(&t, "\n…and %d more.", hidden)
		}
	}
	if p.URL != "" {
		t.WriteString("\n" + p.URL)
	}
	p.Text = t.String()
	return p
}

// send posts req with the alert's headers. It fails unless the webhook
// answers with a 2xx status, returning the status and the start of the
// answer either way.
func (r *Runner) send(ctx context.Context, a *Alert, req request) (status, response string, err error) {
	headers, err := parseHeaders(a.Headers)
	if err != nil {
		return "", "", err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, a.URL, bytes.NewReader(req.body))
	if err != nil {
		return "", "", err
	}
	hr.Header.Set("Content-Type", req.contentType)
	hr.Header.Set("User-Agent", "Cairn-Alerts/1")
	for _, h := range headers {
		hr.Header.Set(h[0], h[1]) // may override Content-Type or User-Agent
	}
	resp, err := r.client.Do(hr)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL is shown beside the error anyway
		}
		return "", "", fmt.Errorf("couldn't reach the webhook: %v", err)
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	response = strings.TrimSpace(string(snippet))
	if resp.StatusCode/100 != 2 {
		msg := response
		if msg != "" {
			msg = ": " + msg
		}
		return resp.Status, response, fmt.Errorf("the webhook answered %s%s", resp.Status, msg)
	}
	return resp.Status, response, nil
}
