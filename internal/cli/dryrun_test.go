//go:build !windows

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
		s, tty := startPTY(t)
		code := make(chan int, 1)
		var stderr bytes.Buffer
		go func() { code <- run([]string{"init", "--dry-run"}, tty, tty, &stderr) }()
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

	state := filepath.Join(os.TempDir(), "vario-dry-run", dryRunStateFile)
	f := newFakeServer("x")
	n, err := restoreDryRunState(f, state)
	if err != nil || n == 0 {
		t.Fatalf("restore: %d statements, %v", n, err)
	}
	if !f.databases["vario"] || f.user("vario") == nil || len(f.objects["vario"]) == 0 {
		t.Fatal("the restored fake server lacks database vario, user vario or the schema")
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
