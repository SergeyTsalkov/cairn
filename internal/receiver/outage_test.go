package receiver

import (
	"context"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// proxy forwards TCP to Postgres and can simulate an outage.
type proxy struct {
	ln    net.Listener
	mu    sync.Mutex
	down  bool
	conns map[net.Conn]bool
}

func newProxy(t *testing.T, target string) *proxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{ln: ln, conns: map[net.Conn]bool{}}
	t.Cleanup(func() { ln.Close(); p.cut() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			down := p.down
			p.mu.Unlock()
			if down {
				c.Close()
				continue
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			p.mu.Lock()
			p.conns[c], p.conns[s] = true, true
			p.mu.Unlock()
			go func() { io.Copy(s, c); s.Close() }()
			go func() { io.Copy(c, s); c.Close() }()
		}
	}()
	return p
}

func (p *proxy) port() uint16 { return uint16(p.ln.Addr().(*net.TCPAddr).Port) }

// cut drops every connection and refuses new ones until restore.
func (p *proxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = true
	for c := range p.conns {
		c.Close()
	}
	p.conns = map[net.Conn]bool{}
}

func (p *proxy) restore() {
	p.mu.Lock()
	p.down = false
	p.mu.Unlock()
}

func count(pool *pgxpool.Pool) int {
	var n int
	pool.QueryRow(context.Background(), `SELECT count(*) FROM syslog_events`).Scan(&n)
	return n
}

// The receiver must hold events while the database is unreachable and store
// them all once it's back, without being restarted.
func TestDatabaseOutage(t *testing.T) {
	f := setup(t)
	pgHost := os.Getenv("LOGSERVER_TEST_PG_TCP")
	if pgHost == "" {
		pgHost = "127.0.0.1:5432"
	}
	px := newProxy(t, pgHost)

	cfg, err := pgxpool.ParseConfig(os.Getenv("LOGSERVER_TEST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Host, cfg.ConnConfig.Port = "127.0.0.1", px.port()
	cfg.ConnConfig.Fallbacks = nil
	viaProxy, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err == nil {
		err = viaProxy.Ping(context.Background())
	}
	if err != nil {
		t.Skipf("can't reach Postgres over TCP at %s (set LOGSERVER_TEST_PG_TCP): %v", pgHost, err)
	}
	defer viaProxy.Close()

	r, cancel := start(t, viaProxy, 50*time.Millisecond)
	send := func(from, to int) {
		for i := from; i < to; i++ {
			sendUDP(t, f.udpPort, "<13>Dec  1 08:00:00 web-01 app: message "+strconv.Itoa(i))
		}
	}

	send(0, 5)
	waitForRows(t, f.pool, 5)

	px.cut()
	send(5, 10)
	time.Sleep(2500 * time.Millisecond) // the writer tries, fails, and holds
	if n := count(f.pool); n != 5 {
		t.Fatalf("%d events stored while the database was unreachable", n)
	}

	px.restore()
	waitForRows(t, f.pool, 10)
	cancel()
	r.Wait()
}
