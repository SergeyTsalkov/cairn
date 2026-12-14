// Package receiver listens on every intake's port, parses incoming syslog
// messages and stores them in syslog_events.
//
// Data flow: one goroutine per UDP socket / TCP connection reads and parses
// messages, and sends them to a single writer goroutine. The writer resolves
// each message's system (creating it if the intake allows), and inserts in
// batches with COPY. If the database goes away, the writer holds its batch
// and retries; listeners then block, and senders' buffers absorb the gap.
package receiver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"cairn/internal/intakes"
	"cairn/internal/partitions"
	"cairn/internal/syslog"
)

type Options struct {
	// Bind is the address intakes listen on; default all interfaces.
	Bind string
	// Location interprets legacy timestamps that carry no timezone.
	Location *time.Location
	// FlushInterval and BatchSize bound how long and how many events are
	// buffered before an insert. Defaults: 500ms, 1000.
	FlushInterval time.Duration
	BatchSize     int
	// StatsInterval is how often per-intake counters are logged. Default
	// 24h: problems are logged as they happen, so these are only totals.
	StatsInterval time.Duration
	// MaintainInterval is how often partitions are created/dropped. Default 1h.
	MaintainInterval time.Duration
	// MaxConnsPerIntake limits concurrent TCP connections. Default 1000.
	MaxConnsPerIntake int
}

func (o *Options) defaults() {
	if o.Bind == "" {
		o.Bind = "0.0.0.0"
	}
	if o.Location == nil {
		o.Location = time.Local
	}
	if o.FlushInterval == 0 {
		o.FlushInterval = 500 * time.Millisecond
	}
	if o.BatchSize == 0 {
		o.BatchSize = 1000
	}
	if o.StatsInterval == 0 {
		o.StatsInterval = 24 * time.Hour
	}
	if o.MaintainInterval == 0 {
		o.MaintainInterval = time.Hour
	}
	if o.MaxConnsPerIntake == 0 {
		o.MaxConnsPerIntake = 1000
	}
}

// intake is a listening intake: its settings, which can change while it
// runs, and its live counters. Its protocol and port never change; an intake
// moved to another port is a new intake.
type intake struct {
	id     int64
	listen string // e.g. "udp/5514"
	cfg    atomic.Pointer[intakeConfig]
	stop   func() // stops listening and closes its connections

	// received counts every message that arrived; the others are parts of
	// it. stored can lag received a moment, since events are stored in
	// batches: one arriving just before the stats are logged is counted as
	// stored in the next stats line.
	received atomic.Int64
	junk     atomic.Int64 // didn't parse as syslog
	filtered atomic.Int64 // matched one of the intake's log filters: discarded, as intended
	unknown  atomic.Int64 // dropped: system not known and auto_add off
	stored   atomic.Int64
	failed   atomic.Int64 // insert failed with the database up
}

// intakeConfig is a snapshot of an intake's settings. Each event carries the
// snapshot it arrived under, so a change never applies halfway to an event.
type intakeConfig struct {
	intakes.Intake
	filter *intakes.Matcher // nil: no active filters
}

func (in *intake) settings() *intakeConfig { return in.cfg.Load() }

type event struct {
	in       *intake
	cfg      *intakeConfig
	received time.Time
	src      netip.AddrPort
	raw      []byte
	msg      *syslog.Message
}

type Receiver struct {
	db     *pgxpool.Pool
	opts   Options
	parser *syslog.Parser
	parts  *partitions.Manager
	events chan event
	// forget carries IDs of removed systems to the writer, which drops them
	// from its cache; forgetAll asks it to drop the whole cache.
	forget    chan int64
	forgetAll chan struct{}

	mu        sync.Mutex
	intakes   map[int64]*intake // listening intakes, by ID
	failing   map[int64]string  // intakes that couldn't listen, and why (retried on reload)
	conns     map[net.Conn]*intake
	listeners sync.WaitGroup // listener goroutines; events closes after them
	retired   []*intake      // removed intakes whose last counts aren't logged yet
	closing   bool           // shutting down: no new listeners
	flushed   chan struct{}  // closed when the writer has flushed and exited
	done      chan struct{}  // closed when shutdown is complete

	w *writer
}

func New(db *pgxpool.Pool, opts Options) *Receiver {
	opts.defaults()
	r := &Receiver{
		db:        db,
		opts:      opts,
		parser:    &syslog.Parser{Location: opts.Location},
		parts:     partitions.NewManager(db),
		events:    make(chan event, 10000),
		forget:    make(chan int64, 1000),
		forgetAll: make(chan struct{}, 1),
		intakes:   map[int64]*intake{},
		failing:   map[int64]string{},
		conns:     map[net.Conn]*intake{},
		flushed:   make(chan struct{}),
		done:      make(chan struct{}),
	}
	r.w = newWriter(r)
	return r
}

// Start loads intakes, binds their ports and starts processing. It returns
// once listening. Afterwards it follows changes to intakes (see reload).
// Cancel ctx to shut down, then call Wait.
func (r *Receiver) Start(ctx context.Context) error {
	if err := r.maintain(ctx); err != nil {
		return err
	}
	n, err := r.reload(ctx)
	if err != nil {
		return fmt.Errorf("loading intakes: %w", err)
	}
	if n.configured > 0 && n.listening == 0 {
		return errors.New("no intake could listen")
	}
	if n.configured == 0 {
		log.Print("no intakes configured yet; waiting for one (create it in the web app under Settings → Intakes, or with `cairnctl intake add`)")
	}

	go r.w.run()
	go r.periodic(ctx)
	go r.follow(ctx)
	go func() {
		<-ctx.Done()
		r.shutdown()
	}()
	return nil
}

// Wait blocks until shutdown has finished and buffered events are stored.
func (r *Receiver) Wait() { <-r.done }

func (r *Receiver) shutdown() {
	r.mu.Lock()
	r.closing = true
	var report []intakes.Status
	for _, in := range r.intakes {
		in.stop()
		report = append(report, intakes.Status{IntakeID: in.id, Error: "cairn-receiver was stopped."})
	}
	r.mu.Unlock()
	// The run's context is already over, so this gets its own short one.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := intakes.NewStore(r.db).ReportStatus(ctx, report); err != nil {
		log.Printf("reporting intake status: %v", err)
	}
	cancel()
	r.listeners.Wait()
	close(r.events) // the writer drains what's left, flushes and exits
	<-r.flushed
	r.logStats()
	close(r.done)
}

// listen binds the intake's port and starts serving it. It sets in.stop.
// Call it with r.mu held.
func (r *Receiver) listen(in *intake) error {
	c := in.settings()
	addr := net.JoinHostPort(r.opts.Bind, strconv.Itoa(c.Port))
	switch c.Protocol {
	case "udp":
		conn, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		uc := conn.(*net.UDPConn)
		_ = uc.SetReadBuffer(8 << 20) // ride out bursts; the OS may cap this
		in.stop = func() { uc.Close() }
		r.listeners.Add(1)
		go r.serveUDP(uc, in)
	case "tcp":
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		// Called with r.mu held: closes the listener and this intake's connections.
		in.stop = func() {
			ln.Close()
			for conn, owner := range r.conns {
				if owner == in {
					conn.Close()
				}
			}
		}
		r.listeners.Add(1)
		go r.serveTCP(ln, in)
	default:
		return fmt.Errorf("unknown protocol %q", c.Protocol)
	}
	return nil
}

func (r *Receiver) serveUDP(conn *net.UDPConn, in *intake) {
	defer r.listeners.Done()
	buf := make([]byte, 65536)
	for {
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		r.handle(in, append([]byte(nil), buf[:min(n, MaxMessage)]...), src)
	}
}

func (r *Receiver) serveTCP(ln net.Listener, in *intake) {
	defer r.listeners.Done()
	slots := make(chan struct{}, r.opts.MaxConnsPerIntake)
	var conns sync.WaitGroup
	defer conns.Wait()
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			c.Close() // at the limit
			continue
		}
		r.mu.Lock()
		if r.intakes[in.id] != in { // stopped meanwhile
			r.mu.Unlock()
			c.Close()
			<-slots
			continue
		}
		r.conns[c] = in
		r.mu.Unlock()
		conns.Add(1)
		go func() {
			defer func() {
				c.Close()
				r.mu.Lock()
				delete(r.conns, c)
				r.mu.Unlock()
				<-slots
				conns.Done()
			}()
			src, _ := netip.ParseAddrPort(c.RemoteAddr().String())
			_ = readFrames(bufio.NewReaderSize(c, 64*1024), func(b []byte) { r.handle(in, b, src) })
		}()
	}
}

// handle parses one message, applies the intake's log filters and passes it
// to the writer.
func (r *Receiver) handle(in *intake, raw []byte, src netip.AddrPort) {
	now := time.Now()
	in.received.Add(1)
	m, err := r.parser.Parse(raw)
	if err != nil {
		in.junk.Add(1)
		return
	}
	c := in.settings()
	if c.filter != nil && c.filter.Match(intakes.Line(systemName(m, src), syslog.Clean(m.AppName), syslog.Clean(m.Message))) {
		in.filtered.Add(1)
		return
	}
	r.events <- event{in: in, cfg: c, received: now, src: src, raw: raw, msg: m}
}

func (r *Receiver) maintain(ctx context.Context) error {
	res, err := r.parts.Maintain(ctx, time.Now())
	if err != nil {
		return fmt.Errorf("partition maintenance: %w", err)
	}
	for _, t := range res.Created {
		log.Printf("created partition %s", t)
	}
	for _, t := range res.Dropped {
		log.Printf("dropped expired partition %s", t)
	}
	if _, err := r.db.Exec(ctx, `DELETE FROM usage_hourly WHERE hour < now() - interval '13 months'`); err != nil {
		return fmt.Errorf("trimming usage counts: %w", err)
	}
	return nil
}

func (r *Receiver) periodic(ctx context.Context) {
	stats := time.NewTicker(r.opts.StatsInterval)
	maint := time.NewTicker(r.opts.MaintainInterval)
	defer stats.Stop()
	defer maint.Stop()
	for {
		select {
		case <-ctx.Done():
			return // shutdown logs the final stats after the last flush
		case <-stats.C:
			r.logStats()
		case <-maint.C:
			if err := r.maintain(ctx); err != nil {
				log.Print(err)
			}
		}
	}
}

func (r *Receiver) logStats() {
	r.mu.Lock()
	list := append([]*intake(nil), r.retired...)
	r.retired = nil
	for _, in := range r.intakes {
		list = append(list, in)
	}
	r.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].listen < list[j].listen })
	for _, in := range list {
		rec, junk, unk := in.received.Swap(0), in.junk.Swap(0), in.unknown.Swap(0)
		stored, failed, filtered := in.stored.Swap(0), in.failed.Swap(0), in.filtered.Swap(0)
		if rec+junk+unk+stored+failed+filtered == 0 {
			continue
		}
		log.Print(statsLine(in.listen, in.settings().Name, rec, filtered, junk, unk, failed, stored))
	}
}

// statsLine describes an intake's traffic since the last one, e.g. "udp/15514
// (nodes): 194 received, 146 filtered out, 47 stored".
func statsLine(listen, name string, received, filtered, junk, unknown, failed, stored int64) string {
	line := fmt.Sprintf("%s (%s): %d received", listen, name, received)
	if filtered > 0 {
		line += fmt.Sprintf(", %d filtered out", filtered)
	}
	if junk > 0 {
		line += fmt.Sprintf(", %d not syslog", junk)
	}
	if unknown > 0 {
		line += fmt.Sprintf(", %d from unknown systems dropped", unknown)
	}
	if failed > 0 {
		line += fmt.Sprintf(", %d FAILED to store", failed)
	}
	return line + fmt.Sprintf(", %d stored", stored)
}
