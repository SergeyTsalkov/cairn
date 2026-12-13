package conffile

import (
	"io"
	"strings"
	"testing"
)

func TestPathFromArgs(t *testing.T) {
	for args, want := range map[string]string{
		"":                 "config.toml",
		"/etc/c.toml":      "/etc/c.toml",
		"-config /c.toml":  "/c.toml",
		"--config=/c.toml": "/c.toml",
		"a.toml b.toml":    "", // refused
		"-config a b":      "",
		"a -config b":      "",
		"-confg a":         "",
		"-h":               "",
	} {
		got, err := pathFromArgs("prog", strings.Fields(args), "config.toml", io.Discard)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("%q: got %q, %v", args, got, err)
		}
	}
}
