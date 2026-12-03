// Package codextest writes synthetic Codex rollouts for tests. Their shape
// follows the rollouts Codex writes (both the format with usage records and
// app-server items and the earlier one with token_count and message events);
// the content is invented.
package codextest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Markers appear in the synthetic content of the corresponding kind, so that
// tests can check where each kind of content ends up.
const (
	PromptMarker    = "PROMPT-MARKER-2b6c"
	ReplyMarker     = "REPLY-MARKER-e81f"
	ReasoningMarker = "REASONING-MARKER-4d07"
	ToolInMarker    = "TOOLIN-MARKER-a3c5"
	ToolOutMarker   = "TOOLOUT-MARKER-77d1"
	PathMarker      = "pathmarker9c1e"
	BranchMarker    = "BRANCH-MARKER-5f2a"
	AgentMarker     = "AGENT-MARKER-0e6b"
	AccountMarker   = "ACCOUNT-MARKER-3a8d"
	InstrMarker     = "INSTRUCTIONS-MARKER-61f9"
	ErrorMarker     = "ERROR-MARKER-c2d4"
	DefaultModel    = "gpt-6.2-codex"
	DefaultCwd      = "/work/" + PathMarker + "/demo"
	DefaultVersion  = "0.172.0"
	DefaultBranch   = "feature/" + BranchMarker
	defaultBaseTime = "2026-03-04T05:06:07.000Z"
)

// Originators of Codex's own clients and of T3 Code.
const (
	TUI       = "codex-tui"
	Exec      = "codex_exec"
	T3Code    = "T3 Code"
	T3Desktop = "t3code_desktop"
)

// Fixture is a Codex home directory.
type Fixture struct {
	t     testing.TB
	Home  string // the home directory (~/.codex)
	clock time.Time
	seq   int
}

func New(t testing.TB) *Fixture {
	t.Helper()
	home := filepath.Join(t.TempDir(), ".codex")
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	base, _ := time.Parse(time.RFC3339Nano, defaultBaseTime)
	return &Fixture{t: t, Home: home, clock: base}
}

// now advances the fixture clock by one second and returns it.
func (f *Fixture) now() string {
	f.clock = f.clock.Add(time.Second)
	return f.clock.UTC().Format("2006-01-02T15:04:05.000Z")
}

// ID returns a deterministic, UUID-shaped identifier.
func (f *Fixture) ID() string {
	f.seq++
	return fmt.Sprintf("019c0000-0000-7000-8000-%012d", f.seq)
}

// Thread is one rollout file.
type Thread struct {
	f          *Fixture
	Path       string
	ID         string
	Originator string
	ordinal    int
	turn       string
	// Legacy writes the earlier format: no ordinals, message events and
	// token_count events without usage records.
	Legacy bool
	total  Usage
	header string // the serialized session_meta line
}

// Usage is the token usage of one response.
type Usage struct{ Input, Cached, Output, Reasoning uint64 }

func (u Usage) json() map[string]any {
	return map[string]any{"input_tokens": u.Input, "cached_input_tokens": u.Cached, "cache_write_input_tokens": 0,
		"output_tokens": u.Output, "reasoning_output_tokens": u.Reasoning, "total_tokens": u.Input + u.Output}
}

func (u Usage) add(v Usage) Usage {
	return Usage{u.Input + v.Input, u.Cached + v.Cached, u.Output + v.Output, u.Reasoning + v.Reasoning}
}

// Thread starts the rollout of a new thread with the given originator and
// writes its session_meta.
func (f *Fixture) Thread(originator string) *Thread {
	th := f.newThread(originator)
	th.Append(th.meta(nil))
	return th
}

// LegacyThread is Thread in the earlier rollout format.
func (f *Fixture) LegacyThread(originator string) *Thread {
	th := f.newThread(originator)
	th.Legacy = true
	th.Append(th.meta(nil))
	return th
}

func (f *Fixture) newThread(originator string) *Thread {
	id := f.ID()
	ts := f.clock.Add(time.Second)
	dir := filepath.Join(f.Home, "sessions", ts.Format("2006"), ts.Format("01"), ts.Format("02"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	name := "rollout-" + ts.Format("2006-01-02T15-04-05") + "-" + id + ".jsonl"
	return &Thread{f: f, Path: filepath.Join(dir, name), ID: id, Originator: originator}
}

func (th *Thread) meta(extra map[string]any) string {
	p := map[string]any{
		"id": th.ID, "session_id": th.ID, "timestamp": th.f.clock.Add(time.Second).Format("2006-01-02T15:04:05.000Z"),
		"cwd": DefaultCwd, "originator": th.Originator, "cli_version": DefaultVersion, "source": "cli",
		"model_provider": "openai", "creator_account_id": AccountMarker,
		"base_instructions": map[string]any{"text": "You are Codex. " + InstrMarker},
		"git":               map[string]any{"branch": DefaultBranch, "commit_hash": "abc"},
	}
	for k, v := range extra {
		p[k] = v
	}
	th.header = th.line("session_meta", p)
	return th.header
}

// Subagent starts the rollout of a subagent spawned by th. With fork, the
// subagent's rollout starts with a copy of th's session_meta and of the
// given lines of th, as forked subagents' rollouts do.
func (th *Thread) Subagent(nickname string, fork bool, copied ...string) *Thread {
	sub := th.f.newThread(th.Originator)
	sub.Legacy = th.Legacy
	spawn := map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{
		"parent_thread_id": th.ID, "depth": 1, "agent_path": "/root/" + AgentMarker, "agent_nickname": nickname, "agent_role": nil}}}
	extra := map[string]any{"source": spawn, "session_id": th.ID, "parent_thread_id": th.ID,
		"agent_nickname": nickname, "agent_path": "/root/" + AgentMarker, "thread_source": "subagent"}
	if fork {
		extra["forked_from_id"] = th.ID
		extra["subagent_history_start_ordinal"] = len(copied) + 2
	} else {
		// Earlier versions record a history start for threads that copy nothing.
		extra["subagent_history_start_ordinal"] = 7
	}
	sub.Append(sub.meta(extra))
	if fork {
		sub.Append(sub.renumber(th.header))
		for _, l := range copied {
			sub.Append(sub.renumber(l))
		}
	}
	return sub
}

// renumber gives a copied line the next ordinal of th's rollout.
func (th *Thread) renumber(l string) string {
	var v map[string]any
	if err := json.Unmarshal([]byte(l), &v); err != nil {
		th.f.t.Fatal(err)
	}
	if _, ok := v["ordinal"]; ok {
		v["ordinal"] = th.ordinal
		th.ordinal++
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func (th *Thread) line(typ string, payload map[string]any) string {
	v := map[string]any{"timestamp": th.f.now(), "type": typ, "payload": payload}
	if !th.Legacy {
		v["ordinal"] = th.ordinal
		th.ordinal++
	}
	b, err := json.Marshal(v)
	if err != nil {
		th.f.t.Fatal(err)
	}
	return string(b)
}

// AppendRaw appends data to the rollout as it is.
func (th *Thread) AppendRaw(data string) {
	f, err := os.OpenFile(th.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		th.f.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(data); err != nil {
		th.f.t.Fatal(err)
	}
}

// Append appends complete lines.
func (th *Thread) Append(lines ...string) {
	for _, l := range lines {
		th.AppendRaw(l + "\n")
	}
}

// TurnStarted opens a turn (task_started) and writes its turn context.
func (th *Thread) TurnStarted() []string {
	th.turn = th.f.ID()
	return []string{
		th.line("event_msg", map[string]any{"type": "task_started", "turn_id": th.turn, "model_context_window": 258400}),
		th.line("turn_context", map[string]any{"turn_id": th.turn, "cwd": DefaultCwd, "model": DefaultModel,
			"approval_policy": "on-request", "sandbox_policy": map[string]any{"type": "workspace-write"},
			"collaboration_mode": map[string]any{"mode": "default", "settings": map[string]any{"model": DefaultModel, "reasoning_effort": "high"}}}),
	}
}

// Turn returns the current turn id.
func (th *Thread) Turn() string { return th.turn }

// UserMessage is a user prompt (an item_completed UserMessage, or a
// user_message event in the earlier format).
func (th *Thread) UserMessage(text string) string {
	if th.Legacy {
		return th.line("event_msg", map[string]any{"type": "user_message", "message": text, "images": []any{}})
	}
	return th.line("event_msg", map[string]any{"type": "item_completed", "thread_id": th.ID, "turn_id": th.turn,
		"item": map[string]any{"type": "UserMessage", "id": th.f.ID(), "content": []any{map[string]any{"type": "text", "text": text}}}})
}

// AgentMessage is an assistant message.
func (th *Thread) AgentMessage(text string) string {
	if th.Legacy {
		return th.line("event_msg", map[string]any{"type": "agent_message", "message": text, "phase": "final_answer"})
	}
	return th.line("event_msg", map[string]any{"type": "item_completed", "thread_id": th.ID, "turn_id": th.turn,
		"item": map[string]any{"type": "AgentMessage", "id": th.f.ID(), "phase": "final_answer",
			"content": []any{map[string]any{"type": "Text", "text": text}}}})
}

// Reasoning is a reasoning item with a summary.
func (th *Thread) Reasoning(text string) string {
	return th.line("response_item", map[string]any{"type": "reasoning", "id": "rs_" + th.f.ID(),
		"summary": []any{map[string]any{"type": "summary_text", "text": text}}, "content": nil, "encrypted_content": "gAAAA"})
}

// FunctionCall is a function tool call; arguments is its JSON input.
func (th *Thread) FunctionCall(callID, name, arguments string) string {
	return th.line("response_item", map[string]any{"type": "function_call", "id": "fc_" + callID, "name": name,
		"arguments": arguments, "call_id": callID})
}

// MCPCall is a namespaced (MCP) tool call.
func (th *Thread) MCPCall(callID, namespace, name, arguments string) string {
	return th.line("response_item", map[string]any{"type": "function_call", "id": "fc_" + callID, "name": name,
		"namespace": namespace, "arguments": arguments, "call_id": callID})
}

// FunctionOutput is a function tool call's output.
func (th *Thread) FunctionOutput(callID, output string) string {
	return th.line("response_item", map[string]any{"type": "function_call_output", "call_id": callID, "output": output})
}

// Patch is an apply_patch call editing path.
func (th *Thread) Patch(callID, path string) string {
	return th.line("response_item", map[string]any{"type": "custom_tool_call", "status": "completed", "call_id": callID,
		"name": "apply_patch", "input": "*** Begin Patch\n*** Update File: " + path + "\n+" + ToolInMarker + "\n*** End Patch\n"})
}

// CustomOutput is a custom tool call's output (a list of content items).
func (th *Thread) CustomOutput(callID, output string) string {
	return th.line("response_item", map[string]any{"type": "custom_tool_call_output", "call_id": callID,
		"output": []any{map[string]any{"type": "input_text", "text": output}}})
}

// WebSearch is a web search call.
func (th *Thread) WebSearch(query string) string {
	return th.line("response_item", map[string]any{"type": "web_search_call", "id": "ws_" + th.f.ID(), "status": "completed",
		"action": map[string]any{"type": "search", "query": query}})
}

// Response records one API response's usage: a token_usage_record followed
// by the token_count event (only the token_count event in the earlier
// format), whose total is the thread's cumulative usage.
func (th *Thread) Response(responseID string, u Usage) []string {
	th.total = th.total.add(u)
	var rec string
	if !th.Legacy {
		rec = th.line("token_usage_record", map[string]any{"thread_id": th.ID, "turn_id": th.turn, "session_id": th.ID,
			"response_id": responseID, "usage": u.json()})
	}
	count := th.line("event_msg", map[string]any{"type": "token_count", "info": map[string]any{
		"total_token_usage": th.total.json(), "last_token_usage": u.json(), "model_context_window": 258400},
		"rate_limits": map[string]any{"primary": map[string]any{"used_percent": 5.0}}})
	if th.Legacy {
		return []string{count}
	}
	return []string{rec, count}
}

// RepeatedTokenCount repeats the last token_count event (Codex writes one
// again, for example when only the rate limits changed).
func (th *Thread) RepeatedTokenCount() string {
	return th.line("event_msg", map[string]any{"type": "token_count", "info": map[string]any{
		"total_token_usage": th.total.json(), "last_token_usage": Usage{}.json()}})
}

// RateLimitsOnly is a token_count event without usage.
func (th *Thread) RateLimitsOnly() string {
	return th.line("event_msg", map[string]any{"type": "token_count", "info": nil,
		"rate_limits": map[string]any{"primary": map[string]any{"used_percent": 6.0}}})
}

// TurnComplete ends the current turn.
func (th *Thread) TurnComplete() string {
	return th.line("event_msg", map[string]any{"type": "task_complete", "turn_id": th.turn, "last_agent_message": ReplyMarker})
}

// TurnAborted ends the current turn as interrupted.
func (th *Thread) TurnAborted() string {
	return th.line("event_msg", map[string]any{"type": "turn_aborted", "turn_id": th.turn, "reason": "interrupted"})
}

// Compacted is a context compaction.
func (th *Thread) Compacted() string {
	return th.line("compacted", map[string]any{"message": "summary", "replacement_history": []any{map[string]any{"type": "message"}}})
}

// Error is an error event.
func (th *Thread) Error() string {
	return th.line("event_msg", map[string]any{"type": "error", "message": "stream failed " + ErrorMarker})
}

// Conversation appends one complete turn: a prompt, reasoning, a command
// that succeeds, a patch, two responses and a reply. It returns the
// responses' ids and the command's call id.
func (th *Thread) Conversation(prefix string) (resp1, resp2, call string) {
	resp1, resp2, call = "resp_"+prefix+"1", "resp_"+prefix+"2", "call_"+prefix
	th.Append(th.TurnStarted()...)
	th.Append(th.UserMessage("Fix the bug " + PromptMarker))
	th.Append(th.Reasoning("Thinking " + ReasoningMarker))
	th.Append(th.FunctionCall(call, "exec_command", `{"cmd":"go test ./... `+ToolInMarker+`"}`))
	th.Append(th.Response(resp1, Usage{Input: 1000, Cached: 600, Output: 50, Reasoning: 20})...)
	th.Append(th.FunctionOutput(call, "Process exited with code 0\nOutput:\nok "+ToolOutMarker))
	th.Append(th.Patch(call+"p", "internal/"+PathMarker+".go"))
	th.Append(th.CustomOutput(call+"p", "Success. Updated the following files"))
	th.Append(th.AgentMessage("Fixed " + ReplyMarker))
	th.Append(th.Response(resp2, Usage{Input: 1200, Cached: 1000, Output: 80, Reasoning: 0})...)
	th.Append(th.TurnComplete())
	return resp1, resp2, call
}

// Compress replaces the rollout with its compressed copy (.jsonl.zst), as
// Codex does with older rollouts.
func (th *Thread) Compress() {
	b, err := os.ReadFile(th.Path)
	if err != nil {
		th.f.t.Fatal(err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		th.f.t.Fatal(err)
	}
	out := enc.EncodeAll(b, nil)
	enc.Close()
	if err := os.WriteFile(th.Path+".zst", out, 0o600); err != nil {
		th.f.t.Fatal(err)
	}
	if err := os.Remove(th.Path); err != nil {
		th.f.t.Fatal(err)
	}
	th.Path += ".zst"
}

// Archive moves the rollout to archived_sessions, as archiving a thread does.
func (th *Thread) Archive() {
	dir := filepath.Join(th.f.Home, "archived_sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		th.f.t.Fatal(err)
	}
	dst := filepath.Join(dir, filepath.Base(th.Path))
	if err := os.Rename(th.Path, dst); err != nil {
		th.f.t.Fatal(err)
	}
	th.Path = dst
}

// Rel returns the rollout's path below the home directory, with slashes.
func (th *Thread) Rel() string {
	rel, _ := filepath.Rel(th.f.Home, th.Path)
	return strings.ReplaceAll(rel, string(filepath.Separator), "/")
}
