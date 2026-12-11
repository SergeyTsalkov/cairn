package receiver

import (
	"bufio"
	"strconv"
	"strings"
	"testing"
)

func frames(t *testing.T, in string) []string {
	t.Helper()
	var out []string
	err := readFrames(bufio.NewReaderSize(strings.NewReader(in), 16), func(b []byte) { out = append(out, string(b)) })
	if err != nil {
		t.Fatalf("readFrames(%q): %v", in, err)
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFraming(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   string
		want []string
	}{
		{"newline", "<13>a\n<13>b\n", []string{"<13>a", "<13>b"}},
		{"CRLF", "<13>a\r\n<13>b\r\n", []string{"<13>a", "<13>b"}},
		{"no trailing newline", "<13>a\n<13>b", []string{"<13>a", "<13>b"}},
		{"octet counted", "5 <13>a5 <13>b", []string{"<13>a", "<13>b"}},
		{"octet counted with embedded newline", "8 <13>a\nbc", []string{"<13>a\nbc"}},
		{"mixed, with separators", "5 <13>a\n<13>line\n\n5 <13>b", []string{"<13>a", "<13>line", "<13>b"}},
		{"lines longer than the buffer", "<13>" + strings.Repeat("x", 40) + "\n<13>y\n",
			[]string{"<13>" + strings.Repeat("x", 40), "<13>y"}},
		{"empty", "", nil},
	} {
		if got := frames(t, tt.in); !eq(got, tt.want) {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestFramingTruncates(t *testing.T) {
	long := "<13>" + strings.Repeat("x", MaxMessage+100)
	got := frames(t, long+"\n<13>next\n")
	if len(got) != 2 || len(got[0]) != MaxMessage || got[1] != "<13>next" {
		t.Fatalf("newline: got %d frames, first len %d", len(got), len(got[0]))
	}
	got = frames(t, strconv.Itoa(len(long))+" "+long+"5 <13>z")
	if len(got) != 2 || len(got[0]) != MaxMessage || got[1] != "<13>z" {
		t.Fatalf("octet: got %d frames, first len %d", len(got), len(got[0]))
	}
}

func TestFramingBadHeader(t *testing.T) {
	err := readFrames(bufio.NewReader(strings.NewReader("12x <13>a")), func([]byte) {})
	if err == nil {
		t.Fatal("bad octet header accepted")
	}
}
