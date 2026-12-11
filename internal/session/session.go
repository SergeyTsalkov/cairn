// Package session encodes login sessions into encrypted, authenticated cookie values
// (AES-256-GCM), so the server needs no sessions table.
//
// A cookie can't be read or forged without the key. Revocation is handled by the
// caller comparing IssuedAt against the account's sessions_valid_after.
package session

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Session is the data stored in the cookie. Keep it small.
type Session struct {
	LoginID int64 `json:"l"`
	// IssuedAt is when the user logged in, in Unix microseconds (matches Postgres precision).
	IssuedAt int64 `json:"i"`
	// RefreshedAt is when the cookie was last re-issued; drives inactivity expiry.
	RefreshedAt int64 `json:"r"`
	// TZ is the browser's IANA timezone (e.g. "America/Chicago"), used to display times.
	TZ string `json:"z,omitempty"`
}

func (s Session) Issued() time.Time    { return time.UnixMicro(s.IssuedAt) }
func (s Session) Refreshed() time.Time { return time.UnixMicro(s.RefreshedAt) }

var ErrInvalid = errors.New("invalid session cookie")

type Codec struct {
	aead cipher.AEAD
}

func NewCodec(key []byte) (*Codec, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("session key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Codec{aead: aead}, nil
}

// Encode returns a URL-safe cookie value.
func (c *Codec) Encode(s Session) (string, error) {
	plain, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, plain, nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decode verifies and decrypts a cookie value. It does not check expiry.
func (c *Codec) Decode(value string) (Session, error) {
	var s Session
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return s, ErrInvalid
	}
	ns := c.aead.NonceSize()
	if len(raw) < ns+c.aead.Overhead() {
		return s, ErrInvalid
	}
	plain, err := c.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return s, ErrInvalid
	}
	if err := json.Unmarshal(plain, &s); err != nil {
		return s, ErrInvalid
	}
	return s, nil
}
