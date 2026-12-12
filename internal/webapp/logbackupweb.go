package webapp

import (
	"fmt"
	"time"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/logbackup"
)

const backupsURL = "/settings/backups"

// backupForm is the settings form's fields, for showing it again.
type backupForm struct {
	Endpoint, Region, Bucket, AccessKeyID, Prefix string
	SecretSaved                                   bool
}

func formOf(c *logbackup.Config) backupForm {
	if c == nil {
		return backupForm{Region: "auto", Prefix: "cairn/logs/"}
	}
	return backupForm{Endpoint: c.Endpoint, Region: c.Region, Bucket: c.Bucket, AccessKeyID: c.AccessKeyID, Prefix: c.Prefix, SecretSaved: true}
}

type backupDay struct {
	logbackup.Day
	Label, Uploaded, Size string
}

func (s *Server) logBackups(c fiber.Ctx) error {
	return s.renderBackups(c, fiber.StatusOK, nil, "", nil)
}

// renderBackups shows the page; form, problem and test are set when
// showing a submitted form again.
func (s *Server) renderBackups(c fiber.Ctx, status int, form *backupForm, problem string, test fiber.Map) error {
	ctx := c.Context()
	l := loginOf(c)
	loc := s.location(c)
	store := logbackup.NewStore(s.db)
	cfg, err := store.Get(ctx, l.AccountID)
	if err != nil {
		return err
	}
	d := settingsData(c, "backups", "Log backups")
	f := formOf(cfg)
	if form != nil {
		form.SecretSaved = cfg != nil
		f = *form
	}
	d["Form"], d["Config"], d["Problem"], d["Test"] = f, cfg, problem, test
	if cfg == nil {
		return s.render(c, status, "settings_backups", d)
	}

	days, err := store.Days(ctx, l.AccountID, 30)
	if err != nil {
		return err
	}
	rows := make([]backupDay, len(days))
	for i, dy := range days {
		r := backupDay{Day: dy, Label: dy.Day.Format("Mon, Jan 2, 2006")}
		if dy.UploadedAt != nil {
			r.Uploaded = formatTime(*dy.UploadedAt, loc)
			r.Size = humanBytes(dy.Bytes)
		}
		rows[i] = r
		if dy.UploadedAt == nil && dy.Error != "" && d["Failure"] == nil {
			retry := dy.AttemptedAt.Add(time.Duration(min(dy.Attempts, 12)) * 5 * time.Minute)
			d["Failure"] = fiber.Map{"Day": r.Label, "Error": dy.Error, "When": formatTime(*dy.AttemptedAt, loc),
				"Retry": formatTime(retry, loc), "Attempts": dy.Attempts}
		}
	}
	d["Days"] = rows

	pending, err := store.Pending(ctx, cfg)
	if err != nil {
		return err
	}
	d["Pending"] = pending
	// The next day to finish: today (UTC), uploaded two hours after it ends.
	today := time.Now().UTC().Truncate(24 * time.Hour)
	next := today
	if cfg.FirstDay.After(today) {
		next = cfg.FirstDay
	}
	d["NextDay"] = next.Format("Jan 2")
	d["NextAt"] = formatTime(next.AddDate(0, 0, 1).Add(logbackup.Delay), loc)
	d["FirstDay"] = cfg.FirstDay.Format("Jan 2, 2006")

	oldest, err := store.OldestStored(ctx, l.AccountID)
	if err != nil {
		return err
	}
	if !oldest.IsZero() && oldest.Before(cfg.FirstDay) {
		n := int(cfg.FirstDay.Sub(oldest).Hours() / 24)
		d["Backfill"] = fiber.Map{"Days": n, "From": oldest.Format("Jan 2, 2006"), "Plural": n != 1}
	}
	return s.render(c, status, "settings_backups", d)
}

func (s *Server) saveLogBackups(c fiber.Ctx) error {
	ctx := c.Context()
	l := loginOf(c)
	cfg := logbackup.Config{
		AccountID: l.AccountID, Endpoint: c.FormValue("endpoint"), Region: c.FormValue("region"), Bucket: c.FormValue("bucket"),
		AccessKeyID: c.FormValue("access_key_id"), SecretAccessKey: c.FormValue("secret_access_key"), Prefix: c.FormValue("prefix"),
	}
	err := cfg.Check()
	form := backupForm{Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket, AccessKeyID: cfg.AccessKeyID, Prefix: cfg.Prefix}
	if err != nil {
		return s.renderBackups(c, fiber.StatusUnprocessableEntity, &form, err.Error(), nil)
	}
	store := logbackup.NewStore(s.db)
	if cfg.SecretAccessKey == "" {
		old, err := store.Get(ctx, l.AccountID)
		if err != nil {
			return err
		}
		if old == nil {
			return s.renderBackups(c, fiber.StatusUnprocessableEntity, &form, "Enter the secret access key.", nil)
		}
		cfg.SecretAccessKey = old.SecretAccessKey
		// Again, now that the ID can be compared with the saved secret.
		if err := cfg.Check(); err != nil {
			return s.renderBackups(c, fiber.StatusUnprocessableEntity, &form, err.Error(), nil)
		}
	}

	if c.FormValue("action") == "test" {
		name, err := logbackup.TestConnection(ctx, cfg)
		test := fiber.Map{"Object": name}
		if err != nil {
			test["Err"] = err.Error()
		}
		return s.renderBackups(c, fiber.StatusOK, &form, "", test)
	}
	old, err := store.Get(ctx, l.AccountID)
	if err != nil {
		return err
	}
	if err := store.Save(ctx, cfg); err != nil {
		return err
	}
	note := "Log backups saved. Today's logs will be uploaded after it ends (UTC)."
	if old != nil && old.SameDestination(cfg) {
		note = "Log backup settings saved."
	} else if old != nil {
		note = "Log backups saved. With a new bucket or prefix, uploads start afresh from today."
	}
	return saved(c, backupsURL, note)
}

func (s *Server) backfillLogBackups(c fiber.Ctx) error {
	from, err := logbackup.NewStore(s.db).Backfill(c.Context(), loginOf(c).AccountID)
	if err != nil {
		return err
	}
	if from.IsZero() {
		return saved(c, backupsURL, "No stored logs to back up.")
	}
	return saved(c, backupsURL, fmt.Sprintf("Backing up stored logs from %s onward; this can take a few minutes.", from.Format("Jan 2")))
}

func (s *Server) setLogBackupsActive(active bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		if err := logbackup.NewStore(s.db).SetActive(c.Context(), loginOf(c).AccountID, active); err != nil {
			return err
		}
		if active {
			return saved(c, backupsURL, "Log backups resumed. Days missed while paused will be uploaded if their logs are still stored.")
		}
		return saved(c, backupsURL, "Log backups paused.")
	}
}

func (s *Server) removeLogBackups(c fiber.Ctx) error {
	if err := logbackup.NewStore(s.db).Remove(c.Context(), loginOf(c).AccountID); err != nil {
		return err
	}
	return saved(c, backupsURL, "Log backups turned off. Files already uploaded are still in the bucket.")
}
