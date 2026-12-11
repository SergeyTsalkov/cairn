// Package netfilter restricts which client IPs may connect to a listener.
package netfilter

import (
	"fmt"
	"log"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Allowlist is a set of IP prefixes.
type Allowlist struct {
	prefixes []netip.Prefix
}

// Parse builds an allowlist from CIDRs or bare IPs ("10.0.0.0/8", "127.0.0.1", "::1").
func Parse(entries []string) (*Allowlist, error) {
	a := &Allowlist{}
	for _, e := range entries {
		p, err := netip.ParsePrefix(e)
		if err != nil {
			addr, aerr := netip.ParseAddr(e)
			if aerr != nil {
				return nil, fmt.Errorf("invalid IP or CIDR %q", e)
			}
			p = netip.PrefixFrom(addr, addr.BitLen())
		}
		a.prefixes = append(a.prefixes, p.Masked())
	}
	return a, nil
}

func (a *Allowlist) Len() int { return len(a.prefixes) }

// Contains reports whether addr is in the list. IPv4-mapped IPv6 addresses
// (::ffff:1.2.3.4, as seen on dual-stack sockets) match their IPv4 form.
func (a *Allowlist) Contains(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, p := range a.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// Listener wraps ln and closes connections from addresses not in allow,
// before anything (including a TLS handshake) is read from them.
func Listener(ln net.Listener, allow *Allowlist) net.Listener {
	return &listener{Listener: ln, allow: allow}
}

type listener struct {
	net.Listener
	allow *Allowlist

	mu       sync.Mutex
	rejected int
	lastLog  time.Time
	lastAddr netip.Addr
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.allowed(c.RemoteAddr()) {
			return c, nil
		}
		c.Close()
	}
}

func (l *listener) allowed(ra net.Addr) bool {
	ap, err := netip.ParseAddrPort(ra.String())
	if err == nil && l.allow.Contains(ap.Addr()) {
		return true
	}
	// Scanners will hit this constantly; summarize at most once a minute.
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rejected++
	l.lastAddr = ap.Addr()
	if time.Since(l.lastLog) >= time.Minute {
		log.Printf("refused %d connection(s) from non-allowed IPs (latest: %s)", l.rejected, l.lastAddr)
		l.rejected = 0
		l.lastLog = time.Now()
	}
	return false
}
