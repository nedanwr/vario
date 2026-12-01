//go:build !windows

package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/vario/internal/config"
	"github.com/nedanwr/vario/internal/storage/clickhouse"
)

// startInitPTY runs vario with args on a new terminal. A cleanup ends the
// input and waits for the run to exit, also when the test fails before
// reading the exit code, so that a run never outlives its test.
func startInitPTY(t *testing.T, stderr io.Writer, args ...string) (*ptySession, <-chan int) {
	t.Helper()
	s, tty := startPTY(t)
	code := make(chan int, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		code <- run(args, tty, tty, stderr)
	}()
	// Registered after startPTY's cleanup, so it runs before the terminal is
	// closed. Closing it would not stop the run: on macOS a close waits for a
	// blocked read of the terminal. Ctrl-D ends the input at line prompts and
	// menus; it is repeated because a prompt may first take a partly typed
	// line or ask again. A hidden prompt (term.ReadPassword) ignores Ctrl-D,
	// so Enter is sent now and then to get past it. Ctrl-C would exit the
	// test binary.
	t.Cleanup(func() {
		deadline := time.After(15 * time.Second)
		for i := 1; ; i++ {
			keys := "\x04"
			if i%10 == 0 {
				keys = keyEnter
			}
			_, _ = s.master.WriteString(keys)
			select {
			case <-exited:
				return
			case <-deadline:
				t.Errorf("vario %s did not exit after its input ended", strings.Join(args, " "))
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	})
	return s, code
}

// TestDryRunKeepsFakeState runs quick setup in a dry run, then checks that
// a second run's fake server is restored with the database and user that
// the sandbox configuration refers to.
func TestDryRunKeepsFakeState(t *testing.T) {
	isolateHome(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("NO_COLOR", "1")
	t.Setenv(envDebug, "1")

	dryRun := func(keys func(s *ptySession)) string {
		var stderr bytes.Buffer
		s, code := startInitPTY(t, &stderr, "init", "--dry-run")
		keys(s)
		select {
		case c := <-code:
			if c != 0 {
				t.Fatalf("dry run exited with %d: %s\n%s", c, stderr.String(), s.output())
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("dry run did not finish:\n%s", s.output())
		}
		return s.output()
	}

	first := dryRun(func(s *ptySession) {
		s.expect("starts empty")
		s.expect("ClickHouse URL")
		s.send(keyEnter)
		s.expect("❯ 1) Quick setup")
		s.send(keyEnter)
		s.expect("Administrative ClickHouse user")
		s.send(keyEnter)
		s.expect("(input hidden)")
		s.send(dryRunAdminPass + keyEnter)
		s.expect("❯ 1) Apply these changes")
		s.send(keyEnter)
		s.expect("What should Vario collect?")
		s.send(keyEnter)
		s.expect("❯ 1) ")
		s.send(keyEnter)
		s.expect("❯ 1) Save this configuration")
		s.send(keyEnter)
		s.expect("Dry run finished")
	})
	if !strings.Contains(first, "✓ applied") {
		t.Fatalf("nothing was applied:\n%s", first)
	}

	sandbox, err := dryRunSandbox()
	if err != nil {
		t.Fatal(err)
	}
	if home, _ := os.UserHomeDir(); !strings.HasPrefix(sandbox, home+string(filepath.Separator)) {
		t.Fatalf("the sandbox %s is not under the test's home directory %s", sandbox, home)
	}
	state := filepath.Join(sandbox, dryRunStateFile)
	f := newFakeServer("x")
	n, err := restoreDryRunState(f, state)
	if err != nil || n == 0 {
		t.Fatalf("restore: %d statements, %v", n, err)
	}
	// The restored server must be usable by the saved configuration: its
	// operational user signs in with the saved password, holds the privileges
	// it needs and finds the complete schema.
	cfg, err := config.Load(filepath.Join(sandbox, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	pw, err := cfg.Password()
	if err != nil {
		t.Fatal(err)
	}
	restoredSrv := httptest.NewServer(f)
	defer restoredSrv.Close()
	cc := cfg.ClickHouse
	cc.URL = restoredSrv.URL
	client, err := clickhouse.New(cc, pw)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rep, err := client.CheckConnection(ctx)
	if err != nil || !rep.Verified() {
		t.Fatalf("the restored fake server is not ready for %s in %s: %+v, %v", cc.Username, cc.Database, rep, err)
	}

	second := dryRun(func(s *ptySession) {
		s.expect("restored (")
		s.expect("Vario is already configured")
		s.expect("❯ 1) Review and update")
		s.send(keyDown)
		s.expect("❯ 2) Keep the current configuration")
		s.send(keyEnter)
		s.expect("Dry run finished")
	})
	if !strings.Contains(second, "Fake ClickHouse") {
		t.Fatalf("second run:\n%s", second)
	}
}

func TestDryRunNeedsDebug(t *testing.T) {
	isolateHome(t)
	t.Setenv("TMPDIR", t.TempDir())
	for _, v := range []string{"", "0", "false", "no"} {
		t.Setenv(envDebug, v)
		r := vario(t, "", "init", "--dry-run")
		if r.code != ExitUsage || !strings.Contains(r.stderr, "set VARIO_DEBUG=1") {
			t.Fatalf("%s=%q: %+v", envDebug, v, r)
		}
		if h := vario(t, "", "init", "--help"); strings.Contains(h.stdout, "--dry-run") {
			t.Fatalf("%s=%q: --dry-run must be hidden", envDebug, v)
		}
	}
	t.Setenv(envDebug, "TRUE")
	if h := vario(t, "", "init", "--help"); !strings.Contains(h.stdout, "--dry-run") {
		t.Fatal("--dry-run must be listed with VARIO_DEBUG=TRUE")
	}
}

// TestDryRunRefusesRealEndpoints checks that a dry run never connects to a
// URL other than its fake server's, whether typed or passed as a flag.
func TestDryRunRefusesRealEndpoints(t *testing.T) {
	isolateHome(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("NO_COLOR", "1")
	t.Setenv(envDebug, "1")
	var hits atomic.Int32
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "not ClickHouse", http.StatusInternalServerError)
	}))
	defer real.Close()

	// Passed as a flag.
	r := vario(t, "", "init", "--dry-run", "--non-interactive", "--clickhouse-url", real.URL)
	if r.code != ExitUsage || !strings.Contains(r.stderr, "not the fake ClickHouse") {
		t.Fatalf("--clickhouse-url to a real server: %+v", r)
	}

	// Typed at the prompt: refused, and the fake server's URL is accepted.
	s, code := startInitPTY(t, io.Discard, "init", "--dry-run")
	s.expect("ClickHouse URL")
	s.send(real.URL + keyEnter)
	s.expect("not the fake ClickHouse")
	s.expect("ClickHouse URL")
	s.send(keyEnter)
	for _, step := range []struct{ want, keys string }{
		{"❯ 1) Quick setup", keyEnter},
		{"Administrative ClickHouse user", keyEnter},
		{"(input hidden)", dryRunAdminPass + keyEnter},
		{"❯ 1) Apply these changes", keyEnter},
		{"What should Vario collect?", keyEnter},
		{"❯ 1) ", keyEnter},
		{"❯ 1) Save this configuration", keyEnter},
	} {
		s.expect(step.want)
		s.send(step.keys)
	}
	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("dry run exited with %d:\n%s", c, s.output())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("dry run did not finish:\n%s", s.output())
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the real server received %d requests during a dry run", n)
	}
}

func TestDryRunConnectionGuard(t *testing.T) {
	t.Cleanup(func() { dryRunURL = "" })
	dryRunURL = "http://127.0.0.1:18123"
	for _, u := range []string{"http://127.0.0.1:18123", "http://127.0.0.1:18123/"} {
		if err := checkDryRunEndpoint(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"https://ch.example.com:8443", "http://localhost:8123", "http://127.0.0.1:18124"} {
		cc := config.Default().ClickHouse
		cc.URL = u
		if _, err := newCHAdmin(cc, "default", "x"); !errors.Is(err, errDryRunEndpoint) {
			t.Errorf("admin connection to %s during a dry run: %v", u, err)
		}
		if _, err := newCHClient(cc, "x"); !errors.Is(err, errDryRunEndpoint) {
			t.Errorf("connection to %s during a dry run: %v", u, err)
		}
	}
	dryRunURL = ""
	if err := checkDryRunEndpoint("https://ch.example.com:8443"); err != nil {
		t.Fatalf("outside a dry run: %v", err)
	}
}

// TestDryRunResetCommand checks that the printed reset command names only
// the sandbox, also when its path has spaces or quotes.
func TestDryRunResetCommand(t *testing.T) {
	if got, want := removeDirCommand("windows", `C:\Users\O'Brien Smith\AppData\Local\Temp\vario-dry-run`),
		`Remove-Item -Recurse -Force -LiteralPath 'C:\Users\O''Brien Smith\AppData\Local\Temp\vario-dry-run'`; got != want {
		t.Errorf("windows: %s", got)
	}
	// The POSIX command is run: only the sandbox may be removed.
	parent := filepath.Join(t.TempDir(), "it's a dir")
	dir := filepath.Join(parent, "vario-dry-run")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(parent, "keep")
	if err := os.WriteFile(sibling, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := removeDirCommand("linux", dir)
	if out, err := exec.Command("sh", "-c", cmd).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
	if fileExists(dir) || !fileExists(sibling) {
		t.Fatalf("%s removed the wrong files", cmd)
	}
}

// TestDryRunRefusesBusyPort checks that a dry run does not move the fake
// server to another port, which the saved sandbox configuration would not
// name.
func TestDryRunRefusesBusyPort(t *testing.T) {
	isolateHome(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(envDebug, "1")
	ln, err := net.Listen("tcp", dryRunAddr)
	if err != nil {
		t.Skipf("%s is not available: %v", dryRunAddr, err)
	}
	defer ln.Close()
	r := vario(t, "", "init", "--dry-run", "--non-interactive")
	if r.code == 0 || !strings.Contains(r.stderr, dryRunAddr+", which is in use") {
		t.Fatalf("%+v", r)
	}
	if dryRunURL != "" {
		t.Fatalf("a dry run that did not start left dryRunURL = %s", dryRunURL)
	}
}

// TestDryRunRefusesUnsafeSandbox checks that a dry run does not use a
// sandbox that is a symbolic link or accessible by other users.
func TestDryRunRefusesUnsafeSandbox(t *testing.T) {
	isolateHome(t)
	t.Setenv(envDebug, "1")
	sandbox, err := dryRunSandbox()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sandbox, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := vario(t, "", "init", "--dry-run", "--non-interactive"); r.code == 0 || !strings.Contains(r.stderr, "accessible by other users") {
		t.Fatalf("a sandbox with mode 755: %+v", r)
	}
	if err := os.Remove(sandbox); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), sandbox); err != nil {
		t.Fatal(err)
	}
	if r := vario(t, "", "init", "--dry-run", "--non-interactive"); r.code == 0 || !strings.Contains(r.stderr, "is not a directory") {
		t.Fatalf("a sandbox that is a symbolic link: %+v", r)
	}
}
