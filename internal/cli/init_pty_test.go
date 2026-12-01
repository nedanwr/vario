//go:build !windows

package cli

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/nedanwr/vario/internal/config"
	"github.com/nedanwr/vario/internal/sources/t3code/t3codetest"
)

// ptySession drives the CLI on a pseudo-terminal, as a person at a keyboard
// would: menus use the arrow keys and passwords are read with echo off.
type ptySession struct {
	t      *testing.T
	master *os.File
	mu     sync.Mutex
	out    bytes.Buffer
	pos    int // output before pos has been matched by expect
	done   chan struct{}
}

func startPTY(t *testing.T) (s *ptySession, tty *os.File) {
	t.Helper()
	master, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	if err := pty.Setsize(master, &pty.Winsize{Rows: 40, Cols: 120}); err != nil {
		t.Fatal(err)
	}
	s = &ptySession{t: t, master: master, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			s.mu.Lock()
			s.out.Write(buf[:n])
			s.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		tty.Close()
		master.Close()
		select {
		case <-s.done:
		case <-time.After(5 * time.Second):
		}
	})
	return s, tty
}

// expect waits for text to appear after the previous match.
func (s *ptySession) expect(text string) {
	s.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		s.mu.Lock()
		out := s.out.String()
		s.mu.Unlock()
		if i := strings.Index(out[s.pos:], text); i >= 0 {
			s.pos += i + len(text)
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("timed out waiting for %q; output since the last match:\n%s", text, out[s.pos:])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *ptySession) send(keys string) {
	s.t.Helper()
	if _, err := s.master.WriteString(keys); err != nil {
		s.t.Fatal(err)
	}
}

func (s *ptySession) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

const (
	keyUp    = "\x1b[A"
	keyDown  = "\x1b[B"
	keyEnter = "\r"
)

// TestInitQuickSetupOnTerminal runs quick setup end to end on a terminal,
// choosing every option with the arrow keys and Enter.
func TestInitQuickSetupOnTerminal(t *testing.T) {
	cfgPath, _ := isolate(t)
	t.Setenv("NO_COLOR", "1")
	fix := t3codetest.New(t)
	ch, url := guidedFake(t)
	s, tty := startPTY(t)

	code := make(chan int, 1)
	var stderr bytes.Buffer
	go func() { code <- run([]string{"init", "--t3code-path", fix.Path}, tty, tty, &stderr) }()

	s.expect("ClickHouse URL")
	s.send(url + keyEnter)

	s.expect("How should Vario connect to ClickHouse?")
	s.expect("(↑/↓ to move, Enter to select, or type a number)")
	s.expect("❯ 1) Quick setup")
	// Down to custom setup and manual, then back up to quick setup.
	s.send(keyDown)
	s.expect("❯ 2) Custom setup")
	s.send(keyDown)
	s.expect("❯ 3) Manual")
	s.send(keyUp + keyUp)
	s.expect("❯ 1) Quick setup")
	s.send(keyEnter)

	s.expect("Administrative ClickHouse user")
	s.send(keyEnter)
	s.expect("Password for default (input hidden)")
	s.send("adminpw" + keyEnter)

	s.expect("Planned changes in ClickHouse")
	s.expect("❯ 1) Apply these changes")
	s.send(keyEnter)
	s.expect("✓ connected as vario")

	s.expect("What should Vario collect?")
	s.expect("❯ 1) Metrics only")
	s.send(keyEnter)

	s.expect("❯ 1) Collect from T3 Code")
	s.send(keyEnter)

	s.expect("❯ 1) Save this configuration")
	s.send(keyEnter)
	s.expect("✓ Configuration saved")

	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("init exited with %d: %s\n%s", c, stderr.String(), s.output())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("init did not finish:\n%s", s.output())
	}

	out := s.output()
	if n := strings.Count(out, "↑/↓ to move"); n != 1 {
		t.Errorf("the key hint was shown %d times, want once", n)
	}
	if strings.Contains(out, "adminpw") {
		t.Error("the administrative password was echoed")
	}
	if strings.Contains(out, "\x1b[1;36m") {
		t.Error("colors were used despite NO_COLOR")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClickHouse.Database != "vario" || cfg.ClickHouse.Username != "vario" || cfg.Privacy.Mode != config.ModeMetrics {
		t.Fatalf("config: %+v %+v", cfg.ClickHouse, cfg.Privacy)
	}
	if sc, ok := cfg.Source(config.SourceT3Code); !ok || !sc.Enabled || sc.Path != fix.Path {
		t.Fatalf("T3 Code source: %+v", sc)
	}
	if u := ch.user("vario"); u == nil || u.admin {
		t.Fatal("quick setup must create a non-administrative user vario")
	}
}
