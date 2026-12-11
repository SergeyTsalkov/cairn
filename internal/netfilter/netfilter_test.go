package netfilter

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestContains(t *testing.T) {
	a, err := Parse([]string{"173.245.48.0/20", "2400:cb00::/32", "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	for ip, want := range map[string]bool{
		"173.245.48.1":        true,
		"173.245.63.255":      true,
		"173.245.64.0":        false,
		"::ffff:173.245.48.9": true, // IPv4-mapped, as seen on dual-stack sockets
		"2400:cb00:1234::1":   true,
		"2400:cb01::1":        false,
		"127.0.0.1":           true,
		"127.0.0.2":           false,
		"8.8.8.8":             false,
	} {
		if got := a.Contains(netip.MustParseAddr(ip)); got != want {
			t.Errorf("Contains(%s) = %v, want %v", ip, got, want)
		}
	}
	if _, err := Parse([]string{"not-an-ip"}); err == nil {
		t.Error("expected error for invalid entry")
	}
}

// dialAndRead connects and reports whether the server's greeting arrives.
func dialAndRead(t *testing.T, addr string) bool {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2)
	n, _ := c.Read(buf)
	return n == 2 && string(buf) == "hi"
}

func serve(t *testing.T, allow []string) string {
	a, err := Parse(allow)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := Listener(raw, a)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("hi"))
			c.Close()
		}
	}()
	return raw.Addr().String()
}

func TestListenerAllows(t *testing.T) {
	if !dialAndRead(t, serve(t, []string{"127.0.0.0/8"})) {
		t.Fatal("allowed client was refused")
	}
}

func TestListenerRefuses(t *testing.T) {
	if dialAndRead(t, serve(t, []string{"10.0.0.0/8"})) {
		t.Fatal("non-allowed client was served")
	}
}
