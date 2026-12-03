package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/iotest"
)

func TestSelectOptionKeys(t *testing.T) {
	opts := []string{"one", "two", "three"}
	for _, tc := range []struct {
		name, keys string
		def, want  int
	}{
		{"enter keeps the default", "\r", 1, 1},
		{"down", "\x1b[B\r", 0, 1},
		{"up wraps around", "\x1b[A\r", 0, 2},
		{"down wraps around", "\x1b[B\x1b[B\x1b[B\r", 0, 0},
		{"application cursor mode", "\x1bOB\r", 0, 1},
		{"home and end", "\x1b[F\r", 0, 2},
		{"j and k", "jjk\r", 0, 1},
		{"number moves there", "3\r", 0, 2},
		{"invalid number is ignored", "9\r", 1, 1},
		{"other keys are ignored", "x \t\r", 2, 2},
		{"line feed also selects", "\x1b[B\n", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			got, err := selectOption(bufio.NewReader(strings.NewReader(tc.keys)), &out, opts, tc.def, 80, 0, true, func() { t.Fatal("unexpected interrupt") })
			if err != nil || got != tc.want {
				t.Fatalf("got %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

func TestSelectOptionMultiDigit(t *testing.T) {
	opts := make([]string, 12)
	for i := range opts {
		opts[i] = "db"
	}
	var out bytes.Buffer
	got, err := selectOption(bufio.NewReader(strings.NewReader("12\r")), &out, opts, 0, 80, 0, true, func() {})
	if err != nil || got != 11 {
		t.Fatalf("got %d, %v", got, err)
	}
	// "13" is not an option: the 3 starts a new number.
	got, _ = selectOption(bufio.NewReader(strings.NewReader("13\r")), &out, opts, 0, 80, 0, true, func() {})
	if got != 2 {
		t.Fatalf("got %d", got)
	}
}

func TestSelectOptionEndAndInterrupt(t *testing.T) {
	opts := []string{"a", "b"}
	var out bytes.Buffer
	if _, err := selectOption(bufio.NewReader(strings.NewReader("\x1b[B")), &out, opts, 0, 80, 0, true, func() {}); !errors.Is(err, errInputEnded) {
		t.Fatalf("end of input: %v", err)
	}
	if _, err := selectOption(bufio.NewReader(strings.NewReader("\x04")), &out, opts, 0, 80, 0, true, func() {}); !errors.Is(err, errInputEnded) {
		t.Fatalf("Ctrl-D: %v", err)
	}
	called := false
	selectOption(bufio.NewReader(strings.NewReader("\x03")), &out, opts, 0, 80, 0, true, func() { called = true })
	if !called {
		t.Fatal("Ctrl-C must interrupt")
	}
}

func TestSelectOptionRedrawsInPlace(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	opts := []string{"short", strings.Repeat("x", 30)} // the second wraps at width 20
	var out bytes.Buffer
	if _, err := selectOption(bufio.NewReader(strings.NewReader("\x1b[B\r")), &out, opts, 0, 20, 0, true, func() {}); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "\x1b[3A") {
		t.Fatalf("the redraw must move up over all wrapped rows (3):\n%q", s)
	}
	if !strings.HasSuffix(s, "  ❯ 2) "+opts[1]+"\r\n\x1b[?25h") {
		t.Fatalf("final state must mark the chosen option and show the cursor:\n%q", s)
	}
	if strings.Contains(s, "\x1b[1;36m") {
		t.Fatal("NO_COLOR must disable highlighting")
	}
}

func TestSelectOptionScrolls(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	opts := make([]string, 30)
	for i := range opts {
		opts[i] = fmt.Sprintf("db%02d", i+1)
	}
	var out bytes.Buffer
	// Move down 20 times in a window of 10 rows.
	keys := strings.Repeat("\x1b[B", 20) + "\r"
	got, err := selectOption(bufio.NewReader(strings.NewReader(keys)), &out, opts, 0, 80, 10, false, func() {})
	if err != nil || got != 20 {
		t.Fatalf("got %d, %v", got, err)
	}
	s := out.String()
	last := s[strings.LastIndex(s, "\x1b[J")+len("\x1b[J"):]
	if !strings.Contains(last, "↑ 13 more") || !strings.Contains(last, "❯ 21) db21") || !strings.Contains(last, "↓ 9 more") {
		t.Fatalf("final window:\n%s", last)
	}
	if n := strings.Count(last, ") db"); n != 8 {
		t.Fatalf("the window must show 8 options in 10 rows, showed %d:\n%s", n, last)
	}
	// Each redraw moves up over exactly what the previous one drew (10 rows).
	if strings.Contains(s, "\x1b[11A") || !strings.Contains(s, "\x1b[10A") {
		t.Fatalf("redraw height is wrong:\n%q", s)
	}
}

func TestSelectOptionSplitEscapeSequences(t *testing.T) {
	opts := []string{"one", "two", "three"}
	for _, tc := range []struct {
		name, keys string
		want       int
	}{
		{"down then enter, one byte per read", "\x1b[B\r", 1},
		{"modified arrow keys skip their parameters", "\x1b[1;5B\r", 1},
		{"a lone Escape is ignored and the next key handled", "\x1bj\r", 1},
		{"a lone Escape before Enter", "\x1b\r", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			r := bufio.NewReader(iotest.OneByteReader(strings.NewReader(tc.keys)))
			got, err := selectOption(r, &out, opts, 0, 80, 0, false, func() { t.Fatal("unexpected interrupt") })
			if err != nil || got != tc.want {
				t.Fatalf("got %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

func TestFitsWindow(t *testing.T) {
	long := strings.Repeat("x", 100) // 7 rows at width 16
	if !fitsWindow([]string{"a", long}, 16, 20) {
		t.Fatal("a list that fits without scrolling must use the menu")
	}
	opts := make([]string, 30)
	for i := range opts {
		opts[i] = "db"
	}
	if !fitsWindow(opts, 16, 10) {
		t.Fatal("short options must scroll")
	}
	opts[5] = long
	if fitsWindow(opts, 16, 8) {
		t.Fatal("an option taller than the window must fall back to typed numbers")
	}
}

func TestInterruptedShowsHiddenCursor(t *testing.T) {
	prev := exitProcess
	exitProcess = func(int) {}
	t.Cleanup(func() { exitProcess = prev })
	var out bytes.Buffer
	p := newPrompter(strings.NewReader(""), &out, true)
	p.interrupted()
	if strings.Contains(out.String(), "\x1b[?25h") {
		t.Fatalf("outside a menu no cursor sequence may be written: %q", out.String())
	}
	out.Reset()
	p.cursorHidden = true
	p.interrupted()
	if !strings.HasPrefix(out.String(), "\x1b[?25h") || p.cursorHidden {
		t.Fatalf("an interrupted menu must show the cursor again: %q", out.String())
	}
}
