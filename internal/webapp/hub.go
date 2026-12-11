package webapp

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/logwatcher/logserver/internal/events"
)

// hub listens for the receiver's notifications on one dedicated connection
// and wakes the live views of the accounts that got new events. Views also
// check on a timer, so they keep working, just less promptly, if the hub
// loses its connection.
type hub struct {
	pool *pgxpool.Pool
	mu   sync.Mutex
	subs map[int64]map[chan struct{}]bool // by account ID
}

func newHub(pool *pgxpool.Pool) *hub {
	return &hub{pool: pool, subs: map[int64]map[chan struct{}]bool{}}
}

// subscribe returns a channel that receives a value when the account has new
// events, and a function to stop. Wake-ups coalesce: the channel holds one.
func (h *hub) subscribe(account int64) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.subs[account] == nil {
		h.subs[account] = map[chan struct{}]bool{}
	}
	h.subs[account][ch] = true
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs[account], ch)
		if len(h.subs[account]) == 0 {
			delete(h.subs, account)
		}
		h.mu.Unlock()
	}
}

func (h *hub) wake(payload string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, f := range strings.Split(payload, ",") {
		id, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			continue
		}
		for ch := range h.subs[id] {
			select {
			case ch <- struct{}{}:
			default: // already pending
			}
		}
	}
}

// run listens until ctx ends, reconnecting after failures.
func (h *hub) run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := h.listen(ctx)
		if ctx.Err() != nil {
			return
		}
		log.Printf("live updates: listening failed (%v); retrying in %s", err, backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// hubListening is called each time the hub starts listening; tests use it to
// know notifications will be heard.
var hubListening = func() {}

func (h *hub) listen(ctx context.Context) error {
	// A connection of its own, not one from the pool: a LISTENing connection
	// mustn't be handed to other queries.
	conn, err := pgx.ConnectConfig(ctx, h.pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{events.NotifyChannel}.Sanitize()); err != nil {
		return err
	}
	hubListening()
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		h.wake(n.Payload)
	}
}
