package syslog

import (
	"bytes"
	"strings"
)

// The original message is stored as a header plus the parsed message, since
// the message is (nearly always) the tail of the original:
//
//	original = header + message
//
// When it isn't, the whole original is kept separately instead.

// SplitRaw cleans raw (see Clean), trims trailing framing bytes (CR, LF,
// NUL), and splits it into the part before message. If message isn't the
// tail of raw, header is empty and full holds the whole cleaned original.
// message must already be cleaned.
func SplitRaw(raw []byte, message string) (header string, full *string) {
	r := Clean(string(bytes.TrimRight(raw, "\r\n\x00")))
	if strings.HasSuffix(r, message) {
		return r[:len(r)-len(message)], nil
	}
	return "", &r
}

// JoinRaw reassembles the original message from what SplitRaw returned.
func JoinRaw(header, message string, full *string) string {
	if full != nil {
		return *full
	}
	return header + message
}
