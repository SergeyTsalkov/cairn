package config

import (
	"errors"
	"regexp"
)

var (
	ErrKeysSame     = errors.New("the access key ID and secret access key are the same, but they should be two different values")
	ErrBadAccessKey = errors.New("the access key ID can only contain letters, digits, dots, dashes and underscores; check that it isn't the secret or another kind of token")
)

var accessKeyID = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// CheckAccessKey catches bucket keys pasted wrongly. The ID goes unescaped
// into each request's signature header, so one containing "/" or "=" gets a
// baffling reply about the header rather than "access denied". The errors
// don't include the values, since the ID may really be a secret.
func CheckAccessKey(id, secret string) error {
	switch {
	case id == secret:
		return ErrKeysSame
	case !accessKeyID.MatchString(id):
		return ErrBadAccessKey
	}
	return nil
}
