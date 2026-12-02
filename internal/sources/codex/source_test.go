package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/nedanwr/vario/internal/config"
	"github.com/nedanwr/vario/internal/model"
	"github.com/nedanwr/vario/internal/privacy"
	cxt "github.com/nedanwr/vario/internal/sources/codex/codextest"
)

var ctx = context.Background()

func TestMain(m *testing.M) {
	// Keep the stored machine identifier out of the real Vario home.
	home, err := os.MkdirTemp("", "vario-codex-home")
	if err != nil {
		panic(err)
	}
	os.Setenv(config.EnvHome, home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func policy(t testing.TB, mode string) *privacy.Policy {
	t.Helper()
	c := config.Default().Privacy
	c.Mode = mode
	c.AllowSensitiveContent = mode != config.ModeMetrics
	p, err := privacy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// db keeps the latest version of every row, like ReplacingMergeTree FINAL.
type db struct {
	t        testing.TB
	rows     map[string]map[string]model.Row
	versions map[string]map[string]uint64
	all      []model.Record
}

func newDB(t testing.TB) *db {
	return &db{t: t, rows: map[string]map[string]model.Row{}, versions: map[string]map[string]uint64{}}
}

func (d *db) add(recs []model.Record) {
	for _, r := range recs {
		d.all = append(d.all, r)
		if d.rows[r.Table] == nil {
			d.rows[r.Table] = map[string]model.Row{}
			d.versions[r.Table] = map[string]uint64{}
		}
		v := r.Row.Env().Version
		if old, ok := d.versions[r.Table][r.Key]; ok && v < old {
			continue
		}
		if old, ok := d.versions[r.Table][r.Key]; ok && v == old && !reflect.DeepEqual(norm(d.rows[r.Table][r.Key]), norm(r.Row)) {
			d.t.Errorf("%s/%s: two different revisions with the same version %d", r.Table, r.Key, v)
		}
		d.rows[r.Table][r.Key] = r.Row
		d.versions[r.Table][r.Key] = v
	}
}

func (d *db) emit(recs []model.Record) error { d.add(recs); return nil }

// norm returns a row's JSON without its version.
func norm(r model.Row) map[string]any {
	b, _ := json.Marshal(r)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	delete(m, "version")
	return m
}

func (d *db) count(table string) int { return len(d.rows[table]) }

func (d *db) turn(id string) *model.ProviderTurnRow {
	r, _ := d.rows[model.TableProviderTurns][id].(*model.ProviderTurnRow)
	return r
}

func (d *db) event(id string) *model.ExecutionEventRow {
	r, _ := d.rows[model.TableExecutionEvents][id].(*model.ExecutionEventRow)
	return r
}

func (d *db) conv(id string) *model.ConversationRow {
	r, _ := d.rows[model.TableConversations][id].(*model.ConversationRow)
	return r
}

// tokens sums a usage column over the latest provider turns.
func (d *db) tokens(col func(*model.ProviderTurnRow) *uint64) uint64 {
	var sum uint64
	for _, r := range d.rows[model.TableProviderTurns] {
		sum += u64(col(r.(*model.ProviderTurnRow)))
	}
	return sum
}

func input(p *model.ProviderTurnRow) *uint64  { return p.InputTokens }
func output(p *model.ProviderTurnRow) *uint64 { return p.OutputTokens }

// dump returns every record's JSON, to look for markers.
func (d *db) dump() string {
	var sb strings.Builder
	for _, r := range d.all {
		b, _ := json.Marshal(r.Row)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func snapshot(t testing.TB, s *Source, prev string, history bool, d *db) string {
	t.Helper()
	cur, err := s.Snapshot(ctx, prev, history, d.emit)
	if err != nil {
		t.Fatal(err)
	}
	return cur
}

// drain applies Changes until nothing more is immediately available and
// returns the cursor and the number of records received.
func drain(t testing.TB, s *Source, cur string, limit int, d *db) (string, int) {
	t.Helper()
	n := 0
	for i := 0; ; i++ {
		cs, err := s.Changes(ctx, cur, limit)
		if err != nil {
			t.Fatal(err)
		}
		if cs.Reconcile != "" {
			t.Fatalf("unexpected reconcile: %s", cs.Reconcile)
		}
		d.add(cs.Records)
		n += len(cs.Records)
		cur = cs.Cursor
		if !cs.More {
			return cur, n
		}
		if i > 100000 {
			t.Fatal("Changes does not make progress")
		}
	}
}

func u64(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

func TestBackfillMapsThreadUsageAndTools(t *testing.T) {
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	r1, r2, call := th.Conversation("a")
	th.Append(th.WebSearch("query "+cxt.ToolInMarker), th.Error(), th.Compacted())

	src := New(filepath.Join(f.Home, "sessions"), policy(t, config.ModeMetrics), 3)
	if src.Location() != f.Home {
		t.Fatalf("the sessions directory should resolve to the home directory: %s", src.Location())
	}
	d := newDB(t)
	snapshot(t, src, "", false, d)

	// One provider turn per response, from the usage records; the token_count
	// events that repeat them are not counted again.
	if d.count(model.TableProviderTurns) != 2 {
		t.Fatalf("provider turns: %d", d.count(model.TableProviderTurns))
	}
	p := d.turn(r1)
	if u64(p.InputTokens) != 1000 || u64(p.CachedInputTokens) != 600 || u64(p.UncachedInputTokens) != 400 ||
		u64(p.CacheCreationInputTokens) != 0 || u64(p.OutputTokens) != 50 || u64(p.ReasoningTokens) != 20 {
		t.Fatalf("usage of %s: %+v", r1, p)
	}
	if p.Provider != "openai" || p.Model != cxt.DefaultModel || p.UsageScope != "main_agent" || p.UsageStatus != "complete" ||
		p.UsageSource != UsageSourceRecord || p.Ordinal != 1 || p.ConversationID != th.ID || p.RunID != th.Turn() ||
		u64(p.ContextMaxTokens) != 258400 || u64(p.ContextUsedTokens) != 1050 {
		t.Fatalf("turn: %+v", p)
	}
	if q := d.turn(r2); q == nil || q.Ordinal != 2 || u64(q.InputTokens) != 1200 {
		t.Fatalf("second turn: %+v", q)
	}
	// A command and its output form one execution event.
	e := d.event(call)
	if e == nil || e.EventType != "command_execution" || e.ToolName != "exec_command" || e.Status != "completed" ||
		e.IsError != 0 || e.ExitCode == nil || *e.ExitCode != 0 || e.RunID != th.Turn() || e.DurationMs == nil ||
		e.InputBytes == 0 || e.OutputBytes == 0 || e.Input != "" || e.Output != "" {
		t.Fatalf("tool event: %+v", e)
	}
	if pe := d.event(call + "p"); pe == nil || pe.EventType != "file_change" || pe.ToolName != "apply_patch" || pe.FileName != "" {
		t.Fatalf("patch event: %+v", pe)
	}
	types := map[string]int{}
	for _, r := range d.rows[model.TableExecutionEvents] {
		types[r.(*model.ExecutionEventRow).EventType]++
	}
	want := map[string]int{"command_execution": 1, "file_change": 1, "reasoning": 1, "web_search": 1, "error": 1, "context_compaction": 1}
	if !reflect.DeepEqual(types, want) {
		t.Fatalf("execution event types: %v", types)
	}
	if d.count(model.TableMessages) != 2 || d.count(model.TableRuns) != 1 || d.count(model.TableConversations) != 1 || d.count(model.TableProjects) != 1 {
		t.Fatalf("counts: messages %d runs %d conversations %d projects %d", d.count(model.TableMessages), d.count(model.TableRuns),
			d.count(model.TableConversations), d.count(model.TableProjects))
	}
	run := d.rows[model.TableRuns][th.Turn()].(*model.RunRow)
	if run.Status != "completed" || run.Model != cxt.DefaultModel || run.UserMessageID == "" || run.CompletedAt.IsZero() {
		t.Fatalf("run: %+v", run)
	}
	c := d.conv(th.ID)
	if c.Provider != "openai" || c.Model != cxt.DefaultModel || c.RuntimeMode != "on-request" || c.InteractionMode != "default" ||
		c.CreationSource != cxt.TUI || c.Relationship != "" || c.Title != "" || c.Branch != "" ||
		!strings.Contains(c.Attributes, `"codexVersion":"`+cxt.DefaultVersion+`"`) || !strings.Contains(c.Attributes, `"sandbox":"workspace-write"`) ||
		!strings.Contains(c.Attributes, `"reasoningEffort":"high"`) {
		t.Fatalf("conversation: %+v", c)
	}
	// metrics mode: no content anywhere.
	all := d.dump()
	for _, m := range []string{cxt.PromptMarker, cxt.ReplyMarker, cxt.ReasoningMarker, cxt.ToolInMarker, cxt.ToolOutMarker,
		cxt.PathMarker, cxt.BranchMarker, cxt.AccountMarker, cxt.InstrMarker, cxt.ErrorMarker} {
		if strings.Contains(all, m) {
			t.Errorf("metrics mode leaked %s", m)
		}
	}
}

func TestLegacyRolloutsCountEachResponseOnce(t *testing.T) {
	f := cxt.New(t)
	th := f.LegacyThread(cxt.Exec)
	th.Append(th.TurnStarted()...)
	th.Append(th.UserMessage("hello " + cxt.PromptMarker))
	th.Append(th.Response("", cxt.Usage{Input: 100, Cached: 10, Output: 5})...)
	th.Append(th.RepeatedTokenCount(), th.RateLimitsOnly())
	th.Append(th.AgentMessage("hi"))
	th.Append(th.Response("", cxt.Usage{Input: 200, Cached: 100, Output: 7, Reasoning: 3})...)
	th.Append(th.TurnAborted())

	src := New(f.Home, policy(t, config.ModeMessages), 100)
	d := newDB(t)
	cur := snapshot(t, src, "", false, d)
	if d.count(model.TableProviderTurns) != 2 || d.tokens(input) != 300 || d.tokens(output) != 12 {
		t.Fatalf("provider turns: %d, input %d, output %d", d.count(model.TableProviderTurns), d.tokens(input), d.tokens(output))
	}
	for _, r := range d.rows[model.TableProviderTurns] {
		if p := r.(*model.ProviderTurnRow); p.UsageSource != UsageSourceCount || !strings.HasPrefix(p.ProviderTurnID, th.ID+"/usage-") {
			t.Fatalf("turn: %+v", p)
		}
	}
	if d.count(model.TableMessages) != 2 {
		t.Fatalf("messages: %d", d.count(model.TableMessages))
	}
	if run := d.rows[model.TableRuns][th.Turn()].(*model.RunRow); run.Status != "interrupted" {
		t.Fatalf("run: %+v", run)
	}
	// messages mode: prompts, project path and branch, but no tool content.
	all := d.dump()
	for _, m := range []string{cxt.PromptMarker, cxt.PathMarker, cxt.BranchMarker} {
		if !strings.Contains(all, m) {
			t.Errorf("messages mode should collect %s", m)
		}
	}
	for _, m := range []string{cxt.AccountMarker, cxt.InstrMarker} {
		if strings.Contains(all, m) {
			t.Errorf("messages mode leaked %s", m)
		}
	}
	// Reading again finds nothing new.
	d2 := newDB(t)
	if cur2, n := drain(t, src, cur, 100, d2); n != 0 || cur2 != cur {
		t.Fatalf("unchanged rollout produced %d records (cursor changed: %t)", n, cur2 != cur)
	}
}

func TestThreadsRunByT3CodeAreNotCollected(t *testing.T) {
	f := cxt.New(t)
	own := f.Thread(cxt.TUI)
	own.Conversation("own")
	for _, o := range []string{cxt.T3Code, cxt.T3Desktop} {
		th := f.Thread(o)
		th.Conversation("t3")
		sub := th.Subagent("Harvey", false)
		sub.Conversation("t3sub")
		legacy := f.LegacyThread(o)
		legacy.Conversation("t3legacy")
	}

	src := New(f.Home, policy(t, config.ModeFull), 7)
	d := newDB(t)
	cur := snapshot(t, src, "", true, d)
	for table, rows := range d.rows {
		for key, r := range rows {
			if table == model.TableSources || table == model.TableProjects {
				continue
			}
			b, _ := json.Marshal(r)
			if !strings.Contains(string(b), own.ID) {
				t.Errorf("%s/%s is not from the rollout of Codex's own client: %s", table, key, b)
			}
		}
	}
	if d.count(model.TableProviderTurns) != 2 || d.count(model.TableConversations) != 1 {
		t.Fatalf("provider turns %d, conversations %d", d.count(model.TableProviderTurns), d.count(model.TableConversations))
	}
	// T3 Code's rollouts grow; still nothing is collected from them.
	th := f.Thread(cxt.T3Code)
	th.Conversation("later")
	d2 := newDB(t)
	if _, n := drain(t, src, cur, 3, d2); n != 0 {
		t.Fatalf("T3 Code rollout produced %d records", n)
	}
	rep, err := Inspect(ctx, f.Home)
	if err != nil || rep.T3Threads != 5 || rep.T3Subagents != 2 || rep.Files != 8 || rep.Bad != 0 {
		t.Fatalf("inspect: %+v, %v", rep, err)
	}
}

func TestIncrementalReadsAppendedLinesOnly(t *testing.T) {
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	th.Append(th.TurnStarted()...)
	th.Append(th.UserMessage("first"))
	call := "call_x"
	th.Append(th.FunctionCall(call, "exec_command", `{"cmd":"false"}`))
	src := New(f.Home, policy(t, config.ModeMetrics), 100)
	d := newDB(t)
	cur := snapshot(t, src, "", false, d)
	if e := d.event(call); e == nil || e.Status != "running" {
		t.Fatalf("pending call: %+v", e)
	}

	// A partial line is left for later.
	out := th.FunctionOutput(call, "Process exited with code 1\nOutput:\n")
	th.AppendRaw(out[:len(out)/2])
	cur, n := drain(t, src, cur, 100, d)
	if e := d.event(call); e.Status != "running" || n != 0 {
		t.Fatalf("partial line was consumed: %+v (%d records)", e, n)
	}
	th.AppendRaw(out[len(out)/2:] + "\n")
	th.Append(th.Response("resp_x", cxt.Usage{Input: 10, Output: 1})...)
	th.Append(th.TurnComplete())
	cur, n = drain(t, src, cur, 100, d)
	if n == 0 {
		t.Fatal("appended lines were not read")
	}
	e := d.event(call)
	if e.Status != "failed" || e.IsError != 1 || e.ExitCode == nil || *e.ExitCode != 1 || e.Ordinal != 1 {
		t.Fatalf("completed call: %+v", e)
	}
	if d.count(model.TableProviderTurns) != 1 {
		t.Fatalf("provider turns: %d", d.count(model.TableProviderTurns))
	}
	// A batch limit splits a long read without losing or repeating rows.
	th.Conversation("more")
	th.Conversation("again")
	full := newDB(t)
	snapshot(t, New(f.Home, policy(t, config.ModeMetrics), 100), "", false, full)
	cur, _ = drain(t, src, cur, 2, d)
	for _, table := range []string{model.TableProviderTurns, model.TableMessages, model.TableRuns, model.TableExecutionEvents} {
		if d.count(table) != full.count(table) {
			t.Errorf("%s: %d incrementally, %d in one read", table, d.count(table), full.count(table))
		}
	}
	for k, r := range full.rows[model.TableProviderTurns] {
		if !reflect.DeepEqual(norm(r), norm(d.rows[model.TableProviderTurns][k])) {
			t.Errorf("provider turn %s differs", k)
		}
	}
	if _, n := drain(t, src, cur, 2, newDB(t)); n != 0 {
		t.Fatalf("nothing changed, %d records", n)
	}
}

func TestMovedAndCompressedRolloutsAreNotReadAgain(t *testing.T) {
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	th.Conversation("a")
	src := New(f.Home, policy(t, config.ModeMetrics), 100)
	d := newDB(t)
	cur := snapshot(t, src, "", false, d)

	th.Compress()
	cur2, n := drain(t, src, cur, 100, newDB(t))
	if n != 0 || cur2 == cur {
		t.Fatalf("compressed rollout: %d records, cursor updated %t", n, cur2 != cur)
	}
	th.Archive()
	arch := newDB(t)
	cur3, n := drain(t, src, cur2, 100, arch)
	if n != 1 || cur3 == cur2 {
		t.Fatalf("archived rollout: %d records, cursor updated %t", n, cur3 != cur2)
	}
	if conv := arch.conv(th.ID); conv == nil || !strings.Contains(conv.Attributes, `"archived":true`) {
		t.Fatalf("archiving should update the conversation: %+v", conv)
	}
	if _, n := drain(t, src, cur3, 100, newDB(t)); n != 0 {
		t.Fatalf("unchanged: %d records", n)
	}
	c, _ := parseCursor(cur3)
	if len(c.Files) != 1 || c.Files[th.ID].Rel != th.Rel() {
		t.Fatalf("cursor: %+v", c.Files)
	}

	// A full read of compressed and archived rollouts gives the same rows.
	other := f.Thread(cxt.TUI)
	other.Conversation("b")
	other.Compress()
	all := newDB(t)
	snapshot(t, New(f.Home, policy(t, config.ModeMetrics), 100), "", true, all)
	if all.count(model.TableProviderTurns) != 4 || all.count(model.TableConversations) != 2 {
		t.Fatalf("full read: %d provider turns, %d conversations", all.count(model.TableProviderTurns), all.count(model.TableConversations))
	}
	for k, r := range d.rows[model.TableProviderTurns] {
		if !reflect.DeepEqual(norm(r), norm(all.rows[model.TableProviderTurns][k])) {
			t.Errorf("provider turn %s differs after compression", k)
		}
	}
	if conv := all.conv(th.ID); !strings.Contains(conv.Attributes, `"archived":true`) {
		t.Fatalf("archived conversation: %+v", conv)
	}

	// While a plain rollout and its compressed copy both exist, one is read.
	both := f.Thread(cxt.TUI)
	both.Conversation("c")
	raw, err := os.ReadFile(both.Path)
	if err != nil {
		t.Fatal(err)
	}
	both.Compress()
	if err := os.WriteFile(strings.TrimSuffix(both.Path, ".zst"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	dup := newDB(t)
	snapshot(t, New(f.Home, policy(t, config.ModeMetrics), 100), "", false, dup)
	if dup.count(model.TableProviderTurns) != 6 {
		t.Fatalf("provider turns with a duplicate rollout: %d", dup.count(model.TableProviderTurns))
	}
	// Both copies would give the same keys, so count emissions, not rows.
	emitted := 0
	for _, r := range dup.all {
		if p, ok := r.Row.(*model.ProviderTurnRow); ok && p.ConversationID == both.ID {
			emitted++
		}
	}
	if emitted != 2 {
		t.Fatalf("provider turns emitted for the duplicated rollout: %d", emitted)
	}
}

func TestReplacedRolloutIsReadAgain(t *testing.T) {
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	th.Conversation("a")
	src := New(f.Home, policy(t, config.ModeMetrics), 100)
	d := newDB(t)
	cur := snapshot(t, src, "", false, d)
	// Rewritten with different content of the same length or longer.
	raw, _ := os.ReadFile(th.Path)
	if err := os.WriteFile(th.Path, []byte(strings.Replace(string(raw), "resp_a1", "resp_z1", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	cur, _ = drain(t, src, cur, 100, d)
	if d.turn("resp_z1") == nil {
		t.Fatal("the rewritten rollout was not read again")
	}
	c, _ := parseCursor(cur)
	if c.Files[th.ID].Epoch != 1 {
		t.Fatalf("epoch: %+v", c.Files[th.ID])
	}
	// Truncated.
	if err := os.WriteFile(th.Path, raw[:len(raw)/3], 0o600); err != nil {
		t.Fatal(err)
	}
	cur, _ = drain(t, src, cur, 100, d)
	if c, _ := parseCursor(cur); c.Files[th.ID].Epoch != 2 {
		t.Fatalf("epoch after truncation: %+v", c.Files[th.ID])
	}
	// Deleted rollouts leave the cursor.
	if err := os.Remove(th.Path); err != nil {
		t.Fatal(err)
	}
	cur, _ = drain(t, src, cur, 100, d)
	if c, _ := parseCursor(cur); len(c.Files) != 0 {
		t.Fatalf("cursor after deletion: %+v", c.Files)
	}
}

func TestSubagentsAndForks(t *testing.T) {
	f := cxt.New(t)
	parent := f.Thread(cxt.TUI)
	parent.Append(parent.TurnStarted()...)
	prompt := parent.UserMessage("plan " + cxt.PromptMarker)
	resp := parent.Response("resp_parent", cxt.Usage{Input: 500, Output: 10})
	parent.Append(prompt)
	parent.Append(resp...)

	// A forked subagent starts with a copy of its parent's history,
	// including its usage; only its own lines are collected.
	fork := parent.Subagent("Harvey", true, append([]string{prompt}, resp...)...)
	fork.Append(fork.TurnStarted()...)
	fork.Append(fork.UserMessage("subtask"))
	fork.Append(fork.Response("resp_fork", cxt.Usage{Input: 70, Output: 3})...)
	fork.Append(fork.AgentMessage("done"))
	fork.Append(fork.TurnComplete())
	// A spawned subagent of an earlier version copies nothing (although it
	// records a history start).
	spawned := parent.Subagent("Mendel", false)
	spawned.Append(spawned.TurnStarted()...)
	spawned.Append(spawned.UserMessage("explore"))
	spawned.Append(spawned.Response("resp_spawned", cxt.Usage{Input: 40, Output: 2})...)
	spawned.Append(spawned.TurnComplete())

	src := New(f.Home, policy(t, config.ModeMessages), 100)
	d := newDB(t)
	snapshot(t, src, "", true, d)
	if d.count(model.TableProviderTurns) != 3 || d.tokens(input) != 610 {
		t.Fatalf("provider turns %d, input %d", d.count(model.TableProviderTurns), d.tokens(input))
	}
	for id, scope := range map[string]string{"resp_parent": "main_agent", "resp_fork": "subagent", "resp_spawned": "subagent"} {
		if p := d.turn(id); p == nil || p.UsageScope != scope {
			t.Fatalf("%s: %+v", id, p)
		}
	}
	if d.turn("resp_fork").ConversationID != fork.ID {
		t.Fatal("the fork's response belongs to the fork")
	}
	for _, sub := range []*cxt.Thread{fork, spawned} {
		c := d.conv(sub.ID)
		if c == nil || c.Relationship != "subagent" || c.ParentConversationID != parent.ID || c.RootConversationID != parent.ID ||
			!strings.Contains(c.Title, cxt.AgentMarker) || !strings.Contains(c.Attributes, `"subagentSource":"thread_spawn"`) {
			t.Fatalf("subagent conversation: %+v", c)
		}
	}
	if !strings.Contains(d.conv(fork.ID).Attributes, `"forkedFromId":"`+parent.ID+`"`) {
		t.Fatalf("fork: %+v", d.conv(fork.ID))
	}
	// The prompt copied into the fork is only the parent's message.
	msgs := map[string]int{}
	for _, r := range d.rows[model.TableMessages] {
		msgs[r.(*model.MessageRow).ConversationID]++
	}
	if msgs[parent.ID] != 1 || msgs[fork.ID] != 2 || msgs[spawned.ID] != 1 {
		t.Fatalf("messages per conversation: %v", msgs)
	}
	raws := map[string]int{}
	for _, r := range d.rows[model.TableRawEvents] {
		raws[r.(*model.RawEventRow).StreamID]++
	}
	if raws[fork.ID] != 8 {
		t.Fatalf("raw events of the fork: %d", raws[fork.ID])
	}
}

func TestFullModeKeepsContentButNotAccountData(t *testing.T) {
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	_, _, call := th.Conversation("a")
	th.Append(th.MCPCall("call_mcp", "mcp__docs", "search", `{"q":"x"}`))
	src := New(f.Home, policy(t, config.ModeFull), 100)
	d := newDB(t)
	snapshot(t, src, "", true, d)
	all := d.dump()
	for _, m := range []string{cxt.PromptMarker, cxt.ReplyMarker, cxt.ReasoningMarker, cxt.ToolInMarker, cxt.ToolOutMarker, cxt.PathMarker} {
		if !strings.Contains(all, m) {
			t.Errorf("full mode should collect %s", m)
		}
	}
	for _, m := range []string{cxt.AccountMarker, cxt.InstrMarker} {
		if strings.Contains(all, m) {
			t.Errorf("full mode leaked %s", m)
		}
	}
	if e := d.event(call); !strings.Contains(e.Output, cxt.ToolOutMarker) || e.ContentIncluded != 1 {
		t.Fatalf("tool event: %+v", e)
	}
	if e := d.event(call + "p"); !strings.Contains(e.FileName, cxt.PathMarker) {
		t.Fatalf("patch event: %+v", e)
	}
	if e := d.event("call_mcp"); e.ToolName != "mcp__docs__search" || e.EventType != "dynamic_tool" {
		t.Fatalf("mcp event: %+v", e)
	}
}

func TestMalformedLinesAndDetection(t *testing.T) {
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	th.Conversation("a")
	th.AppendRaw("{broken " + cxt.PromptMarker + "\n")
	th.Conversation("b")
	old := f.Thread(cxt.Exec)
	old.Conversation("c")
	old.Compress()
	// Unrelated files are ignored.
	if err := os.WriteFile(filepath.Join(f.Home, "sessions", "notes.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := New(f.Home, policy(t, config.ModeMetrics), 100)
	d := newDB(t)
	cur := snapshot(t, src, "", false, d)
	if d.count(model.TableProviderTurns) != 6 {
		t.Fatalf("provider turns: %d", d.count(model.TableProviderTurns))
	}
	if s := Summary(cur); !strings.Contains(s, "2 rollouts") || !strings.Contains(s, "1 unreadable line skipped") {
		t.Fatalf("summary: %s", s)
	}
	rep, err := Inspect(ctx, f.Home)
	if err != nil || rep.Files != 2 || rep.Compressed != 1 || rep.Bad != 1 || len(rep.BadFiles) != 1 ||
		!reflect.DeepEqual(rep.Versions, []string{cxt.DefaultVersion}) || rep.Recognized == 0 {
		t.Fatalf("inspect: %+v, %v", rep, err)
	}
	ds := Detect(ctx, []string{f.Home, filepath.Join(f.Home, "missing")})
	if !ds[0].Compatible || ds[0].Path != f.Home || ds[1].Compatible || ds[1].Exists {
		t.Fatalf("detect: %+v", ds)
	}
	facts := map[string]string{}
	for _, x := range ds[0].Facts {
		facts[x.Name] = x.Value
	}
	if facts["sessions"] != "2" || facts["compressed"] != "1" || facts["codex version"] != cxt.DefaultVersion || facts["source id"] != SourceID(f.Home) {
		t.Fatalf("facts: %v", facts)
	}
}

func TestCorruptCompressedRolloutIsSkippedUntilItChanges(t *testing.T) {
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	th.Conversation("a")
	th.Compress()
	if err := os.WriteFile(th.Path, []byte("not zstd"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := New(f.Home, policy(t, config.ModeMetrics), 100)
	d := newDB(t)
	cur := snapshot(t, src, "", false, d)
	if d.count(model.TableProviderTurns) != 0 {
		t.Fatal("corrupt rollout produced rows")
	}
	c, _ := parseCursor(cur)
	if st := c.Files[th.ID]; st == nil || !st.Skipped {
		t.Fatalf("cursor: %+v", c.Files)
	}
	if cur2, n := drain(t, src, cur, 100, d); n != 0 || cur2 != cur {
		t.Fatal("an unchanged corrupt rollout should not be read again")
	}
	rep, _ := Inspect(ctx, f.Home)
	if len(rep.Unreadable) != 1 {
		t.Fatalf("inspect: %+v", rep)
	}
}

func TestUnarchivedConversationDropsArchivedFlag(t *testing.T) {
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	th.Conversation("a")
	th.Archive()
	src := New(f.Home, policy(t, config.ModeMetrics), 100)
	d := newDB(t)
	cur := snapshot(t, src, "", false, d)
	if conv := d.conv(th.ID); !strings.Contains(conv.Attributes, `"archived":true`) {
		t.Fatalf("archived conversation: %+v", conv)
	}
	dst := filepath.Join(filepath.Dir(filepath.Dir(th.Path)), "sessions", filepath.Base(th.Path))
	if err := os.Rename(th.Path, dst); err != nil {
		t.Fatal(err)
	}
	if _, n := drain(t, src, cur, 100, d); n != 1 {
		t.Fatalf("unarchived rollout: %d records", n)
	}
	if conv := d.conv(th.ID); strings.Contains(conv.Attributes, `"archived"`) {
		t.Fatalf("unarchived conversation still archived: %+v", conv)
	}
}

func TestUnreadableCompressedRolloutIsRetried(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file permission bits do not deny reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("permissions are not enforced for root")
	}
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	th.Conversation("a")
	th.Compress()
	if err := os.Chmod(th.Path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(th.Path, 0o600) })
	src := New(f.Home, policy(t, config.ModeMetrics), 100)
	if _, err := src.Snapshot(ctx, "", false, newDB(t).emit); err == nil {
		t.Fatal("a rollout without read permission should fail the read, not be skipped")
	}
	if err := os.Chmod(th.Path, 0o600); err != nil {
		t.Fatal(err)
	}
	d := newDB(t)
	cur := snapshot(t, src, "", false, d)
	if d.count(model.TableProviderTurns) != 2 {
		t.Fatalf("provider turns once readable: %d", d.count(model.TableProviderTurns))
	}

	// Also when the cursor already knows the rollout.
	th2 := f.Thread(cxt.TUI)
	th2.Conversation("b")
	th2.Compress()
	if err := os.Chmod(th2.Path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(th2.Path, 0o600) })
	if _, err := src.Changes(ctx, cur, 100); err == nil {
		t.Fatal("Changes should fail while the rollout is unreadable")
	}
	if err := os.Chmod(th2.Path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, n := drain(t, src, cur, 100, d); n == 0 || d.count(model.TableProviderTurns) != 4 {
		t.Fatalf("after permission restored: %d records, %d provider turns", n, d.count(model.TableProviderTurns))
	}
}

func TestTurnContextModelAppliesToItsRunAndRawEvent(t *testing.T) {
	f := cxt.New(t)
	th := f.Thread(cxt.TUI)
	th.Append(th.TurnStarted()...)
	th.Append(th.UserMessage("first"))
	th.Append(th.TurnComplete())
	first := th.Turn()
	// The next turn starts with the previous model and names another one.
	lines := th.TurnStarted()
	lines[1] = strings.ReplaceAll(lines[1], `"`+cxt.DefaultModel+`"`, `"gpt-other"`)
	th.Append(lines...)
	th.Append(th.UserMessage("second"))

	d := newDB(t)
	snapshot(t, New(f.Home, policy(t, config.ModeMetrics), 100), "", true, d)
	if r := d.rows[model.TableRuns][first].(*model.RunRow); r.Model != cxt.DefaultModel {
		t.Fatalf("earlier run revised: %+v", r)
	}
	if r := d.rows[model.TableRuns][th.Turn()].(*model.RunRow); r.Model != "gpt-other" {
		t.Fatalf("run of the new context: %+v", r)
	}
	var models []string
	for _, r := range d.all {
		if e, ok := r.Row.(*model.RawEventRow); ok && e.EventType == "turn_context" {
			var m struct{ Model string }
			_ = json.Unmarshal([]byte(e.Metadata), &m)
			models = append(models, m.Model)
		}
	}
	if !reflect.DeepEqual(models, []string{cxt.DefaultModel, "gpt-other"}) {
		t.Fatalf("raw turn_context models: %v", models)
	}
}
