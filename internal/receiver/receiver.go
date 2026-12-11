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
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/logwatcher/logserver/internal/intakes"
	"github.com/logwatcher/logserver/internal/partitions"
	"github.com/logwatcher/logserver/internal/syslog"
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
	// StatsInterval is how often per-intake counters are logged. Default 1m.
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
		o.StatsInterval = time.Minute
	}
	if o.MaintainInterval == 0 {
		o.MaintainInterval = time.Hour
	}
	if o.MaxConnsPerIntake == 0 {
		o.MaxConnsPerIntake = 1000
	}
}

// intake is a configured intake plus its live counters.
type intake struct {
	intakes.Intake
	received atomic.Int64 // parsed OK and handed to the writer
	junk     atomic.Int64 // didn't parse as syslog
	unknown  atomic.Int64 // dropped: system not known and auto_add off
	stored   atomic.Int64
	failed   atomic.Int64 // insert failed with the database up
}

type event struct {
	in       *intake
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

	intakes []*intake

	mu        sync.Mutex
	closers   []func()
	conns     map[net.Conn]struct{}
	listeners sync.WaitGroup // listener goroutines; events closes after them
	flushed   chan struct{}  // closed when the writer has flushed and exited
	done      chan struct{}  // closed when shutdown is complete

	w *writer
}

func New(db *pgxpool.Pool, opts Options) *Receiver {
	opts.defaults()
	r := &Receiver{
		db:      db,
		opts:    opts,
		parser:  &syslog.Parser{Location: opts.Location},
		parts:   partitions.NewManager(db),
		events:  make(chan event, 10000),
		conns:   map[net.Conn]struct{}{},
		flushed: make(chan struct{}),
		done:    make(chan struct{}),
	}
	r.w = newWriter(r)
	return r
}

// Start loads intakes, binds their ports and starts processing. It returns
// once listening. Cancel ctx to shut down, then call Wait.
func (r *Receiver) Start(ctx context.Context) error {
	list, err := intakes.NewStore(r.db).List(ctx, "")
	if err != nil {
		return fmt.Errorf("loading intakes: %w", err)
	}
	if len(list) == 0 {
		return errors.New("no intakes configured; add one with `logctl intake add`")
	}
	if err := r.maintain(ctx); err != nil {
		return err
	}

	for _, it := range list {
		in := &intake{Intake: it}
		if err := r.listen(in); err != nil {
			// One bad intake (e.g. port taken) shouldn't stop the others.
			log.Printf("intake %s (%s, account %q): %v", in.Listen(), in.Name, in.AccountName, err)
			continue
		}
		r.intakes = append(r.intakes, in)
		log.Printf("listening on %s for %q (account %q, keep %d months, auto-add %v)",
			in.Listen(), in.Name, in.AccountName, in.KeepMonths, in.AutoAdd)
	}
	if len(r.intakes) == 0 {
		return errors.New("no intake could listen")
	}

	go r.w.run()
	go r.periodic(ctx)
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
	for _, c := range r.closers {
		c()
	}
	for c := range r.conns {
		c.Close()
	}
	r.mu.Unlock()
	r.listeners.Wait()
	close(r.events) // the writer drains what's left, flushes and exits
	<-r.flushed
	r.logStats()
	close(r.done)
}

func (r *Receiver) addCloser(f func()) {
	r.mu.Lock()
	r.closers = append(r.closers, f)
	r.mu.Unlock()
}

func (r *Receiver) listen(in *intake) error {
	addr := net.JoinHostPort(r.opts.Bind, strconv.Itoa(in.Port))
	switch in.Protocol {
	case "udp":
		conn, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		uc := conn.(*net.UDPConn)
		_ = uc.SetReadBuffer(8 << 20) // ride out bursts; the OS may cap this
		r.addCloser(func() { uc.Close() })
		r.listeners.Add(1)
		go r.serveUDP(uc, in)
	case "tcp":
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		r.addCloser(func() { ln.Close() })
		r.listeners.Add(1)
		go r.serveTCP(ln, in)
	default:
		return fmt.Errorf("unknown protocol %q", in.Protocol)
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
		r.conns[c] = struct{}{}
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

// handle parses one message and passes it to the writer.
func (r *Receiver) handle(in *intake, raw []byte, src netip.AddrPort) {
	now := time.Now()
	m, err := r.parser.Parse(raw)
	if err != nil {
		in.junk.Add(1)
		return
	}
	in.received.Add(1)
	r.events <- event{in: in, received: now, src: src, raw: raw, msg: m}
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
	for _, in := range r.intakes {
		rec, junk, unk := in.received.Swap(0), in.junk.Swap(0), in.unknown.Swap(0)
		stored, failed := in.stored.Swap(0), in.failed.Swap(0)
		if rec+junk+unk+stored+failed == 0 {
			continue
		}
		line := fmt.Sprintf("%s (%s): %d received, %d stored", in.Listen(), in.Name, rec, stored)
		if junk > 0 {
			line += fmt.Sprintf(", %d not syslog", junk)
		}
		if unk > 0 {
			line += fmt.Sprintf(", %d from unknown systems dropped", unk)
		}
		if failed > 0 {
			line += fmt.Sprintf(", %d FAILED to store", failed)
		}
		log.Print(line)
	}
}
