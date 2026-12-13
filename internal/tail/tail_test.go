package tail

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// server is a fake syslog server: TCP with octet-counted frames.
type server struct {
	t    *testing.T
	ln   net.Listener
	mu   sync.Mutex
	msgs []string
	conn []net.Conn
}

func newServer(t *testing.T, addr string) *server {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{t: t, ln: ln}
	t.Cleanup(s.close)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conn = append(s.conn, c)
			s.mu.Unlock()
			go s.read(c)
		}
	}()
	return s
}

func (s *server) read(c net.Conn) {
	r := bufio.NewReader(c)
	for {
		ns, err := r.ReadString(' ')
		if err != nil {
			return
		}
		n, err := strconv.Atoi(strings.TrimSpace(ns))
		if err != nil {
			s.t.Errorf("bad frame length %q", ns)
			return
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return
		}
		s.mu.Lock()
		s.msgs = append(s.msgs, string(b))
		s.mu.Unlock()
	}
}

func (s *server) close() {
	s.ln.Close()
	s.mu.Lock()
	for _, c := range s.conn {
		c.Close()
	}
	s.conn = nil
	s.mu.Unlock()
}

// dropConns closes the server's side of every connection.
func (s *server) dropConns() {
	s.mu.Lock()
	for _, c := range s.conn {
		c.Close()
	}
	s.conn = nil
	s.mu.Unlock()
}

// take waits for n messages and returns "tag: message" for each, in order.
func (s *server) take(n int) []string {
	s.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.mu.Lock()
		got := len(s.msgs)
		s.mu.Unlock()
		if got >= n || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // anything extra arrives too
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, m := range s.msgs {
		// <14>1 2026-12-13T10:00:00.000000Z host tag - - - message
		f := strings.SplitN(m, " ", 8)
		if len(f) != 8 || f[0] != "<14>1" || f[2] != "testhost" {
			s.t.Errorf("bad message %q", m)
			continue
		}
		out = append(out, f[3]+": "+f[7])
	}
	s.msgs = nil
	return out
}

type harness struct {
	t     *testing.T
	dir   string
	srv   *server
	cfg   *Config
	tl    *Tailer
	clock time.Time
}

// setup writes a config with the given [[files]] entries (paths relative to
// the test's folder) and starts a fake server for it.
func setup(t *testing.T, files string) *harness {
	h := &harness{t: t, dir: t.TempDir(), clock: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	h.srv = newServer(t, "127.0.0.1:0")
	port := h.srv.ln.Addr().(*net.TCPAddr).Port
	cfg, err := Parse([]byte(fmt.Sprintf("hostname = \"testhost\"\n%s\n[destination]\nhost = \"127.0.0.1\"\nport = %d\nprotocol = \"tcp\"\n", files, port)), "test", h.dir)
	if err != nil {
		t.Fatal(err)
	}
	h.cfg = cfg
	h.start()
	return h
}

// start begins a run, as cairn-tail starting.
func (h *harness) start() {
	h.t.Helper()
	tl, err := New(h.cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	tl.now = func() time.Time { return h.clock }
	h.tl = tl
	h.t.Cleanup(tl.closeAll)
}

// stop ends a run, as at SIGTERM.
func (h *harness) stop() {
	h.tl.save(true)
	h.tl.closeAll()
}

func (h *harness) tick() {
	h.t.Helper()
	for h.tl.tick(context.Background()) {
	}
}

func (h *harness) path(name string) string { return filepath.Join(h.dir, name) }

func (h *harness) write(name, s string) {
	h.t.Helper()
	p := h.path(name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		h.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		h.t.Fatal(err)
	}
}

// expect ticks, then checks exactly these messages arrived. Lines from
// different files may come in any order.
func (h *harness) expect(want ...string) {
	h.t.Helper()
	h.tick()
	got := h.srv.take(len(want))
	sort.Strings(got)
	want = append([]string(nil), want...)
	sort.Strings(want)
	if len(want) == 0 {
		want = nil
	}
	if !reflect.DeepEqual(got, want) {
		h.t.Errorf("got  %q\nwant %q", got, want)
	}
}

// expectInOrder is expect, in exactly this order.
func (h *harness) expectInOrder(want ...string) {
	h.t.Helper()
	h.tick()
	if got := h.srv.take(len(want)); !reflect.DeepEqual(got, want) {
		h.t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestFollow(t *testing.T) {
	h := setup(t, "[[files]]\npath = \"app.log\"\n")
	h.write("app.log", "from before the first start\nunfinished")
	h.expect() // the first start begins at the end of the last full line
	h.write("app.log", " line\n")
	h.expect("app.log: unfinished line")

	h.write("app.log", "one\r\n\n   \ntwo\npart")
	h.expect("app.log: one", "app.log: two")
	h.write("app.log", "ial\n")
	h.expect("app.log: partial")
}

func TestRotateByRenaming(t *testing.T) {
	h := setup(t, "[[files]]\npath = \"logs/\"\n")
	h.write("logs/app.log", "")
	h.expect()
	// The program still has the old file open when it's renamed.
	old, _ := os.OpenFile(h.path("logs/app.log"), os.O_WRONLY|os.O_APPEND, 0)
	defer old.Close()
	old.WriteString("before\n")
	os.Rename(h.path("logs/app.log"), h.path("logs/app.log.1"))
	old.WriteString("after the rename\n")
	h.write("logs/app.log", "new file\n")
	h.expectInOrder("app.log: before", "app.log: after the rename", "app.log: new file")

	old.WriteString("late\n") // before the program reopens its log
	h.expect("app.log: late")
	if len(h.tl.files) != 2 {
		t.Errorf("following %d files", len(h.tl.files))
	}
	h.clock = h.clock.Add(drainFor)
	h.expect()
	if len(h.tl.files) != 1 {
		t.Errorf("old file still open: %d files", len(h.tl.files))
	}
}

// With a match that includes rotated names, the renamed file is still the
// same file: it isn't sent again.
func TestRenameStillMatched(t *testing.T) {
	h := setup(t, "[[files]]\npath = \"logs\"\nmatch = [\"app.log*\"]\n")
	h.write("logs/app.log", "")
	h.expect()
	h.write("logs/app.log", "one\n")
	h.expect("app.log: one")
	os.Rename(h.path("logs/app.log"), h.path("logs/app.log.1"))
	h.write("logs/app.log", "two\n")
	h.expect("app.log: two")
	h.clock = h.clock.Add(time.Hour)
	h.expect()
}

func TestCopyTruncate(t *testing.T) {
	h := setup(t, "[[files]]\npath = \"app.log\"\n")
	h.write("app.log", "")
	h.expect()
	h.write("app.log", "2026-12-13 one\n2026-12-13 two\n")
	h.expect("app.log: 2026-12-13 one", "app.log: 2026-12-13 two")

	os.Truncate(h.path("app.log"), 0)
	h.write("app.log", "2026-12-14 three\n")
	h.expect("app.log: 2026-12-14 three")

	// Truncated and written past the old position between two checks.
	os.Truncate(h.path("app.log"), 0)
	h.write("app.log", "2026-12-15 four, longer than all before it\n")
	h.expect("app.log: 2026-12-15 four, longer than all before it")

	// A program writing without O_APPEND leaves NULs where the old data was.
	f, _ := os.OpenFile(h.path("app.log"), os.O_WRONLY, 0)
	n, _ := f.Seek(0, io.SeekEnd)
	os.Truncate(h.path("app.log"), 0)
	f.WriteAt([]byte("five\nsi\x00x\n"), n)
	f.Close()
	h.expect("app.log: five", "app.log: six")
}

func TestLongLines(t *testing.T) {
	h := setup(t, "[[files]]\npath = \"app.log\"\n")
	h.write("app.log", "")
	h.expect()
	long := strings.Repeat("é", maxLineTCP) // 2 bytes each: cut on a character boundary
	h.write("app.log", long+"\nnext\n")
	h.tick()
	got := h.srv.take(2)
	if len(got) != 2 || got[0] != "app.log: "+long[:maxLineTCP] || got[1] != "app.log: next" {
		t.Errorf("long line: %d messages, first %d bytes", len(got), len(got[0]))
	}

	// Too long and unfinished: its start is sent now, the rest dropped.
	h.write("app.log", strings.Repeat("x", maxLineTCP+10))
	h.tick()
	if got := h.srv.take(1); len(got) != 1 || len(got[0]) != len("app.log: ")+maxLineTCP {
		t.Errorf("unfinished long line: %d", len(got))
	}
	h.write("app.log", strings.Repeat("y", 10)+"\nafter\n")
	h.expect("app.log: after")
}

func TestExcludeLines(t *testing.T) {
	h := setup(t, "exclude_lines = ['^GET /health']\n[[files]]\npath = \"app.log\"\ntag = \"web app\"\n")
	h.write("app.log", "")
	h.expect()
	h.write("app.log", "GET /health 200\nGET / 200\n")
	h.expect("web_app: GET / 200")
}

func TestFolders(t *testing.T) {
	h := setup(t, `[[files]]
path = "a"
exclude = ['/skip/']

[[files]]
path = "b"
recursive = false
tag = "b-files"

[[files]]
path = "c/*/logs"
match = ["apache*.log"]
`)
	for _, f := range []string{"a/x.log", "a/x.log.1", "a/x.log-20261213", "a/x.log.gz", "a/sub/y.txt", "a/skip/z.log",
		"b/top.log", "b/sub/deep.log", "c/site1/logs/apache-access.log", "c/site1/logs/other.log", "c/site2/logs/sub/apache.log"} {
		h.write(f, "")
	}
	h.expect()
	for _, f := range []string{"a/x.log", "a/x.log.1", "a/x.log-20261213", "a/x.log.gz", "a/sub/y.txt", "a/skip/z.log",
		"b/top.log", "b/sub/deep.log", "c/site1/logs/apache-access.log", "c/site1/logs/other.log", "c/site2/logs/sub/apache.log"} {
		h.write(f, f+"\n")
	}
	h.expect("x.log: a/x.log", "y.txt: a/sub/y.txt", "b-files: b/top.log", "apache-access.log: c/site1/logs/apache-access.log",
		"apache.log: c/site2/logs/sub/apache.log")

	// Folders and files created later are found, and read from the start.
	h.write("a/new/deeper/n.log", "new\n")
	h.write("c/site3/logs/apache.log", "site3\n")
	h.expect("n.log: new", "apache.log: site3")
}

func TestResume(t *testing.T) {
	h := setup(t, "[[files]]\npath = \"logs\"\n")
	h.write("logs/app.log", "")
	h.write("logs/rotated.log", "")
	h.expect()
	h.write("logs/app.log", "one\n")
	h.write("logs/rotated.log", "r1\n")
	h.expect("app.log: one", "rotated.log: r1")
	h.stop()

	// While stopped: more lines, a new file, and a rotation.
	h.write("logs/app.log", "two\n")
	h.write("logs/new.log", "created while stopped\n")
	h.write("logs/rotated.log", "r2\n")
	os.Rename(h.path("logs/rotated.log"), h.path("logs/rotated.log.1"))
	h.write("logs/rotated.log", "r3\n")

	h.start()
	h.expect("app.log: two", "new.log: created while stopped", "rotated.log: r2", "rotated.log: r3")
	h.stop()
	h.start()
	h.expect()
	// The rotated file's remainder came before its replacement's lines.
	h.write("logs/rotated.log", "r4\n")
	h.expect("rotated.log: r4")
	h.stop()
	h.start()
	h.expect()
}

// A file replaced by another with the same name and inode (or a restored
// backup) is read from the start, not from the old position.
func TestResumeChecksContent(t *testing.T) {
	h := setup(t, "[[files]]\npath = \"app.log\"\n")
	h.write("app.log", "")
	h.expect()
	h.write("app.log", "first file, line one\n")
	h.expect("app.log: first file, line one")
	h.stop()
	os.WriteFile(h.path("app.log"), []byte("second file, which is longer\n"), 0o644)
	h.start()
	h.expect("app.log: second file, which is longer")
}

// An entry added to the config starts at the end of its existing files;
// files that appear later are read whole.
func TestNewEntry(t *testing.T) {
	h := setup(t, "[[files]]\npath = \"a\"\n")
	h.write("a/a.log", "")
	h.expect()
	h.stop()
	h.write("b/old.log", "old\n")
	h.cfg.Files = append(h.cfg.Files, FileSpec{Path: h.path("b")})
	h.start()
	h.expect()
	h.write("b/new.log", "new\n")
	h.write("b/old.log", "more\n")
	h.expect("old.log: more", "new.log: new")
}

func TestServerDown(t *testing.T) {
	h := setup(t, "[[files]]\npath = \"app.log\"\n")
	h.write("app.log", "")
	h.expect()
	addr := h.srv.ln.Addr().String()

	// The server closes the connection: nothing written after is lost.
	h.write("app.log", "one\n")
	h.expect("app.log: one")
	h.srv.dropConns()
	time.Sleep(20 * time.Millisecond)
	h.write("app.log", "two\n")
	h.expect("app.log: two")

	// The server is down: lines wait in the file.
	h.srv.close()
	h.write("app.log", "three\n")
	h.tick()
	h.write("app.log", "four\n")
	h.tick()
	h.srv = newServer(t, addr)
	h.tl.snd.retryAt = time.Time{}
	h.expect("app.log: three", "app.log: four")
}

func TestUDP(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	dir := t.TempDir()
	cfg, err := Parse([]byte(fmt.Sprintf("hostname = \"h\"\nfacility = \"local0\"\nseverity = \"notice\"\n[destination]\nhost = \"127.0.0.1\"\nport = %d\n[[files]]\npath = \"app.log\"\n",
		pc.LocalAddr().(*net.UDPAddr).Port)), "test", dir)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "app.log"), nil, 0o644)
	tl, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tl.closeAll()
	tl.tick(context.Background())
	f, _ := os.OpenFile(filepath.Join(dir, "app.log"), os.O_WRONLY|os.O_APPEND, 0)
	// A long line is cut to fit a datagram, and doesn't hold up the next.
	f.WriteString("hello\n" + strings.Repeat("x", 20000) + "\nworld\n")
	f.Close()
	tl.tick(context.Background())
	var got []string
	pc.SetReadDeadline(time.Now().Add(2 * time.Second))
	for range 3 {
		b := make([]byte, 65536)
		n, _, err := pc.ReadFrom(b)
		if err != nil {
			t.Fatal(err)
		}
		m := string(b[:n])
		msg := m[strings.LastIndex(m, " ")+1:]
		if len(msg) > 10 {
			msg = fmt.Sprintf("%d bytes", len(msg))
		}
		got = append(got, m[:5]+" "+msg)
	}
	want := []string{"<133> hello", fmt.Sprintf("<133> %d bytes", maxLineUDP), "<133> world"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestConfig(t *testing.T) {
	base := "[destination]\nhost = \"logs.example.com\"\nport = 514\n[[files]]\npath = \"logs\"\n"
	c, err := Parse([]byte(base), "t", "/etc/cairn")
	if err != nil {
		t.Fatal(err)
	}
	if c.Destination.Protocol != "udp" || c.interval != time.Second || c.StateFile != "/etc/cairn/cairn-tail.state" ||
		c.Files[0].Path != "/etc/cairn/logs" || !c.Files[0].recursive() || c.facility != 1 || c.severity != 6 || c.Hostname == "" {
		t.Errorf("defaults: %+v", c)
	}
	for text, want := range map[string]time.Duration{"0.25": 250 * time.Millisecond, "2": 2 * time.Second, "0.1": 100 * time.Millisecond, "10": 10 * time.Second} {
		if c, err := Parse([]byte("interval_seconds = "+text+"\n"+base), "t", "/etc"); err != nil || c.interval != want {
			t.Errorf("interval_seconds = %s: %v, %v", text, c, err)
		}
	}
	if c, _ := Parse([]byte("state_file = \"/var/lib/x.state\"\n"+base), "t", "/etc"); c.StateFile != "/var/lib/x.state" {
		t.Errorf("state file: %s", c.StateFile)
	}
	for name, cfg := range map[string]string{
		"no host":       "[destination]\nport = 514\n[[files]]\npath = \"x\"\n",
		"no port":       "[destination]\nhost = \"h\"\n[[files]]\npath = \"x\"\n",
		"protocol":      "[destination]\nhost = \"h\"\nport = 1\nprotocol = \"tls\"\n[[files]]\npath = \"x\"\n",
		"no files":      "[destination]\nhost = \"h\"\nport = 1\n",
		"facility":      "facility = \"nope\"\n" + base,
		"severity":      "severity = \"loud\"\n" + base,
		"interval":      "interval_seconds = -1\n" + base,
		"zero interval": "interval_seconds = 0\n" + base,
		"too often":     "interval_seconds = 0.05\n" + base,
		"too seldom":    "interval_seconds = 11\n" + base,
		"not a number":  "interval_seconds = nan\n" + base,
		"text interval": "interval_seconds = \"1s\"\n" + base,
		"bad regexp":    "exclude_lines = ['(']\n" + base,
		"match folder":  base + "match = [\"a/*.log\"]\n",
		"unknown":       "dest = 1\n" + base,
		"empty path":    "[destination]\nhost = \"h\"\nport = 1\n[[files]]\ntag = \"x\"\n",
		"file exclude":  base + "exclude = ['[']\n",
		"glob in match": base + "match = [\"[\"]\n",
	} {
		if _, err := Parse([]byte(cfg), "t", "/etc"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRotatedNames(t *testing.T) {
	for name, want := range map[string]bool{
		"app.log": false, "access_log": false, "app-2026-12-13.log": false, "v1.2.log": false,
		"app.log.1": true, "app.log.10": true, "app.log-20261213": true, "app.log-2026121304": true,
		"app.log.2026-12-13": true, "app.log.gz": true, "app.log.1.gz": true, "app.log.old": true, "app.log.ZST": true,
	} {
		if rotated.MatchString(name) != want {
			t.Errorf("%s: rotated = %v", name, !want)
		}
	}
}

func TestStateFileMustBeWritable(t *testing.T) {
	cfg, err := Parse([]byte("state_file = \"/nonexistent/dir/x.state\"\n[destination]\nhost = \"h\"\nport = 1\n[[files]]\npath = \"x\"\n"), "t", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "can't write the state file") {
		t.Errorf("got %v", err)
	}
}
