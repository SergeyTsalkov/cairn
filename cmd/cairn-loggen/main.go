// cairn-loggen sends realistic synthetic syslog traffic, for testing the receiver
// and (later) the live log viewer.
//
//	cairn-loggen -target 127.0.0.1:5514                     # 10 msg/s over UDP, forever
//	cairn-loggen -target 127.0.0.1:5514 -proto tcp -rate 500 -count 10000
//	cairn-loggen -target 127.0.0.1:5514 -hosts 50 -junk 0.01
package main

import (
	"bufio"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	target := flag.String("target", "127.0.0.1:5514", "receiver address (host:port)")
	proto := flag.String("proto", "udp", "udp or tcp")
	framing := flag.String("framing", "octet", "tcp framing: octet (RFC 6587 octet counting) or lf (newline)")
	format := flag.String("format", "mixed", "3164, 5424 or mixed")
	rate := flag.Float64("rate", 10, "messages per second")
	hosts := flag.Int("hosts", 10, "number of distinct hostnames to simulate")
	count := flag.Int("count", 0, "stop after this many messages (0 = run until interrupted)")
	junk := flag.Float64("junk", 0, "fraction of messages that are non-syslog noise (0-1)")
	seed := flag.Uint64("seed", 0, "random seed (0 = random)")
	flag.Parse()

	if *proto != "udp" && *proto != "tcp" {
		log.Fatal("-proto must be udp or tcp")
	}
	if *format != "3164" && *format != "5424" && *format != "mixed" {
		log.Fatal("-format must be 3164, 5424 or mixed")
	}
	if *rate <= 0 || *hosts < 1 {
		log.Fatal("-rate and -hosts must be positive")
	}
	s := *seed
	if s == 0 {
		s = rand.Uint64()
	}
	g := newGen(rand.New(rand.NewPCG(s, s^0x9e3779b97f4a7c15)), *hosts)
	sink := &sender{target: *target, proto: *proto, octet: *framing != "lf"}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	log.Printf("sending %.0f msg/s to %s/%s from %d hosts (seed %d)", *rate, *proto, *target, *hosts, s)

	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	report := time.NewTicker(10 * time.Second)
	defer report.Stop()
	start, last := time.Now(), time.Now()
	owed := 0.0
	sent, errs := 0, 0
	for {
		select {
		case <-stop:
			log.Printf("sent %d messages (%d errors) in %s", sent, errs, time.Since(start).Round(time.Second))
			return
		case <-report.C:
			log.Printf("sent %d messages (%d errors)", sent, errs)
		case now := <-tick.C:
			owed += *rate * now.Sub(last).Seconds()
			last = now
			for ; owed >= 1; owed-- {
				var msg string
				if *junk > 0 && g.r.Float64() < *junk {
					msg = g.noise()
				} else {
					msg = g.message(*format, now)
				}
				if err := sink.send(msg); err != nil {
					errs++
					if errs == 1 || errs%1000 == 0 {
						log.Printf("send error (%d so far): %v", errs, err)
					}
				}
				sent++
				if *count > 0 && sent >= *count {
					sink.close()
					log.Printf("sent %d messages (%d errors) in %s", sent, errs, time.Since(start).Round(time.Millisecond))
					return
				}
			}
		}
	}
}

// sender delivers messages, reconnecting TCP as needed.
type sender struct {
	target, proto string
	octet         bool
	conn          net.Conn
	w             *bufio.Writer
}

func (s *sender) send(msg string) error {
	if s.conn == nil {
		c, err := net.DialTimeout(s.proto, s.target, 3*time.Second)
		if err != nil {
			return err
		}
		s.conn, s.w = c, bufio.NewWriter(c)
	}
	var err error
	switch {
	case s.proto == "udp":
		_, err = s.conn.Write([]byte(msg))
	case s.octet:
		_, err = fmt.Fprintf(s.w, "%d %s", len(msg), msg)
	default:
		_, err = s.w.WriteString(msg + "\n")
	}
	if err == nil && s.w != nil && s.proto == "tcp" {
		err = s.w.Flush()
	}
	if err != nil {
		s.close()
	}
	return err
}

func (s *sender) close() {
	if s.conn != nil {
		if s.w != nil {
			s.w.Flush()
		}
		s.conn.Close()
		s.conn = nil
	}
}

// ---- message generation ----

type template struct {
	app      string
	facility int
	severity int
	weight   int
	text     func(g *gen) string
}

type gen struct {
	r         *rand.Rand
	hosts     []string
	templates []template
	total     int
}

var (
	users    = []string{"deploy", "alice", "bob", "carol", "backup", "www-data", "postgres"}
	badUsers = []string{"admin", "test", "oracle", "ubnt", "pi", "support", "guest"}
	paths    = []string{"/", "/api/v1/orders", "/api/v1/users/42", "/login", "/static/app.js", "/healthz", "/wp-login.php"}
	agents   = []string{"Mozilla/5.0 (X11; Linux x86_64)", "curl/8.5.0", "kube-probe/1.29", "Googlebot/2.1"}
	roles    = []string{"web", "db", "app", "cache", "mail", "fw"}
)

func newGen(r *rand.Rand, nhosts int) *gen {
	g := &gen{r: r}
	for i := 0; i < nhosts; i++ {
		g.hosts = append(g.hosts, fmt.Sprintf("%s-%02d", roles[i%len(roles)], i/len(roles)+1))
	}
	g.templates = []template{
		{"sshd", 10, 6, 8, func(g *gen) string {
			return fmt.Sprintf("Accepted publickey for %s from %s port %d ssh2: ED25519 SHA256:%s", g.pick(users), g.ip(), g.port(), g.hex(22))
		}},
		{"sshd", 10, 4, 6, func(g *gen) string {
			return fmt.Sprintf("Failed password for invalid user %s from %s port %d ssh2", g.pick(badUsers), g.ip(), g.port())
		}},
		{"sshd", 10, 6, 6, func(g *gen) string {
			return fmt.Sprintf("pam_unix(sshd:session): session opened for user %s(uid=1000) by (uid=0)", g.pick(users))
		}},
		{"sudo", 10, 5, 3, func(g *gen) string {
			u := g.pick(users)
			return fmt.Sprintf("%s : TTY=pts/%d ; PWD=/home/%s ; USER=root ; COMMAND=/usr/bin/systemctl restart nginx", u, g.r.IntN(4), u)
		}},
		{"nginx", 16, 6, 30, func(g *gen) string {
			status := []int{200, 200, 200, 200, 301, 304, 404, 500}[g.r.IntN(8)]
			return fmt.Sprintf(`%s - - [%s] "GET %s HTTP/1.1" %d %d "-" "%s"`, g.ip(),
				time.Now().Format("02/Jan/2006:15:04:05 -0700"), g.pick(paths), status, g.r.IntN(50000), g.pick(agents))
		}},
		{"nginx", 16, 3, 2, func(g *gen) string {
			p := g.pick(paths)
			return fmt.Sprintf(`*%d connect() failed (111: Connection refused) while connecting to upstream, client: %s, request: "GET %s HTTP/1.1", upstream: "http://127.0.0.1:8080%s"`,
				g.r.IntN(99999), g.ip(), p, p)
		}},
		{"kernel", 0, 4, 5, func(g *gen) string {
			return fmt.Sprintf("[UFW BLOCK] IN=eth0 OUT= SRC=%s DST=10.0.0.%d PROTO=TCP SPT=%d DPT=%d", g.ip(), g.r.IntN(254)+1, g.port(), []int{22, 23, 3389, 445}[g.r.IntN(4)])
		}},
		{"kernel", 0, 3, 1, func(g *gen) string {
			return fmt.Sprintf("Out of memory: Killed process %d (java) total-vm:%dkB, anon-rss:%dkB", g.pid(), 8000000+g.r.IntN(999999), 4000000+g.r.IntN(999999))
		}},
		{"CRON", 9, 6, 5, func(g *gen) string {
			return fmt.Sprintf("(%s) CMD (/usr/local/bin/backup.sh --incremental)", g.pick(users))
		}},
		{"systemd", 3, 6, 6, func(g *gen) string {
			return fmt.Sprintf("Started Session %d of User %s.", g.r.IntN(9999), g.pick(users))
		}},
		{"postgres", 16, 4, 3, func(g *gen) string {
			return fmt.Sprintf("duration: %d.%03d ms  statement: SELECT * FROM orders WHERE customer_id = %d", 500+g.r.IntN(5000), g.r.IntN(1000), g.r.IntN(100000))
		}},
		{"postfix/smtp", 2, 6, 3, func(g *gen) string {
			return fmt.Sprintf("%s: to=<%s@example.com>, relay=mx.example.net[203.0.113.5]:25, delay=0.%d, status=sent (250 2.0.0 OK)", strings.ToUpper(g.hex(10)), g.pick(users), g.r.IntN(9))
		}},
	}
	for _, t := range g.templates {
		g.total += t.weight
	}
	return g
}

func (g *gen) pick(s []string) string { return s[g.r.IntN(len(s))] }
func (g *gen) port() int              { return 1024 + g.r.IntN(64000) }
func (g *gen) pid() int               { return 100 + g.r.IntN(60000) }
func (g *gen) ip() string {
	return fmt.Sprintf("%d.%d.%d.%d", 1+g.r.IntN(223), g.r.IntN(256), g.r.IntN(256), 1+g.r.IntN(254))
}
func (g *gen) hex(n int) string {
	const digits = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = digits[g.r.IntN(16)]
	}
	return string(b)
}

func (g *gen) message(format string, now time.Time) string {
	n := g.r.IntN(g.total)
	var t template
	for _, t = range g.templates {
		if n < t.weight {
			break
		}
		n -= t.weight
	}
	host := g.pick(g.hosts)
	pri := t.facility*8 + t.severity
	pid := g.pid()
	if format == "mixed" {
		format = []string{"3164", "5424"}[g.r.IntN(2)]
	}
	if format == "5424" {
		sd := "-"
		if g.r.IntN(3) == 0 {
			sd = fmt.Sprintf(`[meta@32473 env="%s" dc="%s"]`, []string{"prod", "staging"}[g.r.IntN(2)], []string{"us-east-1", "eu-west-1"}[g.r.IntN(2)])
		}
		return fmt.Sprintf("<%d>1 %s %s %s %d - %s %s", pri, now.UTC().Format(time.RFC3339Nano), host, t.app, pid, sd, t.text(g))
	}
	if t.app == "kernel" {
		return fmt.Sprintf("<%d>%s %s kernel: %s", pri, now.Format(time.Stamp), host, t.text(g))
	}
	return fmt.Sprintf("<%d>%s %s %s[%d]: %s", pri, now.Format(time.Stamp), host, t.app, pid, t.text(g))
}

func (g *gen) noise() string {
	return []string{
		"GET / HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"\x16\x03\x01\x00\xa5\x01\x00\x00\xa1\x03\x03",
		"SSH-2.0-Go",
		"hello world",
	}[g.r.IntN(4)]
}
