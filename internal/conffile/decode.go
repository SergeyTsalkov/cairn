package conffile

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Decode reads TOML into v, refusing unknown settings so that typos like
// "sesion_key" are caught. name is used in error messages, which never quote
// the file: its lines can hold passwords and keys.
func Decode(b []byte, name string, v any) error {
	dec := toml.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		return nil
	}
	var sm *toml.StrictMissingError
	if errors.As(err, &sm) {
		// Not sm.String(): it quotes the lines around each mistake.
		var unknown []string
		for _, e := range sm.Errors {
			line, _ := e.Position()
			unknown = append(unknown, fmt.Sprintf("%s (line %d)", strings.Join(e.Key(), "."), line))
		}
		return fmt.Errorf("%s: unknown setting: %s", name, strings.Join(unknown, ", "))
	}
	var de *toml.DecodeError
	if errors.As(err, &de) {
		line, _ := de.Position()
		return fmt.Errorf("%s: line %d: %w", name, line, err)
	}
	return fmt.Errorf("%s: %w", name, err)
}
