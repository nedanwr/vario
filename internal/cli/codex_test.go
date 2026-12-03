package cli

import (
	"strconv"
	"strings"
	"testing"

	"github.com/nedanwr/vario/internal/config"
	cxt "github.com/nedanwr/vario/internal/sources/codex/codextest"
	"github.com/nedanwr/vario/internal/sources/t3code/t3codetest"
)

// codexFixture writes synthetic Codex rollouts and makes them the default
// location ($CODEX_HOME) for the test: one thread of Codex's own CLI with a
// subagent, and one thread run by T3 Code.
func codexFixture(t *testing.T) *cxt.Fixture {
	t.Helper()
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	th.Conversation("a")
	sub := th.Subagent("Harvey", false)
	sub.Append(sub.TurnStarted()...)
	sub.Append(sub.UserMessage("explore"))
	sub.Append(sub.Response("resp_sub", cxt.Usage{Input: 10, Output: 2})...)
	sub.Append(sub.TurnComplete())
	t3 := f.Thread(cxt.T3Code)
	t3.Conversation("t3")
	t.Setenv("CODEX_HOME", f.Home)
	return f
}

func TestInitInteractiveOffersDetectedCodex(t *testing.T) {
	cfgPath, _ := isolate(t)
	fix := t3codetest.New(t)
	cf := codexFixture(t)
	r := vario(t, answers(
		unreachable, // endpoint
		"3",         // manually managed setup
		"vario",     // database
		"default",   // operational user
		"",          // password
		"n",         // do not verify the connection
		"1",         // metrics mode
		"2",         // choose sources and locations myself
		"",          // enable T3 Code (detected)
		"",          // keep detected path
		"",          // do not enable Claude Code (not detected)
		"",          // enable Codex (detected)
		"",          // keep detected path
		"",          // save
	), "init", "--t3code-path", fix.Path)
	if r.code != 0 {
		t.Fatalf("interactive init: %+v", r)
	}
	for _, want := range []string{"· Claude Code  not found", "[ ] Claude Code — not detected", "Enable Claude Code anyway", "[x] Codex — detected at", "Enable Codex?", "Codex data directory",
		"imports existing history"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output missing %q:\n%s", want, r.stdout)
		}
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if sc, ok := cfg.Source(config.SourceCodex); !ok || !sc.Enabled || sc.Path != cf.Home {
		t.Fatalf("codex source: %+v", cfg.Sources)
	}
}

func TestInitWithoutCodexDoesNotAsk(t *testing.T) {
	isolate(t)
	r := vario(t, answers(unreachable, "3", "vario", "default", "", "n", "1", "", ""), "init")
	if r.code != 0 || !strings.Contains(r.stdout, "· Codex        not found") || strings.Contains(r.stdout, "Enable Codex") {
		t.Fatalf("init: %+v", r)
	}
}

func TestInitNonInteractiveCodex(t *testing.T) {
	cfgPath, data := isolate(t)
	cf := codexFixture(t)
	r := vario(t, "", "init", "--non-interactive", "--clickhouse-url", unreachable, "--skip-connection-check", "--data-dir", data)
	if r.code != 0 {
		t.Fatalf("init: %+v", r)
	}
	cfg, _ := config.Load(cfgPath)
	if sc, ok := cfg.Source(config.SourceCodex); !ok || !sc.Enabled || sc.Path != cf.Home {
		t.Fatalf("a detected Codex should be enabled on a fresh init: %+v", cfg.Sources)
	}
	if r := vario(t, "", "init", "--non-interactive", "--update", "--no-codex", "--skip-connection-check"); r.code != 0 {
		t.Fatalf("update: %+v", r)
	}
	cfg, _ = config.Load(cfgPath)
	if sc, _ := cfg.Source(config.SourceCodex); sc.Enabled {
		t.Fatalf("--no-codex: %+v", cfg.Sources)
	}
	if r := vario(t, "", "init", "--non-interactive", "--update", "--codex-path", cf.Home+"/sessions", "--skip-connection-check"); r.code != 0 {
		t.Fatalf("update: %+v", r)
	}
	cfg, _ = config.Load(cfgPath)
	if sc, _ := cfg.Source(config.SourceCodex); !sc.Enabled || sc.Path != cf.Home {
		t.Fatalf("--codex-path: %+v", cfg.Sources)
	}
}

// An existing T3 Code installation enables Codex without touching its
// destination or its T3 Code data, and threads run by T3 Code are not
// collected twice.
func TestEnableCodexForExistingT3User(t *testing.T) {
	_, ch := replacementFixture(t)
	migrateAsAdmin(t)
	if r := vario(t, "", "backfill", "--source", "t3code"); r.code != 0 {
		t.Fatalf("t3 backfill: %+v", r)
	}
	t3Turns, t3Messages := ch.inserted("vario", "provider_turns"), ch.inserted("vario", "messages")
	dest := ch.destinationID("vario")

	cf := codexFixture(t)
	r := vario(t, "", "sources")
	if r.code != 0 || !strings.Contains(r.stdout, "Codex (codex)") || !strings.Contains(r.stdout, "configured: no (enable with `vario sources add codex`)") ||
		!strings.Contains(r.stdout, "✓ "+cf.Home) || !strings.Contains(r.stdout, "sessions: 3") {
		t.Fatalf("sources: %+v", r)
	}
	if r := vario(t, "", "sources", "add", "codex"); r.code != 0 || !strings.Contains(r.stdout, "Source codex enabled") {
		t.Fatalf("add: %+v", r)
	}
	r = vario(t, "", "backfill", "--source", "codex")
	if r.code != 0 {
		t.Fatalf("codex backfill: %+v", r)
	}
	m := queuedRe.FindStringSubmatch(r.stdout)
	if n, _ := strconv.Atoi(m[1]); n == 0 {
		t.Fatalf("nothing queued: %s", r.stdout)
	}
	// Two responses of the CLI thread and one of its subagent; none of the
	// thread run by T3 Code.
	if got := ch.inserted("vario", "provider_turns") - t3Turns; got != 3 {
		t.Fatalf("codex provider turns delivered: %d", got)
	}
	if ch.inserted("vario", "messages") <= t3Messages || ch.destinationID("vario") != dest {
		t.Fatal("codex rows should go to the same destination")
	}
	if r := vario(t, "", "backfill", "--source", "codex"); r.code != 0 || !strings.Contains(r.stdout, "Queued 0 records") {
		t.Fatalf("repeated backfill: %+v", r)
	}
	r = vario(t, "", "status")
	if r.code != 0 || !strings.Contains(r.stdout, "codex  enabled=true") || !strings.Contains(r.stdout, "3 rollouts") {
		t.Fatalf("status: %+v", r)
	}
	r = vario(t, "", "doctor")
	if !strings.Contains(r.stdout, "codex: "+cf.Home) || !strings.Contains(r.stdout, "codex: 3 rollout(s) (0 compressed)") ||
		!strings.Contains(r.stdout, "codex: 1 thread(s) run by T3 Code (and 0 of their subagents) are collected from T3 Code") {
		t.Fatalf("doctor: %+v", r)
	}
	// Malformed lines are reported, without their content.
	th := cf.Thread(cxt.TUI)
	th.AppendRaw("{broken " + cxt.PromptMarker + "\n")
	r = vario(t, "", "doctor")
	if !strings.Contains(r.stdout, "1 line(s) in 1 rollout(s) are not valid JSON") || strings.Contains(r.stdout, cxt.PromptMarker) {
		t.Fatalf("doctor with a malformed line: %+v", r)
	}
	if r := vario(t, "", "config", "set", "sources.t3code.enabled", "false"); r.code != 0 {
		t.Fatalf("disable t3code: %+v", r)
	}
	r = vario(t, "", "doctor")
	if !strings.Contains(r.stdout, "codex: 1 thread(s) were run by T3 Code (and 0 of their subagents); they are collected from T3 Code, which is not enabled") ||
		!strings.Contains(r.stdout, "vario sources add t3code") {
		t.Fatalf("doctor with T3 Code disabled: %+v", r)
	}
}

func TestDoctorSuggestsDetectedCodex(t *testing.T) {
	initFixture(t)
	codexFixture(t)
	r := vario(t, "", "doctor")
	if !strings.Contains(r.stdout, "Codex data found at") || !strings.Contains(r.stdout, "vario sources add codex") {
		t.Fatalf("doctor: %+v", r)
	}
	if r := vario(t, "", "sources", "add", "codex", "--path", t.TempDir()+"/missing"); r.code == 0 {
		t.Fatalf("adding a missing directory should fail: %+v", r)
	}
}
