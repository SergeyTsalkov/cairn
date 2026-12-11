package session

import (
	"bytes"
	"testing"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestRoundTrip(t *testing.T) {
	c, err := NewCodec(key(1))
	if err != nil {
		t.Fatal(err)
	}
	in := Session{LoginID: 42, IssuedAt: 1700000000123456, RefreshedAt: 1700000000999999, TZ: "America/Chicago"}
	v, err := c.Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.Decode(v)
	if err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Fatalf("got %+v, want %+v", out, in)
	}
}

func TestNoncesDiffer(t *testing.T) {
	c, _ := NewCodec(key(1))
	a, _ := c.Encode(Session{LoginID: 1})
	b, _ := c.Encode(Session{LoginID: 1})
	if a == b {
		t.Fatal("two encodings of the same session should differ")
	}
}

func TestTamperRejected(t *testing.T) {
	c, _ := NewCodec(key(1))
	v, _ := c.Encode(Session{LoginID: 1})
	b := []byte(v)
	// Flip a character in the middle of the ciphertext.
	if b[20] == 'A' {
		b[20] = 'B'
	} else {
		b[20] = 'A'
	}
	if _, err := c.Decode(string(b)); err != ErrInvalid {
		t.Fatalf("tampered cookie: got err %v, want ErrInvalid", err)
	}
}

func TestWrongKeyRejected(t *testing.T) {
	c1, _ := NewCodec(key(1))
	c2, _ := NewCodec(key(2))
	v, _ := c1.Encode(Session{LoginID: 1})
	if _, err := c2.Decode(v); err != ErrInvalid {
		t.Fatalf("wrong key: got err %v, want ErrInvalid", err)
	}
}

func TestGarbageRejected(t *testing.T) {
	c, _ := NewCodec(key(1))
	for _, v := range []string{"", "x", "!!!notbase64!!!", "AAAA"} {
		if _, err := c.Decode(v); err != ErrInvalid {
			t.Errorf("Decode(%q): got err %v, want ErrInvalid", v, err)
		}
	}
}

func TestBadKeyLength(t *testing.T) {
	if _, err := NewCodec(make([]byte, 16)); err == nil {
		t.Fatal("expected error for 16-byte key")
	}
}
