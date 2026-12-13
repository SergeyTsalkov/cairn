package tail

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

// rotated matches names of rotated or compressed logs, which a folder skips
// unless its entry gives match patterns: app.log.1, app.log-20261213,
// app.log.2026-12-13, app.log.gz, app.log.old.
var rotated = regexp.MustCompile(`(?i)(\.\d+|[-_.]\d{8}(\d{2,6})?|[-_.]\d{4}-\d{2}-\d{2}([-_T.]?\d{2}(\d{2}){0,2})?|\.(gz|bz2|xz|zst|lz4|zip|tgz|z|old|bak))$`)

// scan lists the files the config's entries match now, each with the index
// of the first entry that matches it.
func (t *Tailer) scan() map[string]int {
	out := make(map[string]int)
	for i, spec := range t.cfg.Files {
		n := len(out)
		matches, _ := filepath.Glob(spec.Path) // the pattern was checked at load
		for _, m := range matches {
			fi, err := os.Stat(m)
			switch {
			case err != nil:
				t.warnOnce("stat:"+m, "can't read %s: %v", m, err)
			case fi.IsDir():
				t.scanDir(m, i, spec, out)
			case fi.Mode().IsRegular():
				if !excluded(m, spec) {
					add(out, m, i)
				}
			}
		}
		// Say so when an entry finds nothing, but only once until it does.
		if len(out) == n && !t.specFound[i] {
			t.warnOnce("empty:"+spec.Path, "no files found at %s yet; will keep looking", spec.Path)
		} else if len(out) > n {
			delete(t.warned, "empty:"+spec.Path)
			t.specFound[i] = true
		}
	}
	return out
}

func (t *Tailer) scanDir(root string, i int, spec FileSpec, out map[string]int) {
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) { // gone since it was listed
				t.warnOnce("walk:"+p, "can't read %s: %v", p, err)
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p != root && !spec.recursive() {
				return filepath.SkipDir
			}
			return nil
		}
		if !wanted(d.Name(), spec) || excluded(p, spec) {
			return nil
		}
		switch {
		case d.Type().IsRegular():
		case d.Type()&fs.ModeSymlink != 0:
			// A link to a file is followed; links to folders aren't, which
			// rules out loops.
			if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
				return nil
			}
		default:
			return nil
		}
		add(out, p, i)
		return nil
	})
}

func wanted(name string, spec FileSpec) bool {
	if len(spec.Match) == 0 {
		return !rotated.MatchString(name)
	}
	for _, m := range spec.Match {
		if ok, _ := filepath.Match(m, name); ok {
			return true
		}
	}
	return false
}

func excluded(path string, spec FileSpec) bool {
	for _, re := range spec.exclude {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}

func add(out map[string]int, path string, i int) {
	if _, ok := out[path]; !ok {
		out[path] = i
	}
}
