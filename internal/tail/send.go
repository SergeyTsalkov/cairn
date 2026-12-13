package tail

import (
	"bufio"
	"errors"
	"log"
	"net"
	"strconv"
	"time"
)

// The longest line sent. Over TCP the receiver takes messages up to 64 KiB,
// and the rest of that is room for the syslog header. Over UDP, longer
// messages are refused by some systems (macOS: 9 KiB by default), and are
// split into many packets on the way, any of which can be lost.
const (
	maxLineTCP = 63 * 1024
	maxLineUDP = 8 * 1024
)

var errWaiting = errors.New("waiting to reconnect")

// sender writes messages to the syslog server, reconnecting as needed.
// Over TCP each message is framed with its length (RFC 6587 octet
// counting), so any content passes through intact.
type sender struct {
	network, addr string
	conn          net.Conn
	w             *bufio.Writer
	down          bool // the server couldn't be reached, and that was logged
	backoff       time.Duration
	retryAt       time.Time
}

func newSender(d Destination) *sender {
	return &sender{network: d.Protocol, addr: d.addr()}
}

// maxLine is the longest line this sender sends.
func (s *sender) maxLine() int {
	if s.network == "udp" {
		return maxLineUDP
	}
	return maxLineTCP
}

// send writes msgs, or returns an error if they may not have been sent in
// full. They're then sent again later, so a line can arrive twice after a
// connection breaks, but isn't lost.
func (s *sender) send(msgs []string) error {
	if err := s.connect(); err != nil {
		return err
	}
	s.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	var err error
	for _, m := range msgs {
		if s.network == "udp" {
			_, err = s.conn.Write([]byte(m))
		} else {
			s.w.WriteString(strconv.Itoa(len(m)))
			s.w.WriteByte(' ')
			_, err = s.w.WriteString(m)
		}
		if err != nil {
			break
		}
	}
	if err == nil && s.w != nil {
		err = s.w.Flush()
	}
	if err != nil {
		s.fail(err)
	}
	return err
}

func (s *sender) connect() error {
	if s.conn != nil && s.network == "tcp" && peerClosed(s.conn) {
		s.close()
	}
	if s.conn != nil {
		return nil
	}
	if time.Now().Before(s.retryAt) {
		return errWaiting
	}
	c, err := net.DialTimeout(s.network, s.addr, 10*time.Second)
	if err != nil {
		s.fail(err)
		return err
	}
	s.conn = c
	if s.network == "tcp" {
		s.w = bufio.NewWriterSize(c, 64*1024)
	}
	if s.down {
		log.Printf("connected to %s again", s.addr)
	}
	s.down, s.backoff = false, 0
	return nil
}

func (s *sender) fail(err error) {
	s.close()
	if !s.down {
		log.Printf("can't send to %s: %v; will keep trying", s.addr, err)
		s.down = true
	}
	s.backoff = min(max(2*s.backoff, time.Second), 30*time.Second)
	s.retryAt = time.Now().Add(s.backoff)
}

func (s *sender) close() {
	if s.conn != nil {
		s.conn.Close()
		s.conn, s.w = nil, nil
	}
}
