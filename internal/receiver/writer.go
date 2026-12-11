package receiver

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"cairn/internal/events"
	"cairn/internal/partitions"
	"cairn/internal/syslog"
)

type sysKey struct {
	accountID int64
	name      string
}

type ipKey struct {
	systemID int64
	ip       netip.Addr
}

// writer is the single goroutine that resolves systems and inserts events.
// Its caches need no locks because only it touches them.
type writer struct {
	r       *Receiver
	systems map[sysKey]int64
	unknown map[sysKey]time.Time // auto_add=false misses, re-checked after a minute
	ips     map[ipKey]bool
	seen    map[int64]time.Time // last_seen_at last written
	pending map[int64]time.Time // last_seen_at to write at next flush
	batch   []row
	dbDown  bool
}

func newWriter(r *Receiver) *writer {
	return &writer{
		r:       r,
		systems: map[sysKey]int64{},
		unknown: map[sysKey]time.Time{},
		ips:     map[ipKey]bool{},
		seen:    map[int64]time.Time{},
		pending: map[int64]time.Time{},
	}
}

var copyColumns = []string{
	"received_at", "keep_months", "account_id", "intake_id", "system_id", "source_ip", "source_port",
	"raw_header", "raw_full", "facility", "severity", "syslog_version", "event_time",
	"hostname", "app_name", "procid", "msgid", "structured_data", "message",
}

type row struct {
	in     *intake
	cfg    *intakeConfig
	values []any
	// For usage counts.
	systemID int64
	hour     time.Time
	bytes    int
}

func (w *writer) run() {
	defer close(w.r.flushed)
	tick := time.NewTicker(w.r.opts.FlushInterval)
	defer tick.Stop()
	refresh := time.NewTicker(systemCacheRefresh)
	defer refresh.Stop()
	for {
		select {
		case id := <-w.r.forget:
			w.forget(id)
		case <-w.r.forgetAll:
			w.forgetAll()
		case <-refresh.C:
			w.forgetAll()
		case ev, ok := <-w.r.events:
			if !ok {
				w.flush()
				return
			}
			w.add(ev)
			if len(w.batch) >= w.r.opts.BatchSize {
				w.flush()
			}
		case <-tick.C:
			w.flush()
		}
	}
}

// opCtx bounds a single database operation.
func opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 30*time.Second)
}

// retry runs fn until it succeeds or fails while the database is reachable
// (a problem with the data, not the connection, so retrying won't help).
// While the database is down it waits, which backs up the listeners.
func (w *writer) retry(what string, fn func(ctx context.Context) error) error {
	for {
		ctx, cancel := opCtx()
		err := fn(ctx)
		cancel()
		if err == nil {
			if w.dbDown {
				log.Print("database is back; resuming")
				w.dbDown = false
			}
			return nil
		}
		pctx, pcancel := context.WithTimeout(context.Background(), 5*time.Second)
		pingErr := w.r.db.Ping(pctx)
		pcancel()
		if pingErr == nil {
			return err
		}
		if !w.dbDown {
			log.Printf("database unavailable during %s (%v); holding %d events and retrying",
				what, pingErr, len(w.batch))
			w.dbDown = true
		}
		time.Sleep(2 * time.Second)
	}
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return syslog.Clean(s)
}

func (w *writer) add(ev event) {
	m := ev.msg
	systemID, ok := w.resolveSystem(ev)
	if !ok {
		return
	}
	var eventTime any
	if !m.Timestamp.IsZero() {
		eventTime = m.Timestamp
	}
	var sd any
	if len(m.StructuredData) > 0 {
		for id, params := range m.StructuredData {
			clean := make(map[string]string, len(params))
			for k, v := range params {
				clean[syslog.Clean(k)] = syslog.Clean(v)
			}
			delete(m.StructuredData, id)
			m.StructuredData[syslog.Clean(id)] = clean
		}
		sd, _ = json.Marshal(m.StructuredData)
	}
	addr := ev.src.Addr().Unmap()
	message := syslog.Clean(m.Message)
	header, full := syslog.SplitRaw(ev.raw, message)
	size := len(header) + len(message) // the original as stored
	if full != nil {
		size = len(*full)
	}
	w.batch = append(w.batch, row{in: ev.in, cfg: ev.cfg, systemID: systemID,
		hour: ev.received.UTC().Truncate(time.Hour), bytes: size, values: []any{
			ev.received, int32(ev.cfg.KeepMonths), ev.cfg.AccountID, ev.cfg.ID, systemID,
			netip.PrefixFrom(addr, addr.BitLen()), int32(ev.src.Port()),
			header, full, int16(m.Facility), int16(m.Severity), int16(m.Version), eventTime,
			nullable(m.Hostname), nullable(m.AppName), nullable(m.ProcID), nullable(m.MsgID), sd,
			message,
		}})
	if last, ok := w.pending[systemID]; !ok || ev.received.After(last) {
		w.pending[systemID] = ev.received
	}
}

// systemName is the message's hostname, lowercased (hostnames are
// case-insensitive), or the source IP if the message names no host.
func systemName(m *syslog.Message, src netip.AddrPort) string {
	if h := strings.ToLower(syslog.Clean(m.Hostname)); h != "" {
		return h
	}
	return src.Addr().Unmap().String()
}

// resolveSystem finds or creates the event's system. ok is false if the
// event should be dropped.
func (w *writer) resolveSystem(ev event) (int64, bool) {
	in, cfg := ev.in, ev.cfg
	key := sysKey{cfg.AccountID, systemName(ev.msg, ev.src)}
	id, ok := w.systems[key]
	if !ok {
		if t, miss := w.unknown[key]; miss && time.Since(t) < time.Minute && !cfg.AutoAdd {
			in.unknown.Add(1)
			return 0, false
		}
		var created bool
		err := w.retry("system lookup", func(ctx context.Context) error {
			var err error
			id, created, err = w.lookupOrCreate(ctx, cfg, key.name)
			return err
		})
		if err != nil {
			log.Printf("resolving system %q for %s: %v", key.name, in.listen, err)
			in.failed.Add(1)
			return 0, false
		}
		if id == 0 {
			w.unknown[key] = time.Now()
			in.unknown.Add(1)
			return 0, false
		}
		delete(w.unknown, key)
		w.systems[key] = id
		if created {
			log.Printf("new system %q in account %q (via %s)", key.name, cfg.AccountName, in.listen)
		}
	}

	ik := ipKey{id, ev.src.Addr().Unmap()}
	if !w.ips[ik] {
		err := w.retry("system IP", func(ctx context.Context) error {
			_, err := w.r.db.Exec(ctx,
				`INSERT INTO system_ip (system_id, ip) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
				id, netip.PrefixFrom(ik.ip, ik.ip.BitLen()))
			return err
		})
		if err != nil {
			log.Printf("recording IP %s for system %d: %v", ik.ip, id, err)
		} else {
			w.ips[ik] = true
		}
	}
	return id, true
}

// lookupOrCreate returns the system's id, or 0 if it doesn't exist and the
// intake doesn't auto-add. A newly created system joins the intake's group.
func (w *writer) lookupOrCreate(ctx context.Context, in *intakeConfig, name string) (int64, bool, error) {
	var id int64
	err := w.r.db.QueryRow(ctx, `SELECT id FROM systems WHERE account_id = $1 AND name = $2`,
		in.AccountID, name).Scan(&id)
	if err == nil {
		return id, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, err
	}
	if !in.AutoAdd {
		return 0, false, nil
	}
	var created bool
	err = pgx.BeginFunc(ctx, w.r.db, func(tx pgx.Tx) error {
		// The no-op update makes RETURNING work when the row already exists;
		// xmax = 0 tells a fresh insert from that.
		if err := tx.QueryRow(ctx, `
			INSERT INTO systems (account_id, name) VALUES ($1, $2)
			ON CONFLICT (account_id, name) DO UPDATE SET name = EXCLUDED.name
			RETURNING id, xmax = 0`, in.AccountID, name).Scan(&id, &created); err != nil {
			return err
		}
		if created && in.GroupID != nil {
			_, err := tx.Exec(ctx, `
				INSERT INTO group_system (account_id, group_id, system_id) VALUES ($1, $2, $3)
				ON CONFLICT DO NOTHING`, in.AccountID, *in.GroupID, id)
			return err
		}
		return nil
	})
	return id, created, err
}

func (w *writer) flush() {
	if len(w.batch) > 0 {
		w.insert(w.batch)
		w.notify(w.batch)
		w.batch = w.batch[:0]
	}
	w.writeLastSeen()
}

// notify tells live viewers that new events are stored. It's best effort: if
// it fails, viewers still catch up on their next periodic check.
func (w *writer) notify(batch []row) {
	seen := map[int64]bool{}
	var ids []string
	for _, r := range batch {
		if !seen[r.cfg.AccountID] {
			seen[r.cfg.AccountID] = true
			ids = append(ids, strconv.FormatInt(r.cfg.AccountID, 10))
		}
	}
	ctx, cancel := opCtx()
	defer cancel()
	if _, err := w.r.db.Exec(ctx, `SELECT pg_notify($1, $2)`, events.NotifyChannel, strings.Join(ids, ",")); err != nil {
		log.Printf("notifying live viewers: %v", err)
	}
}

func (w *writer) insert(batch []row) {
	// Make sure every (month, keep_months) partition the batch needs exists.
	type pk struct {
		month time.Time
		keep  int
	}
	need := map[pk]bool{}
	for _, r := range batch {
		need[pk{partitions.MonthStart(r.values[0].(time.Time)), r.cfg.KeepMonths}] = true
	}
	for p := range need {
		err := w.retry("partition creation", func(ctx context.Context) error {
			return w.r.parts.Ensure(ctx, p.month, p.keep)
		})
		if err != nil {
			log.Printf("creating partition for %s keep=%d: %v", p.month.Format("2006-01"), p.keep, err)
		}
	}

	err := w.retry("insert", func(ctx context.Context) error { return w.copy(ctx, batch) })
	if err == nil {
		for _, r := range batch {
			r.in.stored.Add(1)
		}
		return
	}
	// The database is up but rejected the batch: insert row by row so one
	// bad row doesn't cost the rest.
	log.Printf("batch insert failed (%v); retrying %d rows individually", err, len(batch))
	for _, r := range batch {
		err := w.retry("insert", func(ctx context.Context) error { return w.copy(ctx, []row{r}) })
		if err != nil {
			log.Printf("dropping event from %s: %v", r.in.listen, err)
			r.in.failed.Add(1)
		} else {
			r.in.stored.Add(1)
		}
	}
}

// copy stores the batch and adds it to the usage counts, together, so a
// retried batch is never counted twice.
func (w *writer) copy(ctx context.Context, batch []row) error {
	type uk struct {
		account, system int64
		hour            time.Time
	}
	usage := map[uk][2]int64{}
	for _, r := range batch {
		k := uk{r.cfg.AccountID, r.systemID, r.hour}
		u := usage[k]
		usage[k] = [2]int64{u[0] + 1, u[1] + int64(r.bytes)}
	}
	var accounts, systems, events, bytes []int64
	var hours []time.Time
	for k, u := range usage {
		accounts, systems, hours = append(accounts, k.account), append(systems, k.system), append(hours, k.hour)
		events, bytes = append(events, u[0]), append(bytes, u[1])
	}
	return pgx.BeginFunc(ctx, w.r.db, func(tx pgx.Tx) error {
		_, err := tx.CopyFrom(ctx, pgx.Identifier{"syslog_events"}, copyColumns,
			pgx.CopyFromSlice(len(batch), func(i int) ([]any, error) { return batch[i].values, nil }))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO usage_hourly (account_id, system_id, hour, events, bytes)
			SELECT * FROM unnest($1::bigint[], $2::bigint[], $3::timestamptz[], $4::bigint[], $5::bigint[])
			ON CONFLICT (account_id, hour, system_id) DO UPDATE
			   SET events = usage_hourly.events + excluded.events, bytes = usage_hourly.bytes + excluded.bytes`,
			accounts, systems, hours, events, bytes)
		return err
	})
}

// writeLastSeen updates systems.last_seen_at, at most once a minute per system.
func (w *writer) writeLastSeen() {
	for id, t := range w.pending {
		if t.Sub(w.seen[id]) < time.Minute {
			continue
		}
		err := w.retry("last-seen update", func(ctx context.Context) error {
			_, err := w.r.db.Exec(ctx,
				`UPDATE systems SET last_seen_at = greatest(last_seen_at, $2) WHERE id = $1`, id, t)
			return err
		})
		if err != nil {
			log.Printf("updating last_seen_at for system %d: %v", id, err)
		}
		w.seen[id] = t
		delete(w.pending, id)
	}
}

// systemCacheRefresh is how often the writer drops its cache of system IDs,
// so a removed system it wasn't told about (see deletions) is looked up
// afresh. The cache holds one entry per active system; refilling it is a
// lookup each.
var systemCacheRefresh = 5 * time.Minute

// forget drops a removed system from the caches; its next message looks it
// up afresh, creating it again if the intake adds new systems.
func (w *writer) forget(id int64) {
	for k, v := range w.systems {
		if v == id {
			delete(w.systems, k)
		}
	}
	for k := range w.ips {
		if k.systemID == id {
			delete(w.ips, k)
		}
	}
	delete(w.seen, id)
	delete(w.pending, id)
}

func (w *writer) forgetAll() {
	clear(w.systems)
	clear(w.ips)
}
