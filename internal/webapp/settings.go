package webapp

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/intakes"
	"cairn/internal/partitions"
)

func settingsData(c fiber.Ctx, menu, title string) fiber.Map {
	return fiber.Map{"Title": title, "Heading": title, "Nav": "settings", "Menu": menu, "Note": c.Query("note")}
}

// ---- profile ----

func (s *Server) profile(c fiber.Ctx) error {
	return s.render(c, fiber.StatusOK, "settings_profile", settingsData(c, "profile", "Your profile"))
}

func (s *Server) saveProfile(c fiber.Ctx) error {
	if err := s.accounts.SetName(c.Context(), loginOf(c).ID, c.FormValue("name")); err != nil {
		d := settingsData(c, "profile", "Your profile")
		d["Problem"] = err.Error()
		return s.render(c, fiber.StatusUnprocessableEntity, "settings_profile", d)
	}
	return saved(c, "/settings/profile", "Profile saved.")
}

// ---- event viewer ----

func (s *Server) viewerSettings(c fiber.Ctx) error {
	return s.render(c, fiber.StatusOK, "settings_viewer", settingsData(c, "viewer", "Event viewer settings"))
}

func (s *Server) saveViewerSettings(c fiber.Ctx) error {
	on := func(k string) bool { return c.FormValue(k) != "" }
	p := loginOf(c).Prefs // keeping the preferences set elsewhere
	p.LinkIPs, p.LinkEmails, p.LinkUUIDs, p.LinkURLs = on("link_ips"), on("link_emails"), on("link_uuids"), on("link_urls")
	p.Favicon = on("favicon")
	if err := s.accounts.SetPrefs(c.Context(), loginOf(c).ID, p); err != nil {
		return err
	}
	return saved(c, "/settings/viewer", "Event viewer settings saved.")
}

// ---- members ----

func (s *Server) members(c fiber.Ctx) error {
	list, err := s.accounts.AccountLogins(c.Context(), loginOf(c).AccountID)
	if err != nil {
		return err
	}
	d := settingsData(c, "members", "Members")
	d["Members"] = list
	d["Loc"] = s.location(c)
	return s.render(c, fiber.StatusOK, "settings_members", d)
}

// ---- intakes ----

type intakeView struct {
	intakes.Intake
	Systems int
	Filters int
	URL     string
	// Status is whether the receiver is listening; Problem marks it isn't.
	Status  string
	Problem bool
	// Unlisted: its retention length is no longer offered.
	Unlisted bool
}

// retentionOffered reports whether months is a listed retention length.
func (s *Server) retentionOffered(months int) bool {
	return slices.Contains(s.opts.RetentionMonths, months)
}

// checkRetention accepts a listed length, or the one the intake already
// has (so saving an intake doesn't change a length no longer offered).
func (s *Server) checkRetention(keep, current int) string {
	if s.retentionOffered(keep) || (current != 0 && keep == current) {
		return ""
	}
	return "Choose how long to keep logs from the list."
}

func (s *Server) intakeViews(c fiber.Ctx) ([]intakeView, error) {
	l := loginOf(c)
	list, err := s.intakes.ForAccount(c.Context(), l.AccountID)
	if err != nil {
		return nil, err
	}
	statuses, err := s.intakes.Statuses(c.Context(), l.AccountID)
	if err != nil {
		return nil, err
	}
	out := make([]intakeView, 0, len(list))
	for _, in := range list {
		v := intakeView{Intake: in, URL: "/settings/intakes/" + strconv.FormatInt(in.ID, 10),
			Unlisted: !s.retentionOffered(in.KeepMonths)}
		v.Status, v.Problem = statuses[in.ID].State(time.Now())
		if err := s.db.QueryRow(c.Context(), `
			SELECT (SELECT count(DISTINCT system_id) FROM syslog_events
			         WHERE intake_id = $1 AND received_at > now() - interval '7 days'),
			       (SELECT count(*) FROM intake_filters WHERE intake_id = $1 AND active)`,
			in.ID).Scan(&v.Systems, &v.Filters); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) intakeList(c fiber.Ctx) error {
	list, err := s.intakeViews(c)
	if err != nil {
		return err
	}
	d := settingsData(c, "intakes", "Intakes")
	d["Intakes"] = list
	d["Host"] = s.receiverHost(c)
	return s.render(c, fiber.StatusOK, "settings_intakes", d)
}

func (s *Server) intake(c fiber.Ctx) (*intakes.Intake, error) {
	in, err := s.intakes.Get(c.Context(), loginOf(c).AccountID, idParam(c, "id"))
	if errors.Is(err, intakes.ErrNotFound) {
		return nil, s.notFound(c, "That intake doesn't exist.")
	}
	return in, err
}

func (s *Server) intakeForm(c fiber.Ctx) error {
	in, err := s.intake(c)
	if in == nil {
		return err
	}
	return s.renderIntakeForm(c, fiber.StatusOK, in, "")
}

func (s *Server) renderIntakeForm(c fiber.Ctx, status int, in *intakes.Intake, problem string) error {
	names, err := s.groups.Names(c.Context(), loginOf(c).AccountID)
	if err != nil {
		return err
	}
	filters, err := s.intakes.Filters(c.Context(), in.AccountID, in.ID)
	if err != nil {
		return err
	}
	active := 0
	for _, f := range filters {
		if f.Active {
			active++
		}
	}
	var gid int64
	if in.GroupID != nil {
		gid = *in.GroupID
	}
	title := "Intake settings"
	if in.ID == 0 {
		title = "New intake"
	}
	d := settingsData(c, "intakes", title)
	d["Intake"] = in
	d["GroupID"] = gid
	d["Groups"] = names
	d["ActiveFilters"] = active
	d["Problem"] = problem
	d["Host"] = s.receiverHost(c)
	d["URL"] = "/settings/intakes/" + strconv.FormatInt(in.ID, 10)
	d["Retention"] = s.opts.RetentionMonths
	d["Unlisted"] = !s.retentionOffered(in.KeepMonths)
	if in.ID != 0 {
		statuses, err := s.intakes.Statuses(c.Context(), in.AccountID)
		if err != nil {
			return err
		}
		d["Status"], d["StatusProblem"] = statuses[in.ID].State(time.Now())
		// Retention as stored, for the intake's length as saved (not as
		// just submitted, if the form is being shown again).
		saved, err := s.intakes.Get(c.Context(), in.AccountID, in.ID)
		if err != nil {
			return err
		}
		r, err := partitions.NewManager(s.db).RetentionFor(c.Context(), in.AccountID, saved.KeepMonths, time.Now())
		if err != nil {
			return err
		}
		d["Stored"] = r
	}
	return s.render(c, status, "settings_intake", d)
}

func (s *Server) newIntakeForm(c fiber.Ctx) error {
	return s.renderIntakeForm(c, fiber.StatusOK, &intakes.Intake{
		AccountID: loginOf(c).AccountID, Protocol: "udp", AutoAdd: true, KeepMonths: s.opts.RetentionMonths[len(s.opts.RetentionMonths)-1],
	}, "")
}

func (s *Server) addIntake(c fiber.Ctx) error {
	l := loginOf(c)
	keep, _ := strconv.Atoi(c.FormValue("keep_months"))
	set := intakes.Settings{
		Name: c.FormValue("name"), AutoAdd: c.FormValue("auto_add") != "",
		GroupID: optionalID(c.FormValue("group")), KeepMonths: keep,
	}
	proto := c.FormValue("protocol")
	var in *intakes.Intake
	var err error
	if msg := s.checkRetention(keep, 0); msg != "" {
		err = &intakes.InvalidError{Msg: msg}
	} else {
		in, err = s.intakes.Add(c.Context(), l.AccountID, proto, set, s.opts.IntakePortLo, s.opts.IntakePortHi)
	}
	if msg, ok := invalid[*intakes.InvalidError](err); ok {
		return s.renderIntakeForm(c, fiber.StatusUnprocessableEntity, &intakes.Intake{
			AccountID: l.AccountID, Name: set.Name, Protocol: proto, AutoAdd: set.AutoAdd,
			GroupID: set.GroupID, KeepMonths: set.KeepMonths,
		}, msg)
	}
	if err != nil {
		return err
	}
	return saved(c, "/settings/intakes", fmt.Sprintf("Intake created: send logs to %s:%d (%s). The receiver starts listening within seconds.",
		s.receiverHost(c), in.Port, strings.ToUpper(in.Protocol)))
}

func (s *Server) removeIntake(c fiber.Ctx) error {
	in, err := s.intake(c)
	if in == nil {
		return err
	}
	if err := s.intakes.Remove(c.Context(), in.AccountID, in.ID); err != nil {
		return err
	}
	return saved(c, "/settings/intakes", fmt.Sprintf("Intake %q deleted. Its logs stay until they expire.", in.Name))
}

func (s *Server) saveIntake(c fiber.Ctx) error {
	in, err := s.intake(c)
	if in == nil {
		return err
	}
	keep, _ := strconv.Atoi(c.FormValue("keep_months"))
	set := intakes.Settings{
		Name: c.FormValue("name"), AutoAdd: c.FormValue("auto_add") != "",
		GroupID: optionalID(c.FormValue("group")), KeepMonths: keep,
	}
	if msg := s.checkRetention(keep, in.KeepMonths); msg != "" {
		err = &intakes.InvalidError{Msg: msg}
	} else {
		err = s.intakes.Update(c.Context(), in.AccountID, in.ID, set)
	}
	if msg, ok := invalid[*intakes.InvalidError](err); ok {
		in.Name, in.AutoAdd, in.GroupID, in.KeepMonths = set.Name, set.AutoAdd, set.GroupID, set.KeepMonths
		return s.renderIntakeForm(c, fiber.StatusUnprocessableEntity, in, msg)
	}
	if err != nil {
		return err
	}
	return saved(c, "/settings/intakes", "Intake saved. The receiver applies changes within seconds.")
}

// filterRows is how many blank rows the filter form offers for new filters.
const filterRows = 3

func (s *Server) filtersForm(c fiber.Ctx) error {
	in, err := s.intake(c)
	if in == nil {
		return err
	}
	filters, err := s.intakes.Filters(c.Context(), in.AccountID, in.ID)
	if err != nil {
		return err
	}
	return s.renderFilters(c, fiber.StatusOK, in, filters, nil)
}

func (s *Server) renderFilters(c fiber.Ctx, status int, in *intakes.Intake, filters []intakes.Filter, problem *intakes.FilterError) error {
	rows := append([]intakes.Filter(nil), filters...)
	for i := 0; i < filterRows; i++ {
		rows = append(rows, intakes.Filter{Active: true})
	}
	d := settingsData(c, "intakes", "Log filters")
	d["Intake"] = in
	d["Rows"] = rows
	d["URL"] = "/settings/intakes/" + strconv.FormatInt(in.ID, 10)
	if problem != nil {
		d["Problem"] = problem.Msg
		d["ProblemRow"] = problem.Index
	} else {
		d["ProblemRow"] = -1
	}
	return s.render(c, status, "settings_filters", d)
}

func (s *Server) saveFilters(c fiber.Ctx) error {
	in, err := s.intake(c)
	if in == nil {
		return err
	}
	// Rows are numbered so checkboxes (sent only when ticked) line up.
	n, _ := strconv.Atoi(c.FormValue("rows"))
	var filters []intakes.Filter
	for i := 0; i < n && i < 500; i++ {
		k := strconv.Itoa(i)
		filters = append(filters, intakes.Filter{
			Pattern:     c.FormValue("pattern" + k),
			Regex:       c.FormValue("kind"+k) == "regex",
			Description: c.FormValue("description" + k),
			Active:      c.FormValue("active"+k) != "",
		})
	}
	err = s.intakes.SetFilters(c.Context(), in.AccountID, in.ID, filters)
	var fe *intakes.FilterError
	if errors.As(err, &fe) {
		return s.renderFilters(c, fiber.StatusUnprocessableEntity, in, filters, fe)
	}
	if err != nil {
		return err
	}
	return saved(c, "/settings/intakes/"+strconv.FormatInt(in.ID, 10)+"/filters", "Log filters saved. They apply to messages arriving from now on.")
}

// ---- add systems ----

// receiverHost is the address senders should use: the configured one, or
// else the host this page was requested from.
func (s *Server) receiverHost(c fiber.Ctx) string {
	if s.opts.ReceiverHost != "" {
		return s.opts.ReceiverHost
	}
	return c.Hostname()
}

func (s *Server) setup(c fiber.Ctx) error {
	list, err := s.intakeViews(c)
	if err != nil {
		return err
	}
	return s.render(c, fiber.StatusOK, "setup", fiber.Map{
		"Title": "Add systems", "Heading": "Add systems", "Nav": "dashboard",
		"Intakes": list, "Host": s.receiverHost(c),
	})
}
