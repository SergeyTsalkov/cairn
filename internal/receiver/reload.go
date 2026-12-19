package receiver

import (
	"context"
	"log"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"cairn/internal/deletions"
	"cairn/internal/intakes"
)

// reloadEvery is how often intakes are re-read even without a notification,
// in case one was missed (e.g. while the listening connection was down).
var reloadEvery = 5 * time.Minute

type reloadCounts struct{ configured, listening int }

// reload brings the running intakes in line with the database: new intakes
// start listening, removed ones stop, and changed settings and filters take
// effect for the next message. Intakes that failed to listen are retried.
func (r *Receiver) reload(ctx context.Context) (reloadCounts, error) {
	var n reloadCounts
	st := intakes.NewStore(r.db)
	list, err := st.List(ctx, "")
	if err != nil {
		return n, err
	}
	filters, err := st.ActiveFilters(ctx)
	if err != nil {
		return n, err
	}
	n.configured = len(list)

	// Tell the webapp which intakes are listening, once the lock is released.
	var report []intakes.Status
	defer func() {
		if err := st.ReportStatus(ctx, report); err != nil && ctx.Err() == nil {
			log.Printf("reporting intake status: %v", err)
		}
	}()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return n, nil
	}
	want := map[int64]bool{}
	for _, it := range list {
		want[it.ID] = true
		m, err := intakes.Compile(filters[it.ID])
		if err != nil {
			// Filters are checked when saved, so this means a filter written
			// some other way; ignore them rather than drop the intake.
			log.Printf("intake %s (%s): ignoring its log filters: %v", it.Listen(), it.Name, err)
			m = nil
		}
		cfg := &intakeConfig{Intake: it, filter: m}

		in := r.intakes[it.ID]
		if in != nil && in.listen != it.Listen() {
			// Moved to another port: stop and start again.
			r.retire(in)
			in = nil
		}
		if in != nil {
			if old := in.settings(); describe(old) != describe(cfg) {
				log.Printf("intake %s updated: %s", in.listen, describe(cfg))
			}
			in.cfg.Store(cfg)
			n.listening++
			continue
		}
		in = &intake{id: it.ID, listen: it.Listen()}
		in.cfg.Store(cfg)
		if err := r.listen(in); err != nil {
			// One bad intake (e.g. port taken) shouldn't stop the others.
			if r.failing[it.ID] != err.Error() {
				log.Printf("intake %s (%s, account %q) can't listen: %v", it.Listen(), it.Name, it.AccountName, err)
				r.failing[it.ID] = err.Error()
			}
			continue
		}
		delete(r.failing, it.ID)
		r.intakes[it.ID] = in
		n.listening++
		log.Printf("listening on %s: %s", in.listen, describe(cfg))
	}
	for id, in := range r.intakes {
		if !want[id] {
			log.Printf("intake %s (%s) removed; no longer listening", in.listen, in.settings().Name)
			r.retire(in)
		}
	}
	for id := range r.failing {
		if !want[id] {
			delete(r.failing, id)
		}
	}
	for _, it := range list {
		if _, ok := r.intakes[it.ID]; ok {
			report = append(report, intakes.Status{IntakeID: it.ID, Listening: true})
		} else {
			report = append(report, intakes.Status{IntakeID: it.ID, Error: r.failing[it.ID]})
		}
	}
	return n, nil
}

// retire stops an intake. Its last counts are logged with the next stats.
// Call with r.mu held.
func (r *Receiver) retire(in *intake) {
	in.stop()
	delete(r.intakes, in.id)
	r.retired = append(r.retired, in)
}

func describe(c *intakeConfig) string {
	s := c.Name + ", account " + `"` + c.AccountName + `"` + ", keep " + itoa(c.KeepMonths) + " months"
	if c.AutoAdd {
		s += ", auto-add"
		if c.GroupName != "" {
			s += " into " + `"` + c.GroupName + `"`
		}
	} else {
		s += ", known systems only"
	}
	if c.filter != nil {
		s += ", log filters on"
	}
	return s
}

func itoa(n int) string { return strconv.Itoa(n) }

// follow reloads intakes when the webapp or cairnctl announces a change, and
// every reloadEvery regardless.
func (r *Receiver) follow(ctx context.Context) {
	changed := make(chan struct{}, 1)
	go r.listenForChanges(ctx, changed)
	tick := time.NewTicker(reloadEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-tick.C:
		}
		if _, err := r.reload(ctx); err != nil && ctx.Err() == nil {
			log.Printf("reloading intakes: %v", err)
		}
	}
}

// listenForChanges holds a connection listening for intake changes, and
// reconnects if it drops. Each connect also triggers a reload, to catch
// changes made before it was listening: at startup, between the first load
// and LISTEN, or while disconnected.
func (r *Receiver) listenForChanges(ctx context.Context, changed chan<- struct{}) {
	poke := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	backoff := time.Second
	for ctx.Err() == nil {
		err := func() error {
			conn, err := pgx.ConnectConfig(ctx, r.db.Config().ConnConfig.Copy())
			if err != nil {
				return err
			}
			defer conn.Close(context.Background())
			for _, ch := range []string{intakes.ChangedChannel, deletions.SystemDeletedChannel} {
				if _, err := conn.Exec(ctx, "LISTEN "+ch); err != nil {
					return err
				}
			}
			backoff = time.Second
			poke()
			// Removals made while not listening are caught by the writer's
			// periodic cache refresh; this makes it sooner.
			r.forgetSystems()
			for {
				n, err := conn.WaitForNotification(ctx)
				if err != nil {
					return err
				}
				if n.Channel == deletions.SystemDeletedChannel {
					id, err := strconv.ParseInt(n.Payload, 10, 64)
					if err != nil {
						r.forgetSystems()
						continue
					}
					select {
					case r.forget <- id:
					default: // a flood of removals: start the cache afresh
						r.forgetSystems()
					}
					continue
				}
				poke()
			}
		}()
		if ctx.Err() != nil {
			return
		}
		log.Printf("listening for intake changes: %v; retrying in %s", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// forgetSystems asks the writer to drop its whole cache of system IDs.
func (r *Receiver) forgetSystems() {
	select {
	case r.forgetAll <- struct{}{}:
	default: // already asked
	}
}
