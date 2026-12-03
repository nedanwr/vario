package collector

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nedanwr/vario/internal/config"
	"github.com/nedanwr/vario/internal/model"
	"github.com/nedanwr/vario/internal/privacy"
	"github.com/nedanwr/vario/internal/sources"
	"github.com/nedanwr/vario/internal/sources/codex"
	cxt "github.com/nedanwr/vario/internal/sources/codex/codextest"
	"github.com/nedanwr/vario/internal/sources/t3code"
	"github.com/nedanwr/vario/internal/sources/t3code/t3codetest"
	"github.com/nedanwr/vario/internal/spool"
)

// T3 Code and Codex are collected together. Codex activity is collected
// while it is being written, rollouts run by T3 Code are never collected
// from Codex, and moving or compressing rollouts re-sends nothing.
func TestRunCollectsT3CodeAndCodexTogether(t *testing.T) {
	t3 := t3codetest.New(t)
	t3.Standard()
	cf := cxt.New(t)
	main := cf.Thread(cxt.TUI)
	main.Conversation("a")
	byT3 := cf.Thread(cxt.T3Code)
	byT3.Conversation("t3")

	store, err := spool.Open(filepath.Join(t.TempDir(), "state.db"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	pc := config.Default().Privacy
	pol, err := privacy.New(pc)
	if err != nil {
		t.Fatal(err)
	}
	t3src := t3code.New(t3.Path, pol, 3)
	t.Cleanup(func() { t3src.Close() })
	cxsrc := codex.New(cf.Home, pol, 3)
	sink := newSink()
	opts := Options{
		PollInterval: 20 * time.Millisecond, ReconcileInterval: time.Hour, BatchSize: 4,
		FlushInterval: 20 * time.Millisecond, MaxInsertRows: 7, RetryInitial: 10 * time.Millisecond, RetryMax: 50 * time.Millisecond,
		PolicyFingerprint: pol.Fingerprint(), Endpoint: "http://127.0.0.1:8123", Database: "vario",
	}
	newCollector := func() *Collector {
		c := New(store, sink, []sources.Source{t3src, cxsrc}, opts, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if _, err := c.Prepare(ctx, true); err != nil {
			t.Fatal(err)
		}
		return c
	}
	turnsOf := func(id string) map[string]map[string]any {
		out := map[string]map[string]any{}
		for k, r := range sink.latest(model.TableProviderTurns, "provider_turn_id") {
			if r["source_id"] == id {
				out[k] = r
			}
		}
		return out
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- newCollector().Run(runCtx) }()
	waitUntil(t, "both backfills", func() bool {
		return len(turnsOf(cxsrc.ID())) == 2 && len(turnsOf(t3src.ID())) == 1
	})

	// Codex keeps writing: a command whose output arrives later and a new turn.
	main.Append(main.TurnStarted()...)
	main.Append(main.UserMessage("more"))
	main.Append(main.FunctionCall("call_live", "exec_command", `{"cmd":"make"}`))
	main.Append(main.Response("resp_live", cxt.Usage{Input: 5, Output: 50})...)
	byT3.Conversation("t3live")
	waitUntil(t, "the running command", func() bool {
		r := sink.latest(model.TableExecutionEvents, "event_id")["call_live"]
		return r != nil && r["status"] == "running"
	})
	main.Append(main.FunctionOutput("call_live", "Process exited with code 0\n"))
	main.Append(main.TurnComplete())
	waitUntil(t, "live activity", func() bool {
		r := sink.latest(model.TableExecutionEvents, "event_id")["call_live"]
		run := sink.latest(model.TableRuns, "run_id")[main.Turn()]
		return r != nil && r["status"] == "completed" && len(turnsOf(cxsrc.ID())) == 3 &&
			run != nil && run["status"] == "completed"
	})
	var out float64
	for _, r := range turnsOf(cxsrc.ID()) {
		out += r["output_tokens"].(float64)
	}
	if out != 50+80+50 {
		t.Fatalf("codex output tokens: %v", out)
	}
	for k, r := range sink.latest(model.TableConversations, "conversation_id") {
		if k == byT3.ID {
			t.Fatalf("a thread run by T3 Code was collected from Codex: %v", r)
		}
	}

	// Codex compresses and archives the rollout: only the conversation is
	// sent again, now marked archived. The baseline is taken once the
	// completed run above was collected and everything was delivered.
	waitUntil(t, "an empty spool", func() bool { st, _ := store.Stats(ctx); return st.Rows == 0 })
	inserts := sink.insertCount()
	main.Compress()
	main.Archive()
	waitUntil(t, "the archived conversation", func() bool {
		attrs, _ := sink.latest(model.TableConversations, "conversation_id")[main.ID]["attributes"].(string)
		return strings.Contains(attrs, `"archived":true`)
	})
	time.Sleep(300 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, in := range sink.inserts[inserts:] {
		if in.table != model.TableConversations {
			t.Fatalf("a moved and compressed rollout inserted into %s", in.table)
		}
	}
}
