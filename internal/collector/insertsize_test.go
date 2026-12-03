package collector

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nedanwr/vario/internal/model"
)

// TestInsertByteLimit checks that no insert exceeds MaxInsertBytes (except one
// holding a single larger row), and that splitting a large backlog loses and
// doubles nothing, even when inserts are retried after a lost response.
func TestInsertByteLimit(t *testing.T) {
	h := setup(t)
	const limit = 4 << 10
	want := map[string]bool{"msg-user-1": true, "msg-asst-1": true}
	for i := range 30 {
		id := fmt.Sprintf("msg-big-%02d", i)
		text := strings.Repeat(string(rune('a'+i%26)), 1500)
		if i == 7 {
			text = strings.Repeat("z", 3*limit) // a single row larger than the limit
		}
		h.fix.Message(id, "thread-1", "run-1", "assistant", text, false)
		want[id] = true
	}
	opts := h.opts
	opts.MaxInsertRows = 1000
	opts.MaxInsertBytes = limit
	c := h.collector(t, opts)
	// The first two inserts are stored but their responses are lost: they are
	// retried under new tokens and their rows reach the database twice.
	h.sink.ambiguousData = 2

	res, err := c.Snapshot(ctx, h.src, false, true)
	if err != nil || res.Enqueued == 0 {
		t.Fatalf("snapshot: %+v %v", res, err)
	}
	for range 20 {
		if _, err = c.Drain(ctx); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := h.store.Stats(ctx); st.Rows != 0 {
		t.Fatalf("rows left in the spool: %+v", st)
	}

	h.sink.mu.Lock()
	var big int
	for _, in := range h.sink.inserts {
		if in.bytes > limit && in.rows != 1 {
			t.Errorf("insert into %s: %d bytes in %d rows, limit %d", in.table, in.bytes, in.rows, limit)
		}
		if in.bytes > limit {
			big++
		}
	}
	inserts := len(h.sink.inserts)
	h.sink.mu.Unlock()
	if big != 1 {
		t.Errorf("%d inserts larger than the limit, want 1 (the oversized row)", big)
	}

	// Every message arrived; with duplicates from the retries counted once
	// (ReplacingMergeTree FINAL), each exactly once.
	got := h.sink.latest(model.TableMessages, "message_id")
	if len(got) != len(want) {
		t.Fatalf("%d distinct messages delivered, want %d (%d inserts)", len(got), len(want), inserts)
	}
	for id := range want {
		if _, ok := got[id]; !ok {
			t.Errorf("message %s was lost", id)
		}
	}
	if got["msg-big-07"]["text"] != strings.Repeat("z", 3*limit) {
		t.Errorf("oversized message was changed")
	}
}
