package cli

// `vario init --dry-run` runs the setup wizard against a fake, in-memory
// ClickHouse server and a sandbox configuration directory, so that every
// prompt can be tried without touching a real ClickHouse server or
// ~/.vario. It is a debugging tool: the flag is hidden and refused unless
// $VARIO_DEBUG is set (see debugEnabled):
//
//	VARIO_DEBUG=1 vario init --dry-run

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/nedanwr/vario/internal/config"
	"github.com/nedanwr/vario/internal/storage/clickhouse"
)

// dryRunURL is the fake server's endpoint while a dry run is active.
var dryRunURL string

// envDebug enables debugging tools such as `vario init --dry-run`.
const envDebug = "VARIO_DEBUG"

// debugEnabled reports whether $VARIO_DEBUG is set to a true value (1, t,
// true, TRUE, ...).
func debugEnabled() bool {
	on, err := strconv.ParseBool(os.Getenv(envDebug))
	return err == nil && on
}

// addDryRunFlag adds --dry-run, shown in the help only with $VARIO_DEBUG.
func addDryRunFlag(f *pflag.FlagSet, v *bool) {
	f.BoolVar(v, "dry-run", false, "debugging: try the wizard against a fake ClickHouse and a sandbox directory (needs $"+envDebug+")")
	if !debugEnabled() {
		_ = f.MarkHidden("dry-run")
	}
}

// dryRunAddr is the fake server's address.
const dryRunAddr = "127.0.0.1:18123"

// Credentials and objects the fake server starts with.
const (
	dryRunAdminUser = "default"
	dryRunAdminPass = "admin"
	dryRunExistDB   = "analytics"
	dryRunExistUser = "collector"
	dryRunExistPass = "collector"
)

// startDryRun points the configuration at a sandbox directory and starts the
// fake ClickHouse server. stop shuts the server down.
func (a *app) startDryRun() (stop func(), err error) {
	if !debugEnabled() {
		return nil, withCode(ExitUsage, fmt.Errorf("--dry-run is a debugging tool; set %s=1 to use it", envDebug))
	}
	dir, err := dryRunSandbox()
	if err != nil {
		return nil, fmt.Errorf("dry run: %w", err)
	}
	// Everything init writes (configuration, password file, pending
	// credentials, default data directory) lands in the sandbox.
	a.configPath = filepath.Join(dir, "config.toml")
	os.Setenv(config.EnvHome, dir)
	os.Unsetenv(config.EnvConfig)
	os.Unsetenv(config.EnvPassword)

	f := newFakeServer("unused-catch-all-"+fmt.Sprint(os.Getpid()), dryRunExistDB)
	f.addUser(dryRunAdminUser, dryRunAdminPass, "users_xml", true)
	f.addUser(dryRunExistUser, dryRunExistPass, "local_directory", false)
	// The fake server's changes are kept in the sandbox next to the
	// configuration, so a second run finds the database and user that the
	// saved configuration refers to.
	state := filepath.Join(dir, dryRunStateFile)
	restored, err := restoreDryRunState(f, state)
	if err != nil {
		return nil, fmt.Errorf("dry run: restore the fake ClickHouse from %s (remove the sandbox to start fresh): %w", dir, err)
	}
	f.onChange = func(stmt string) error {
		if err := appendDryRunState(state, stmt); err != nil {
			fmt.Fprintf(a.stderr, "dry run: save the fake ClickHouse state: %v; the fake ClickHouse stops serving\n", err)
			return err
		}
		return nil
	}
	fakeState := "starts empty"
	if restored > 0 {
		fakeState = fmt.Sprintf("restored (%s)", plural(restored, "change"))
	}

	// A fixed port keeps the endpoint saved in the sandbox valid from one dry
	// run to the next. Another port would leave the saved configuration
	// pointing at an endpoint the dry run refuses, so a busy port is an error.
	ln, err := net.Listen("tcp", dryRunAddr)
	if err != nil {
		return nil, fmt.Errorf("dry run: the fake ClickHouse needs %s, which is in use (is another dry run running?): %w", dryRunAddr, err)
	}
	// The timeouts bound how long a stalled client can keep a request open.
	srv := &http.Server{Handler: f, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(a.stderr, "dry run: fake ClickHouse stopped: %v\n", err)
		}
	}()
	dryRunURL = "http://" + ln.Addr().String()

	fmt.Fprintf(a.stdout, `┌─ DRY RUN ─────────────────────────────────────────────────────────────
│ Nothing real is changed: ClickHouse is a fake in-memory server and the
│ configuration is written to a sandbox, not ~/.vario.
│
│   Sandbox            %s
│   Fake ClickHouse    %s (the default endpoint), %s
│   Admin login        %s / %s
│   Existing database  %s
│   Existing user      %s / %s (no privileges yet)
│
│ The configuration and the fake server's changes are kept in the
│ sandbox, so a second run shows the "already configured" flow.
│ To start fresh:  %s
└───────────────────────────────────────────────────────────────────────

`, dir, dryRunURL, fakeState, dryRunAdminUser, dryRunAdminPass, dryRunExistDB, dryRunExistUser, dryRunExistPass, removeDirCommand(runtime.GOOS, dir))
	return func() {
		_ = srv.Close()
		// srv.Close closes only listeners Serve has started using; if its
		// goroutine has not run yet, the port would stay bound.
		_ = ln.Close()
		dryRunURL = ""
		fmt.Fprintf(a.stdout, "\n(Dry run finished. The fake ClickHouse is gone; the commands above would use your real\nconfiguration. The sandbox configuration is in %s.)\n", dir)
	}, nil
}

// dryRunSandbox returns the sandbox directory, creating it if needed. It is
// in the user's cache directory rather than the temporary directory, which
// other users can write to on some systems, and an existing sandbox is used
// only if it is a real directory private to the user: a dry run restores the
// fake server's state from it.
func dryRunSandbox() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("find a directory for the sandbox: %w", err)
	}
	dir := filepath.Join(base, "vario", "dry-run")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	switch {
	case st.Mode()&os.ModeSymlink != 0 || !st.IsDir():
		return "", fmt.Errorf("the sandbox %s is not a directory; remove it", dir)
	case !ownedByCurrentUser(st):
		return "", fmt.Errorf("the sandbox %s belongs to another user; remove it", dir)
	case runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0:
		return "", fmt.Errorf("the sandbox %s is accessible by other users (mode %o); remove it", dir, st.Mode().Perm())
	}
	return dir, nil
}

// removeDirCommand returns a command that deletes dir in the usual shell of
// goos (PowerShell on Windows), quoted so that a path with spaces or other
// special characters names only dir.
func removeDirCommand(goos, dir string) string {
	if goos == "windows" {
		return "Remove-Item -Recurse -Force -LiteralPath '" + strings.ReplaceAll(dir, "'", "''") + "'"
	}
	return "rm -rf -- '" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
}

// dryRunStateFile holds the statements that changed the fake server, one
// JSON string per line.
const dryRunStateFile = "fake-clickhouse.jsonl"

func restoreDryRunState(f *fakeCH, path string) (int, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var stmts []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		var q string
		if err := json.Unmarshal(sc.Bytes(), &q); err != nil {
			return 0, err
		}
		stmts = append(stmts, q)
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return len(stmts), f.replay(stmts)
}

// replay applies statements recorded by onChange, restoring an earlier
// state. It returns the first statement that failed.
func (f *fakeCH) replay(stmts []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range stmts {
		if err := f.apply(q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
		f.stmts = append(f.stmts, q)
	}
	return nil
}

func appendDryRunState(path, stmt string) error {
	b, err := json.Marshal(stmt)
	if err != nil {
		return err
	}
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := fh.Write(append(b, '\n')); err != nil {
		fh.Close()
		return err
	}
	return fh.Close()
}

// errDryRunEndpoint refuses an endpoint other than the fake server's during
// a dry run, so that a typed or passed URL cannot reach a real server.
var errDryRunEndpoint = errors.New("is not the fake ClickHouse of this dry run; a dry run never connects to a real server")

// checkDryRunEndpoint returns an error during a dry run if u is not the fake
// server's endpoint. Outside a dry run it accepts every URL.
func checkDryRunEndpoint(u string) error {
	if dryRunURL == "" || config.NormalizeEndpoint(u) == config.NormalizeEndpoint(dryRunURL) {
		return nil
	}
	return fmt.Errorf("%s %w (use %s)", u, errDryRunEndpoint, dryRunURL)
}

// newCHClient and newCHAdmin open ClickHouse connections for the CLI. During
// a dry run they refuse any endpoint other than the fake server's: this is
// the last line of defense behind the checks where URLs are entered.
func newCHClient(cc config.ClickHouseConfig, password string) (*clickhouse.Client, error) {
	if err := checkDryRunEndpoint(cc.URL); err != nil {
		return nil, err
	}
	return clickhouse.New(cc, password)
}

func newCHAdmin(cc config.ClickHouseConfig, user, password string) (*clickhouse.Admin, error) {
	if err := checkDryRunEndpoint(cc.URL); err != nil {
		return nil, err
	}
	return clickhouse.NewAdmin(cc, user, password)
}

// skipDryRunCheck skips the operational login check during a dry run.
func (w *wizard) skipDryRunCheck() bool {
	if dryRunURL == "" {
		return false
	}
	w.check, w.checkNote, w.report = checkNotRun, "skipped (dry run)", nil
	w.printf("Connection check skipped (dry run).\n\n")
	return true
}
