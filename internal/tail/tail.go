package tail

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"
)

// readSize is the most read from one file per check. A file with more
// waiting is read again straight away, after the others had their turn.
const readSize = 1 << 20

// drainFor is how long a file is still read after its name stops leading
// to it (it was rotated or deleted), in case its program is still writing
// to it before reopening the new one.
const drainFor = 5 * time.Second

// file is a followed file, open for as long as it's followed: after a
// rename, the open file is still the old one, so its last lines are read.
type file struct {
	id     fileID
	path   string // latest name it was found under
	tag    string
	f      *os.File
	offset int64 // where unsent data starts
	// skipping is set inside a line too long to send whole: its start was
	// sent, and the rest up to the next newline is dropped.
	skipping bool
	head     []byte    // the file's first bytes, up to headLen
	size     int64     // size at the last check
	changed  time.Time // when its size last changed
	gone     time.Time // when its name stopped leading to it; zero if it does
}

// Tailer follows the configured files and sends their new lines.
type Tailer struct {
	cfg   *Config
	snd   *sender
	files map[fileID]*file
	// Positions from the state file, for files not yet found again.
	byID       map[fileID]stateEntry
	byPath     map[string]stateEntry
	knownSpecs map[string]bool
	firstScan  bool
	specFound  map[int]bool
	warned     map[string]bool
	dirty      bool
	lastSave   time.Time
	buf        []byte
	now        func() time.Time
	drainFor   time.Duration
}

// New prepares a Tailer, reading the state file. It fails if the state file
// can't be written, rather than finding out after lines were sent.
func New(cfg *Config) (*Tailer, error) {
	st, err := loadState(cfg.StateFile)
	if err != nil {
		log.Printf("%v; starting over, from the end of each file", err)
		st = &state{Version: 1}
	}
	t := &Tailer{
		cfg: cfg, snd: newSender(cfg.Destination), files: make(map[fileID]*file),
		byID: make(map[fileID]stateEntry), byPath: make(map[string]stateEntry), knownSpecs: make(map[string]bool),
		firstScan: true, specFound: make(map[int]bool), warned: make(map[string]bool),
		buf: make([]byte, readSize), now: time.Now, drainFor: drainFor,
	}
	for _, e := range st.Files {
		t.byID[fileID{e.Dev, e.Ino}] = e
		t.byPath[e.Path] = e
	}
	for _, s := range st.Specs {
		t.knownSpecs[s] = true
	}
	if err := saveState(cfg.StateFile, st); err != nil {
		return nil, fmt.Errorf("can't write the state file: %w", err)
	}
	return t, nil
}

// Run follows files until ctx ends, then saves the state.
func (t *Tailer) Run(ctx context.Context) {
	defer t.closeAll()
	for {
		busy := t.tick(ctx)
		if ctx.Err() != nil {
			break
		}
		if busy {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(t.cfg.interval):
		}
		if ctx.Err() != nil {
			break
		}
	}
	t.save(true)
}

// tick finds files, reads what's new in each and sends it. It reports
// whether a file has more waiting than one read takes.
func (t *Tailer) tick(ctx context.Context) (busy bool) {
	start := time.Now()
	found := t.scan()
	if d := time.Since(start); d > t.cfg.interval {
		t.warnOnce("slow", "looking for files took %s, longer than interval_seconds; narrow the [[files]] entries", d.Round(time.Millisecond))
	}

	paths := make([]string, 0, len(found))
	for p := range found {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	seen := make(map[fileID]bool)
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		id := idOf(fi)
		if seen[id] { // a second name for the same file
			continue
		}
		seen[id] = true
		if fl := t.files[id]; fl != nil {
			if fl.path != p {
				fl.path, t.dirty = p, true
			}
			fl.gone = time.Time{}
			continue
		}
		if fl := t.open(p, found[p]); fl != nil {
			seen[fl.id] = true
		}
	}
	if t.firstScan {
		t.recoverRotated()
		t.firstScan, t.dirty = false, true
		for _, s := range t.cfg.Files {
			t.knownSpecs[s.Path] = true
		}
	}
	now := t.now()
	for id, fl := range t.files {
		if !seen[id] && fl.gone.IsZero() {
			fl.gone = now
		}
	}

	sent := true
	for _, fl := range t.sorted() {
		if ctx.Err() != nil {
			break
		}
		more, err := t.pump(fl)
		if err != nil {
			sent = false // the server can't be reached; try again next time
			break
		}
		busy = busy || more
	}
	if sent {
		for id, fl := range t.files {
			if !fl.gone.IsZero() && fl.offset >= fl.size && t.settled(fl) {
				fl.f.Close()
				delete(t.files, id)
				t.dirty = true
			}
		}
	}
	t.save(false)
	return busy
}

// settled reports whether a file whose name has gone has stopped changing.
func (t *Tailer) settled(fl *file) bool {
	last := fl.gone
	if fl.changed.After(last) {
		last = fl.changed
	}
	return t.now().Sub(last) >= t.drainFor
}

// open starts following a newly found file, from where the state file says
// it was left; if it isn't there, from the end on the first check of an
// entry new to the config, otherwise from the start.
func (t *Tailer) open(path string, spec int) *file {
	f, err := os.Open(path)
	if err != nil {
		t.warnOnce("open:"+path, "can't read %s: %v", path, err)
		return nil
	}
	delete(t.warned, "open:"+path)
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil
	}
	id := idOf(fi)
	if t.files[id] != nil { // replaced between listing and opening
		f.Close()
		return nil
	}
	tag := t.cfg.Files[spec].Tag
	if tag == "" {
		tag = printable(filepath.Base(path), 48)
	}
	fl := &file{id: id, path: path, tag: tag, f: f, size: fi.Size(), changed: t.now()}

	switch e, ok := t.saved(fl); {
	case ok:
		fl.offset = e.Offset
	case t.firstScan && !t.knownSpecs[t.cfg.Files[spec].Path]:
		fl.offset = lastLineEnd(f, fl.size)
	}
	fl.readHead()
	t.files[id] = fl
	t.dirty = true
	return fl
}

// saved finds fl's position in the state file: by identity, or failing
// that by name (a restored backup or a filesystem with unstable device
// numbers). Either way the file must start as it did.
func (t *Tailer) saved(fl *file) (stateEntry, bool) {
	for _, e := range []stateEntry{t.byID[fl.id], t.byPath[fl.path]} {
		if e.Path == "" || e.Offset > fl.size || !headIs(fl.f, e) {
			continue
		}
		delete(t.byID, fileID{e.Dev, e.Ino})
		delete(t.byPath, e.Path)
		if e.Tag != "" {
			fl.tag = e.Tag
		}
		return e, true
	}
	return stateEntry{}, false
}

// recoverRotated finds files that were renamed to a name no entry matches
// (app.log to app.log.1) while cairn-tail was stopped, to send what they
// gained after the last save.
func (t *Tailer) recoverRotated() {
	for id, e := range t.byID {
		entries, err := os.ReadDir(filepath.Dir(e.Path))
		if err != nil {
			continue
		}
		for _, de := range entries {
			if !de.Type().IsRegular() {
				continue
			}
			p := filepath.Join(filepath.Dir(e.Path), de.Name())
			fi, err := os.Stat(p)
			if err != nil || idOf(fi) != id {
				continue
			}
			f, err := os.Open(p)
			if err != nil {
				break
			}
			if fi, err = f.Stat(); err != nil || idOf(fi) != id || e.Offset > fi.Size() || !headIs(f, e) {
				f.Close()
				break
			}
			fl := &file{id: id, path: p, tag: e.Tag, f: f, offset: e.Offset, size: fi.Size(), changed: t.now(), gone: t.now()}
			if fl.tag == "" {
				fl.tag = printable(filepath.Base(e.Path), 48)
			}
			fl.readHead()
			t.files[id] = fl
			delete(t.byID, id)
			delete(t.byPath, e.Path)
			break
		}
	}
}

// pump reads what's new in fl and sends it, moving fl's position on only
// once it's sent. It reports whether more is waiting.
func (t *Tailer) pump(fl *file) (bool, error) {
	fi, err := fl.f.Stat()
	if err != nil {
		return false, nil
	}
	size := fi.Size()
	if size < fl.offset || (size != fl.size && !bytes.Equal(fl.readAt(0, len(fl.head)), fl.head)) {
		// Truncated (logrotate's copytruncate), perhaps already rewritten
		// past where it was read up to: start again from the top.
		fl.offset, fl.skipping, fl.head = 0, false, nil
		t.dirty = true
	}
	if size != fl.size {
		fl.size, fl.changed = size, t.now()
	}
	fl.readHead()
	if fl.offset >= size {
		return false, nil
	}

	n, err := fl.f.ReadAt(t.buf[:min(int64(len(t.buf)), size-fl.offset)], fl.offset)
	if n == 0 {
		if err != nil && err != io.EOF {
			t.warnOnce("read:"+fl.path, "can't read %s: %v", fl.path, err)
		}
		return false, nil
	}
	// A gone file's last line is sent even without a newline: nothing more
	// will be added to it.
	final := !fl.gone.IsZero() && t.settled(fl) && fl.offset+int64(n) == size
	limit := t.snd.maxLine()
	lines, used, skipping, cut := split(t.buf[:n], fl.skipping, final, limit)
	if cut {
		t.warnOnce("cut:"+fl.path, "a line in %s is longer than %d KiB; only its start is sent", fl.path, limit/1024)
	}

	msgs := make([]string, 0, len(lines))
	at := t.now().UTC().Format("2006-01-02T15:04:05.000000Z")
	prefix := "<" + strconv.Itoa(t.cfg.facility<<3|t.cfg.severity) + ">1 " + at + " " + t.cfg.Hostname + " " + fl.tag + " - - - "
next:
	for _, l := range lines {
		for _, re := range t.cfg.excludeLines {
			if re.MatchString(l) {
				continue next
			}
		}
		msgs = append(msgs, prefix+l)
	}
	if len(msgs) > 0 {
		if err := t.snd.send(msgs); err != nil {
			return false, err
		}
	}
	if used > 0 {
		fl.offset += int64(used)
		fl.skipping = skipping
		t.dirty = true
	}
	return used > 0 && fl.offset < size, nil
}

// split cuts data into lines. It returns them, how many bytes they used up
// (a partial last line waits for its newline, unless final), and whether
// the data ends inside a line too long to send whole.
func split(data []byte, skipping, final bool, maxLine int) (lines []string, used int, stillSkipping, cut bool) {
	pos := 0
	for pos < len(data) {
		if data[pos] == 0 { // NUL padding, as left by copytruncate
			pos++
			continue
		}
		var line []byte
		if i := bytes.IndexByte(data[pos:], '\n'); i >= 0 {
			line = data[pos : pos+i]
			pos += i + 1
			if skipping {
				skipping = false
				continue
			}
		} else {
			rest := data[pos:]
			switch {
			case skipping:
				pos = len(data)
				continue
			case len(rest) >= maxLine:
				skipping = !final
			case !final:
				return lines, pos, skipping, cut
			}
			line = rest
			pos = len(data)
		}
		s, c := clean(line, maxLine)
		cut = cut || c
		if s != "" {
			lines = append(lines, s)
		}
	}
	return lines, pos, skipping, cut
}

// clean readies a line for sending: no CR at the end or NULs, at most
// maxLine bytes cut at a character boundary. Blank lines come back empty.
func clean(line []byte, maxLine int) (string, bool) {
	line = bytes.TrimRight(line, "\r")
	if bytes.IndexByte(line, 0) >= 0 {
		line = bytes.ReplaceAll(line, []byte{0}, nil)
	}
	cut := false
	if len(line) > maxLine {
		k := maxLine
		for k > maxLine-utf8.UTFMax && !utf8.RuneStart(line[k]) {
			k--
		}
		line, cut = line[:k], true
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return "", cut
	}
	return string(line), cut
}

// lastLineEnd is where the last complete line of a file ends, to start
// following it there rather than mid-line.
func lastLineEnd(f *os.File, size int64) int64 {
	n := min(size, maxLineTCP)
	b := make([]byte, n)
	if _, err := f.ReadAt(b, size-n); err != nil {
		return size
	}
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
		return size - n + int64(i) + 1
	}
	if n == size {
		return 0 // one unfinished line so far: send it once it ends
	}
	return size
}

func (fl *file) readAt(off int64, n int) []byte {
	b := make([]byte, n)
	m, _ := fl.f.ReadAt(b, off)
	return b[:m]
}

// readHead remembers the file's first bytes, as far as it has them.
func (fl *file) readHead() {
	if len(fl.head) < headLen {
		fl.head = fl.readAt(0, headLen)
	}
}

// headIs reports whether f starts as the file recorded in e did.
func headIs(f *os.File, e stateEntry) bool {
	b := make([]byte, e.HeadLen)
	n, _ := f.ReadAt(b, 0)
	return n == e.HeadLen && hashHead(b) == e.Head
}

func (t *Tailer) sorted() []*file {
	out := make([]*file, 0, len(t.files))
	for _, fl := range t.files {
		out = append(out, fl)
	}
	// A rotated file first: its lines came before those of its replacement.
	sort.Slice(out, func(i, j int) bool {
		if gi, gj := !out[i].gone.IsZero(), !out[j].gone.IsZero(); gi != gj {
			return gi
		}
		return out[i].path < out[j].path
	})
	return out
}

// save writes the state file if anything changed, at most once a second
// unless forced.
func (t *Tailer) save(force bool) {
	if !t.dirty || (!force && t.now().Sub(t.lastSave) < time.Second) {
		return
	}
	st := &state{Version: 1}
	for s := range t.knownSpecs {
		st.Specs = append(st.Specs, s)
	}
	sort.Strings(st.Specs)
	for _, fl := range t.files {
		st.Files = append(st.Files, stateEntry{Path: fl.path, Dev: fl.id.Dev, Ino: fl.id.Ino, Offset: fl.offset,
			Tag: fl.tag, Head: hashHead(fl.head), HeadLen: len(fl.head)})
	}
	if err := saveState(t.cfg.StateFile, st); err != nil {
		t.warnOnce("save", "can't save the state file: %v", err)
		return
	}
	delete(t.warned, "save")
	t.dirty, t.lastSave = false, t.now()
}

func (t *Tailer) closeAll() {
	for _, fl := range t.files {
		fl.f.Close()
	}
	t.snd.close()
}

// warnOnce logs a problem once until its key is cleared.
func (t *Tailer) warnOnce(key, format string, args ...any) {
	if !t.warned[key] {
		t.warned[key] = true
		log.Printf(format, args...)
	}
}
