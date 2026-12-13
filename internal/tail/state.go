package tail

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// fileID is a file's identity: the same across renames, different for a new
// file of the same name.
type fileID struct{ Dev, Ino uint64 }

// headLen is how much of a file's start is remembered, to tell a file from
// a different one that reuses its inode, or from itself truncated and
// rewritten between two checks.
const headLen = 64

// state is what the state file holds.
type state struct {
	Version int `json:"version"`
	// Specs are the [[files]] paths seen before, so that an entry new to the
	// config starts at the end of its files rather than sending their past.
	Specs []string     `json:"specs"`
	Files []stateEntry `json:"files"`
}

type stateEntry struct {
	Path   string `json:"path"`
	Dev    uint64 `json:"dev"`
	Ino    uint64 `json:"ino"`
	Offset int64  `json:"offset"`
	// Tag is the name lines are sent under, kept if the file is renamed.
	Tag string `json:"tag"`
	// Head is a hash of the file's first HeadLen bytes.
	Head    string `json:"head"`
	HeadLen int    `json:"head_len"`
}

func hashHead(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// loadState reads the state file; a missing one is an empty state.
func loadState(path string) (*state, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &state{Version: 1}, nil
	}
	if err != nil {
		return nil, err
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil || s.Version != 1 {
		return nil, fmt.Errorf("%s isn't a cairn-tail state file", path)
	}
	return &s, nil
}

// saveState replaces the state file in one step, so a crash leaves either
// the old or the new one.
func saveState(path string, s *state) error {
	sort.Slice(s.Files, func(i, j int) bool { return s.Files[i].Path < s.Files[j].Path })
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cairn-tail-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
