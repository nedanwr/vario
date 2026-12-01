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
	"strconv"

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
	dir := filepath.Join(os.TempDir(), "vario-dry-run")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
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
	f.onChange = func(stmt string) {
		if err := appendDryRunState(state, stmt); err != nil {
			fmt.Fprintf(a.stderr, "dry run: save the fake ClickHouse state: %v\n", err)
		}
	}
	fakeState := "starts empty"
	if restored > 0 {
		fakeState = fmt.Sprintf("restored (%s)", plural(restored, "change"))
	}

	// A fixed port keeps the endpoint saved by an earlier dry run valid.
	ln, err := net.Listen("tcp", "127.0.0.1:18123")
	if err != nil {
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return nil, err
		}
	}
	srv := &http.Server{Handler: f}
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
│ To start fresh:  rm -rf %s
└───────────────────────────────────────────────────────────────────────

`, dir, dryRunURL, fakeState, dryRunAdminUser, dryRunAdminPass, dryRunExistDB, dryRunExistUser, dryRunExistPass, dir)
	return func() {
		_ = srv.Close()
		dryRunURL = ""
		fmt.Fprintf(a.stdout, "\n(Dry run finished. The fake ClickHouse is gone; the commands above would use your real\nconfiguration. The sandbox configuration is in %s.)\n", dir)
	}, nil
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
