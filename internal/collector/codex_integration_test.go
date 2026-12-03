package collector

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nedanwr/vario/internal/config"
	"github.com/nedanwr/vario/internal/privacy"
	"github.com/nedanwr/vario/internal/sources"
	"github.com/nedanwr/vario/internal/sources/codex"
	cxt "github.com/nedanwr/vario/internal/sources/codex/codextest"
	"github.com/nedanwr/vario/internal/sources/t3code"
	"github.com/nedanwr/vario/internal/sources/t3code/t3codetest"
	"github.com/nedanwr/vario/internal/spool"
	"github.com/nedanwr/vario/internal/storage/clickhouse"
)

// Codex and T3 Code rows share one database. The aggregate and deduplicated
// views count every Codex response once, in both rollout formats, across
// ambiguous redeliveries, repeated and forced backfills, live updates and
// rollouts that Codex compresses and archives. Threads run by T3 Code are
// counted only under T3 Code.
func TestIntegrationCodexAlongsideT3Code(t *testing.T) {
	url := os.Getenv("VARIO_TEST_CLICKHOUSE_URL")
	if url == "" {
		t.Skip("set VARIO_TEST_CLICKHOUSE_URL to run ClickHouse integration tests")
	}
	cfg := config.Default().ClickHouse
	cfg.URL = url
	cfg.Username = os.Getenv("VARIO_TEST_CLICKHOUSE_USER")
	cfg.Database = fmt.Sprintf("vario_cx_%d", time.Now().UnixNano())
	pw := os.Getenv("VARIO_TEST_CLICKHOUSE_PASSWORD")
	ch, err := clickhouse.New(cfg, pw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ch.Exec(ctx, "DROP DATABASE IF EXISTS `"+cfg.Database+"`") })
	admin, err := clickhouse.NewAdmin(cfg, cfg.Username, pw)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := admin.PlanSchema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res := admin.Apply(ctx, plan, nil); !res.OK() {
		t.Fatal(res.Err)
	}

	t3 := t3codetest.New(t)
	t3.Standard()
	cf := cxt.New(t)
	main := cf.Thread(cxt.TUI)
	main.Conversation("a")
	sub := main.Subagent("Harvey", false)
	sub.Append(sub.TurnStarted()...)
	sub.Append(sub.UserMessage("explore"))
	sub.Append(sub.Response("resp_sub", cxt.Usage{Input: 10, Output: 2})...)
	sub.Append(sub.TurnComplete())
	legacy := cf.LegacyThread(cxt.Exec)
	legacy.Conversation("l")
	legacy.Append(legacy.RepeatedTokenCount(), legacy.RateLimitsOnly())
	byT3 := cf.Thread(cxt.T3Code)
	byT3.Conversation("t3")
	t3sub := byT3.Subagent("Ada", false)
	t3sub.Append(t3sub.TurnStarted()...)
	t3sub.Append(t3sub.Response("resp_t3sub", cxt.Usage{Input: 7, Output: 3})...)

	store, err := spool.Open(filepath.Join(t.TempDir(), "state.db"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	pc := config.Default().Privacy
	pc.Mode = config.ModeMessages
	pc.AllowSensitiveContent = true
	pol, err := privacy.New(pc)
	if err != nil {
		t.Fatal(err)
	}
	t3src := t3code.New(t3.Path, pol, 3)
	t.Cleanup(func() { t3src.Close() })
	cxsrc := codex.New(cf.Home, pol, 3)

	sink := &ambiguousSink{Client: ch}
	c := New(store, sink, []sources.Source{t3src, cxsrc}, Options{BatchSize: 3, MaxInsertRows: 4, MaxInsertBytes: 2 << 10, RetryInitial: time.Millisecond,
		RetryMax: time.Millisecond, PolicyFingerprint: pol.Fingerprint(), Endpoint: cfg.Endpoint(), Database: cfg.Database},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := c.Prepare(ctx, true); err != nil {
		t.Fatal(err)
	}
	drain := func() {
		t.Helper()
		for i := 0; i < 500; i++ {
			dr, err := c.Drain(ctx)
			if err == nil && dr.Remaining == 0 {
				return
			}
			var chErr *clickhouse.Error
			if err != nil && !errors.As(err, &chErr) {
				t.Fatal(err)
			}
		}
		t.Fatal("spool did not drain")
	}
	db := "`" + cfg.Database + "`"
	query := func(q string) []map[string]any {
		t.Helper()
		var out []map[string]any
		if err := ch.Query(ctx, strings.ReplaceAll(q, "$db", db), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	type totals struct {
		Turns, Input, Cached, Uncached, Output, Reasoning uint64
		Msgs, Events, Convs, Subagents, Raw, Tools        uint64
	}
	read := func() totals {
		t.Helper()
		r := query(fmt.Sprintf(`SELECT
			(SELECT sum(provider_turns) FROM $db.token_usage_daily WHERE source_id = '%[1]s') AS turns,
			(SELECT sum(input_tokens) FROM $db.token_usage_daily WHERE source_id = '%[1]s') AS input,
			(SELECT sum(cached_input_tokens) FROM $db.token_usage_daily WHERE source_id = '%[1]s') AS cached,
			(SELECT sum(uncached_input_tokens) FROM $db.token_usage_daily WHERE source_id = '%[1]s') AS uncached,
			(SELECT sum(output_tokens) FROM $db.token_usage_daily WHERE source_id = '%[1]s') AS output,
			(SELECT sum(reasoning_tokens) FROM $db.token_usage_daily WHERE source_id = '%[1]s') AS reasoning,
			(SELECT count() FROM $db.messages_latest WHERE source_id = '%[1]s') AS msgs,
			(SELECT count() FROM $db.execution_events_latest WHERE source_id = '%[1]s') AS events,
			(SELECT count() FROM $db.conversations_latest WHERE source_id = '%[1]s') AS convs,
			(SELECT count() FROM $db.conversations_latest WHERE source_id = '%[1]s' AND relationship = 'subagent') AS subagents,
			(SELECT count() FROM $db.raw_events_latest WHERE source_id = '%[1]s') AS raw,
			(SELECT sum(executions) FROM $db.tool_usage WHERE source_id = '%[1]s') AS tools`, cxsrc.ID()))
		b, _ := json.Marshal(r[0])
		var tot struct {
			Turns, Input, Cached, Uncached, Output, Reasoning json.Number
			Msgs, Events, Convs, Subagents, Raw, Tools        json.Number
		}
		dec := json.NewDecoder(strings.NewReader(strings.ToLower(string(b))))
		dec.UseNumber()
		if err := dec.Decode(&tot); err != nil {
			t.Fatal(err)
		}
		n := func(v json.Number) uint64 {
			x, _ := v.Int64()
			if x == 0 {
				f, _ := v.Float64()
				x = int64(f)
			}
			return uint64(x)
		}
		return totals{n(tot.Turns), n(tot.Input), n(tot.Cached), n(tot.Uncached), n(tot.Output), n(tot.Reasoning),
			n(tot.Msgs), n(tot.Events), n(tot.Convs), n(tot.Subagents), n(tot.Raw), n(tot.Tools)}
	}

	for _, src := range []sources.Source{t3src, cxsrc} {
		if _, err := c.Snapshot(ctx, src, false, true); err != nil {
			t.Fatal(err)
		}
	}
	drain()
	// Two responses each in the CLI and legacy threads (Conversation), one in
	// the subagent; the repeated token_count and the one without usage of the
	// legacy thread are not responses. Nothing of the threads run by T3 Code.
	want := totals{
		Turns: 5, Input: 2*(1000+1200) + 10, Cached: 2 * (600 + 1000), Output: 2*(50+80) + 2, Reasoning: 2 * 20,
		Convs: 3, Subagents: 1,
	}
	want.Uncached = want.Input - want.Cached
	got := read()
	want.Msgs, want.Events, want.Raw, want.Tools = got.Msgs, got.Events, got.Raw, got.Tools
	if got != want || got.Msgs == 0 || got.Events == 0 || got.Raw == 0 || got.Tools == 0 {
		t.Fatalf("totals after backfill:\n got  %+v\n want %+v", got, want)
	}
	for _, id := range []string{byT3.ID, t3sub.ID} {
		if r := query(fmt.Sprintf(`SELECT
			(SELECT count() FROM $db.conversations_latest WHERE conversation_id = '%[1]s') +
			(SELECT count() FROM $db.provider_turns_latest WHERE conversation_id = '%[1]s') +
			(SELECT count() FROM $db.raw_events_latest WHERE stream_id = '%[1]s') AS n`, id)); fmt.Sprint(r[0]["n"]) != "0" {
			t.Fatalf("a thread run by T3 Code was collected from Codex: %s %v", id, r)
		}
	}
	// T3 Code's rows are in the same database, under their own source id.
	if r := query(`SELECT count() AS n FROM $db.provider_turns_latest WHERE source_id LIKE 't3code:%'`); fmt.Sprint(r[0]["n"]) != "1" {
		t.Fatalf("t3 code turns: %v", r)
	}
	r := query(`SELECT usage_source AS s, count() AS n FROM $db.provider_turns_latest WHERE source_id LIKE 'codex:%' GROUP BY s ORDER BY s`)
	if len(r) != 2 || r[0]["s"] != "codex.token_count" || fmt.Sprint(r[0]["n"]) != "2" || r[1]["s"] != "codex.token_usage_record" || fmt.Sprint(r[1]["n"]) != "3" {
		t.Fatalf("usage sources: %v", r)
	}

	// Repeated and forced backfills do not change logical results.
	for _, force := range []bool{false, true, false} {
		if _, err := c.Snapshot(ctx, cxsrc, force, force); err != nil {
			t.Fatal(err)
		}
		drain()
		if got := read(); got != want {
			t.Fatalf("after backfill (force=%t): %+v", force, got)
		}
	}

	// Live activity: new lines are read incrementally; the command's output follows.
	main.Append(main.TurnStarted()...)
	main.Append(main.UserMessage("again"))
	main.Append(main.WebSearch("q"))
	main.Append(main.FunctionCall("call_new", "exec_command", `{"cmd":"make"}`))
	main.Append(main.Response("resp_new", cxt.Usage{Input: 22, Cached: 20, Output: 11})...)
	if err := c.syncOnce(ctx, cxsrc, c.log); err != nil {
		t.Fatal(err)
	}
	drain()
	if r := query(`SELECT status FROM $db.execution_events_latest WHERE event_id = 'call_new'`); len(r) != 1 || r[0]["status"] != "running" {
		t.Fatalf("pending command: %v", r)
	}
	main.Append(main.FunctionOutput("call_new", "Process exited with code 2\n"))
	main.Append(main.TurnComplete())
	if err := c.syncOnce(ctx, cxsrc, c.log); err != nil {
		t.Fatal(err)
	}
	drain()
	if r := query(`SELECT status, event_type, exit_code FROM $db.execution_events_latest WHERE event_id = 'call_new'`); len(r) != 1 || r[0]["status"] != "failed" ||
		r[0]["event_type"] != "command_execution" || fmt.Sprint(r[0]["exit_code"]) != "2" {
		t.Fatalf("completed command: %v", r)
	}
	got = read()
	if got.Turns != want.Turns+1 || got.Output != want.Output+11 || got.Input != want.Input+22 || got.Cached != want.Cached+20 || got.Tools != want.Tools+2 {
		t.Fatalf("after live activity: %+v", got)
	}
	live := got

	// Codex compresses and archives the rollout: results do not change.
	main.Compress()
	main.Archive()
	if err := c.syncOnce(ctx, cxsrc, c.log); err != nil {
		t.Fatal(err)
	}
	drain()
	if got := read(); got != live {
		t.Fatalf("after compressing and archiving: %+v, want %+v", got, live)
	}

	// Relationships: the subagent's parent and root, and every turn's run.
	r = query(`SELECT parent_conversation_id AS p, root_conversation_id AS root FROM $db.conversations_latest WHERE source_id LIKE 'codex:%' AND relationship = 'subagent'`)
	if len(r) != 1 || r[0]["p"] != main.ID || r[0]["root"] != main.ID {
		t.Fatalf("subagent relationship: %v", r)
	}
	r = query(`SELECT count() AS n FROM $db.provider_turns_latest p INNER JOIN $db.runs_latest r ON p.source_id = r.source_id AND p.conversation_id = r.conversation_id AND p.run_id = r.run_id WHERE p.source_id LIKE 'codex:%'`)
	if fmt.Sprint(r[0]["n"]) != "6" {
		t.Fatalf("every turn belongs to a run: %v", r)
	}
}
