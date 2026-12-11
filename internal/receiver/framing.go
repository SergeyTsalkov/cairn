package receiver

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
)

// MaxMessage is the largest message kept; longer ones are truncated.
const MaxMessage = 64 * 1024

// readFrames reads syslog messages from a TCP stream and calls fn with each
// (a fresh slice fn may keep). Framing is detected per message (RFC 6587):
// a message starting with a digit is octet-counted ("LEN SP MSG"), anything
// else is newline-terminated. It returns nil at a clean EOF.
func readFrames(r *bufio.Reader, fn func([]byte)) error {
	for {
		b, err := r.Peek(1)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch c := b[0]; {
		case c == '\n' || c == '\r' || c == ' ' || c == 0:
			r.ReadByte() // stray separator between frames
		case c >= '0' && c <= '9':
			msg, err := readOctetCounted(r)
			if err != nil {
				return err
			}
			fn(msg)
		default:
			msg, err := readLine(r)
			if len(msg) > 0 {
				fn(msg)
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
}

func readOctetCounted(r *bufio.Reader) ([]byte, error) {
	n, digits := 0, 0
	for {
		c, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		if c == ' ' && digits > 0 {
			break
		}
		if c < '0' || c > '9' || digits >= 7 {
			return nil, fmt.Errorf("bad octet-counting frame header")
		}
		n = n*10 + int(c-'0')
		digits++
	}
	keep := min(n, MaxMessage)
	msg := make([]byte, keep)
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, err
	}
	if n > keep {
		if _, err := r.Discard(n - keep); err != nil {
			return nil, err
		}
	}
	return msg, nil
}

// readLine reads up to '\n', truncating at MaxMessage and discarding the rest
// of an over-long line. At EOF it returns any partial last line with io.EOF.
func readLine(r *bufio.Reader) ([]byte, error) {
	var msg []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if room := MaxMessage - len(msg); room > 0 {
			msg = append(msg, chunk[:min(len(chunk), room)]...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return bytes.TrimRight(msg, "\r\n"), err
	}
}
