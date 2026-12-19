package webapp

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/intakes"
)

const (
	blankFilters = 3    // blank rows for new filters, without the page's script
	maxFilters   = 2000 // rows accepted in one save
)

// filterRow is a filter in the Log Filters form.
type filterRow struct {
	I string // the row's number, in its field names
	intakes.Filter
	Choices []filterIntake
	Blank   bool // a spare row, which the page's script replaces with a button
	Problem bool
}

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
	return s.renderFilters(c, fiber.StatusOK, filters, nil)
}

func (s *Server) renderFilters(c fiber.Ctx, status int, filters []intakes.Filter, problem *intakes.FilterError) error {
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

func (s *Server) saveFilters(c fiber.Ctx) error {
	// Rows are numbered, so each one's checkboxes (sent only when ticked) are
	// known. Removed rows leave gaps.
	n, err := strconv.Atoi(c.FormValue("rows"))
	if err != nil || n < 0 || n > maxFilters {
		return c.Status(fiber.StatusBadRequest).SendString("bad number of filters")
	}
	var filters []intakes.Filter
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
	}
	err = s.intakes.SetFilters(c.Context(), loginOf(c).AccountID, filters)
	var fe *intakes.FilterError
	if errors.As(err, &fe) {
		return s.renderFilters(c, fiber.StatusUnprocessableEntity, filters, fe)
	}
	if err != nil {
		return err
	}
	return saved(c, "/settings/filters", "Log filters saved. They apply to messages arriving from now on.")
}
