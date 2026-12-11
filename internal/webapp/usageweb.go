package webapp

import (
	"fmt"
	"time"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/usage"
)

// usageDays is how many days the usage page charts and ranks systems over.
const usageDays = 30

// Chart geometry, in the SVG's own units; CSS scales it to the page.
const (
	chartW, chartH = 900.0, 180.0
	chartBottom    = 156.0 // bars stand on this line; labels go below
	chartTop       = 14.0  // room for the scale label
)

type chartBar struct {
	X, Y, W, H float64
	Title      string
	Label      string // a date under every seventh bar
	LabelX     float64
	Anchor     string // the label's text-anchor: start, middle or end
	Today      bool
}

type systemRow struct {
	usage.SystemUsage
	URL      string
	Percent  string
	BarWidth float64 // of 100
}

func (s *Server) usagePage(c fiber.Ctx) error {
	l := loginOf(c)
	ctx := c.Context()
	loc := s.location(c)
	now := time.Now()
	st := usage.NewStore(s.db)

	days, err := st.Daily(ctx, l.AccountID, loc, usageDays, now)
	if err != nil {
		return err
	}
	since := days[0].Date
	systems, total, err := st.BySystem(ctx, l.AccountID, since)
	if err != nil {
		return err
	}
	months, err := st.Monthly(ctx, l.AccountID)
	if err != nil {
		return err
	}
	first, err := st.Since(ctx, l.AccountID)
	if err != nil {
		return err
	}

	var peak int64
	for _, d := range days {
		peak = max(peak, d.Bytes)
	}
	slot := chartW / float64(len(days))
	bars := make([]chartBar, len(days))
	for i, d := range days {
		h := 0.0
		if peak > 0 {
			h = (chartBottom - chartTop) * float64(d.Bytes) / float64(peak)
		}
		if d.Bytes > 0 && h < 1.5 {
			h = 1.5 // visible, however small
		}
		b := chartBar{X: float64(i)*slot + slot*0.12, W: slot * 0.76, Y: chartBottom - h, H: h,
			Title: fmt.Sprintf("%s: %s events, %s", d.Date.Format("Mon Jan 2"), commas(d.Events), humanBytes(d.Bytes)),
			Today: i == len(days)-1}
		if (len(days)-1-i)%7 == 0 {
			b.Label, b.LabelX, b.Anchor = d.Date.Format("Jan 2"), float64(i)*slot+slot/2, "middle"
			switch {
			case i == len(days)-1: // flush with the right edge
				b.LabelX, b.Anchor = chartW, "end"
			case b.LabelX < 30:
				b.LabelX, b.Anchor = 0, "start"
			}
		}
		bars[i] = b
	}

	rows := make([]systemRow, len(systems))
	for i, u := range systems {
		r := systemRow{SystemUsage: u, Percent: fmt.Sprintf("%.1f%%", u.Share*100), BarWidth: u.Share * 100}
		if u.Name != "" {
			r.URL = systemEventsURL(u.Name)
		}
		rows[i] = r
	}
	var started string
	if !first.IsZero() && first.After(since) {
		started = first.In(loc).Format("Jan 2, 2006")
	}

	d := settingsData(c, "usage", "Usage")
	d["Days"] = days
	d["Today"] = days[len(days)-1]
	d["Bars"] = bars
	d["Peak"] = humanBytes(peak)
	d["Total"] = total
	d["Systems"] = rows
	d["Months"] = months
	d["Started"] = started
	d["ChartW"], d["ChartH"], d["ChartBottom"], d["LabelY"] = chartW, chartH, chartBottom, chartH-6
	return s.render(c, fiber.StatusOK, "settings_usage", d)
}

// humanBytes formats a size: 512 B, 3.4 KiB, 1.2 GiB.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
