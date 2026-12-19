package webapp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/events"
	"cairn/internal/intakes"
)

const (
	blankFilters = 3    // blank rows for new filters, without the page's script
	maxFilters   = 2000 // rows accepted in one save

	testPeriod  = 24 * time.Hour // how far back Test looks
	testSamples = 20             // matching lines it shows
	testLineLen = 500            // characters shown of each
)

// testTime is how long a Test may read for. A busy account's day can be
// millions of messages; it then reports on the newest.
var testTime = 5 * time.Second

// filterRow is a filter in the Log Filters form.
type filterRow struct {
	I string // the row's number, in its field names
	intakes.Filter
	Choices []filterIntake
	Blank   bool // a spare row, which the page's script replaces with a button
	Problem bool
	Test    *filterTest // the result, if this filter was just tested
}

// filterTest is what a filter would have dropped, of the messages stored in
// the last day.
type filterTest struct {
	Error            string // if set, nothing was tested
	Matched, Checked int64
	Since            string // if it ran out of time: the oldest message checked
	Lines            []testLine
}

type testLine struct{ Time, Text string }

type filterIntake struct {
	ID   int64
	Name string
	Addr string // "udp/15514"
	On   bool
}

// Scope says which intakes the filter applies to.
func (r filterRow) Scope() string {
	if r.AllIntakes {
		return "All intakes"
	}
	var names []string
	for _, c := range r.Choices {
		if c.On {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return "No intakes"
	}
	return strings.Join(names, ", ")
}

func (s *Server) filtersForm(c fiber.Ctx) error {
	filters, err := s.intakes.Filters(c.Context(), loginOf(c).AccountID)
	if err != nil {
		return err
	}
	return s.renderFilters(c, fiber.StatusOK, filters, nil, 0, nil)
}

// renderFilters shows the form. test, if not nil, is the result of testing
// the filter at index tested.
func (s *Server) renderFilters(c fiber.Ctx, status int, filters []intakes.Filter, problem *intakes.FilterError, tested int, test *filterTest) error {
	list, err := s.intakes.ForAccount(c.Context(), loginOf(c).AccountID)
	if err != nil {
		return err
	}
	row := func(i string, f intakes.Filter) filterRow {
		r := filterRow{I: i, Filter: f}
		for _, in := range list {
			r.Choices = append(r.Choices, filterIntake{in.ID, in.Name, in.Listen(), slices.Contains(f.Intakes, in.ID)})
		}
		return r
	}
	blank := intakes.Filter{Active: true, AllIntakes: true}
	var rows []filterRow
	for i, f := range filters {
		r := row(strconv.Itoa(i), f)
		r.Problem = problem != nil && problem.Index == i
		if i == tested {
			r.Test = test
		}
		rows = append(rows, r)
	}
	for range blankFilters {
		r := row(strconv.Itoa(len(rows)), blank)
		r.Blank = true
		rows = append(rows, r)
	}
	d := settingsData(c, "filters", "Log filters")
	d["Rows"] = rows
	d["NewRow"] = row("NEW", blank) // copied by the page's script
	if problem != nil {
		d["Problem"] = fmt.Sprintf("Filter %d: %s. Nothing was saved.", problem.Index+1, problem.Msg)
	}
	return s.render(c, status, "settings_filters", d)
}

// readFilters reads the submitted form, skipping rows with a blank pattern.
// rows has each filter's row number. ok is false if the form isn't valid.
func readFilters(c fiber.Ctx) (filters []intakes.Filter, rows []int, ok bool) {
	// Rows are numbered, so each one's checkboxes (sent only when ticked) are
	// known. Removed rows leave gaps.
	n, err := strconv.Atoi(c.FormValue("rows"))
	if err != nil || n < 0 || n > maxFilters {
		return nil, nil, false
	}
	for i := range n {
		k := strconv.Itoa(i)
		pattern := c.FormValue("pattern" + k)
		if strings.TrimSpace(pattern) == "" {
			continue
		}
		filters = append(filters, intakes.Filter{
			Pattern:     pattern,
			Regex:       c.FormValue("kind"+k) == "regex",
			Description: c.FormValue("description" + k),
			Active:      c.FormValue("active"+k) != "",
			AllIntakes:  c.FormValue("all"+k) != "",
			Intakes:     formIDs(c, "intake"+k),
		})
		rows = append(rows, i)
	}
	return filters, rows, true
}

func (s *Server) saveFilters(c fiber.Ctx) error {
	filters, _, ok := readFilters(c)
	if !ok {
		return c.Status(fiber.StatusBadRequest).SendString("bad number of filters")
	}
	err := s.intakes.SetFilters(c.Context(), loginOf(c).AccountID, filters)
	var fe *intakes.FilterError
	if errors.As(err, &fe) {
		return s.renderFilters(c, fiber.StatusUnprocessableEntity, filters, fe, 0, nil)
	}
	if err != nil {
		return err
	}
	return saved(c, "/settings/filters", "Log filters saved. They apply to messages arriving from now on.")
}

// testFilter shows what one filter in the form, saved or not, would have
// dropped. Nothing is saved. The page's script asks for just the result
// (part); otherwise it's shown in the form, as it was submitted.
func (s *Server) testFilter(c fiber.Ctx) error {
	filters, rows, ok := readFilters(c)
	row, err := strconv.Atoi(c.FormValue("test"))
	if !ok || err != nil {
		return c.Status(fiber.StatusBadRequest).SendString("bad filter to test")
	}
	i := slices.Index(rows, row)
	var test *filterTest
	if i < 0 {
		test = &filterTest{Error: "Enter a filter to test."}
	} else if test, err = s.runFilterTest(c, filters[i]); err != nil {
		return err
	}
	if c.FormValue("part") != "" {
		return s.renderPart(c, fiber.StatusOK, "settings_filters", "filtertest", fiber.Map{"Test": test})
	}
	return s.renderFilters(c, fiber.StatusOK, filters, nil, i, test)
}

func (s *Server) runFilterTest(c fiber.Ctx, f intakes.Filter) (*filterTest, error) {
	if msg := f.Check(); msg != "" {
		return &filterTest{Error: "Can't use this filter: " + msg + "."}, nil
	}
	if !f.AllIntakes && len(f.Intakes) == 0 {
		return &filterTest{Error: "This filter doesn't apply to any intake, so it drops nothing."}, nil
	}
	f.Active = true // an inactive filter can be tested before it's turned on
	m, err := intakes.Compile([]intakes.Filter{f})
	if err != nil {
		return nil, err
	}
	only := f.Intakes
	if f.AllIntakes {
		only = nil
	}
	loc := s.location(c)
	t := &filterTest{}
	now := time.Now()
	deadline := now.Add(testTime)
	var oldest time.Time
	stopped := false
	// The context stops a slow query; the check in the loop stops between
	// messages, which is the usual way and keeps the connection.
	ctx, cancel := context.WithTimeout(c.Context(), testTime+time.Second)
	defer cancel()
	err = events.NewStore(s.db).Scan(ctx, loginOf(c).AccountID, only, now.Add(-testPeriod), now, func(e events.Event) bool {
		t.Checked++
		oldest = e.ReceivedAt
		if line := intakes.Line(e.System, e.AppName, e.Message); m.Match(line) {
			t.Matched++
			if len(t.Lines) < testSamples {
				if r := []rune(line); len(r) > testLineLen {
					line = string(r[:testLineLen]) + "…"
				}
				t.Lines = append(t.Lines, testLine{e.ReceivedAt.In(loc).Format("Jan 02 15:04:05"), line})
			}
		}
		stopped = t.Checked%1000 == 0 && time.Now().After(deadline)
		return !stopped
	})
	if err != nil {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, err
		}
		if t.Checked == 0 {
			return &filterTest{Error: "Reading the last day's messages took too long. Try again in a moment."}, nil
		}
		stopped = true
	}
	if stopped {
		t.Since = oldest.In(loc).Format("Jan 2, 15:04")
	}
	return t, nil
}
