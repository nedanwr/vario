package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strconv"
)

const cursorVersion = 1

// cursor is the persisted collection progress of a source.
type cursor struct {
	V int `json:"v"`
	// Clock is the last version assigned to a record (see clock).
	Clock uint64 `json:"clock"`
	// Files maps each rollout's key (its thread id, see rollout.key) to its state.
	Files map[string]*fileState `json:"files"`
}

func parseCursor(s string) (cursor, bool) {
	var c cursor
	if s == "" || json.Unmarshal([]byte(s), &c) != nil || c.V != cursorVersion {
		return cursor{}, false
	}
	if c.Files == nil {
		c.Files = map[string]*fileState{}
	}
	return c, true
}

func (c *cursor) String() string {
	b, _ := json.Marshal(c)
	return string(b)
}

// Summary describes a cursor for status output.
func Summary(s string) string {
	c, ok := parseCursor(s)
	if !ok {
		return "-"
	}
	var bytes, bad int64
	for _, f := range c.Files {
		bytes += f.Off
		bad += f.Bad
	}
	out := pluralize(len(c.Files), "rollout") + ", " + humanBytes(bytes) + " read"
	if bad > 0 {
		out += ", " + pluralize(int(bad), "unreadable line") + " skipped"
	}
	return out
}

func pluralize(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// fileState is the progress through one rollout. Offsets count bytes of the
// rollout's content: of the file itself, or of its decompressed content for
// a compressed (.jsonl.zst) rollout.
type fileState struct {
	// Off is the number of bytes consumed; it always ends on a line boundary.
	Off int64 `json:"off"`
	// Rel, Size and MTime are the file's path below the root, size and
	// modification time when it was last read to the end; while all three
	// are unchanged there is nothing to read. Codex moves rollouts (to
	// archived_sessions) and compresses them in place, which changes the
	// path but not the content.
	Rel   string `json:"rel,omitempty"`
	Size  int64  `json:"size,omitempty"`
	MTime int64  `json:"mt,omitempty"`
	// Head is a hash of the first HeadLen bytes (the first line, at most
	// headMax bytes) and Tail one of the TailLen bytes before Off. A rollout
	// whose head or tail no longer match was replaced or rewritten and is
	// read again from the start.
	HeadLen int    `json:"hl,omitempty"`
	Head    string `json:"hh,omitempty"`
	TailLen int    `json:"tl,omitempty"`
	Tail    string `json:"th,omitempty"`
	// Epoch counts how often the rollout was found replaced.
	Epoch int `json:"ep,omitempty"`
	// Bad counts lines that could not be parsed (or were too long) and were skipped.
	Bad int64 `json:"bad,omitempty"`
	// LastTS is the last line timestamp seen; lines without one are placed at it.
	LastTS string `json:"ts,omitempty"`
	// Skipped is set for a compressed rollout that could not be read (too
	// large or corrupt); it is tried again when the file changes.
	Skipped bool `json:"skip,omitempty"`
	// Own is who runs the rollout: HarnessT3Code or ownSelf (see
	// harness.go), decided by its first line.
	Own string `json:"own,omitempty"`
	// T is the parse state of the rollout's thread.
	T *threadState `json:"t,omitempty"`
}

func (f *fileState) unchanged(t rollout) bool {
	return (f.Off > 0 || f.Skipped) && f.Rel == t.rel && f.Size == t.size && f.MTime == t.mod
}

const (
	headMax = 4096
	tailMax = 4096
)

func hashBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

func (f *fileState) setHead(line []byte, length int64) {
	n := min(length, headMax)
	b := line
	if int64(len(b)) >= n {
		b = b[:n]
	} else {
		// The line's newline (or skipped content) falls inside the head.
		b = append(append([]byte{}, line...), '\n')
		if int64(len(b)) > n {
			b = b[:n]
		}
	}
	f.HeadLen, f.Head = int(n), hashBytes(b)
}

// setTail records the hash of the bytes before the offset.
func (f *fileState) setTail(r io.ReaderAt) error {
	n := min(f.Off, tailMax)
	if n == 0 {
		f.TailLen, f.Tail = 0, ""
		return nil
	}
	buf := make([]byte, n)
	if _, err := r.ReadAt(buf, f.Off-n); err != nil {
		return err
	}
	f.TailLen, f.Tail = int(n), hashBytes(buf)
	return nil
}

// verify reports whether the content still begins with what was read
// before: not truncated below the offset, same first line, same bytes before
// the offset.
func (f *fileState) verify(r io.ReaderAt, size int64) (bool, error) {
	if size < f.Off {
		return false, nil
	}
	check := func(off int64, n int, want string) (bool, error) {
		if n == 0 {
			return true, nil
		}
		buf := make([]byte, n)
		if _, err := r.ReadAt(buf, off); err != nil {
			if err == io.EOF {
				return false, nil
			}
			return false, err
		}
		return hashBytes(buf) == want, nil
	}
	if ok, err := check(0, f.HeadLen, f.Head); !ok || err != nil {
		return ok, err
	}
	return check(f.Off-int64(f.TailLen), f.TailLen, f.Tail)
}

// threadState is what a rollout's later lines need from its earlier ones.
// Text is only kept here when the privacy policy collects it, and then
// already redacted.
type threadState struct {
	ID         string   `json:"id"`
	Created    string   `json:"cr,omitempty"`
	Updated    string   `json:"up,omitempty"`
	Project    string   `json:"p,omitempty"`
	Provider   string   `json:"pv,omitempty"`
	Model      string   `json:"m,omitempty"`
	Approval   string   `json:"ap,omitempty"`
	Sandbox    string   `json:"sb,omitempty"`
	Mode       string   `json:"md,omitempty"`
	Effort     string   `json:"ef,omitempty"`
	Originator string   `json:"or,omitempty"`
	Version    string   `json:"ver,omitempty"`
	Client     string   `json:"cl,omitempty"`
	Branch     string   `json:"b,omitempty"`
	Fork       string   `json:"fk,omitempty"`
	Sub        *subInfo `json:"sub,omitempty"`
	// Inherited describes the lines a forked or spawned thread copied from
	// its parent (see normalizer.inherited).
	HistStart *int64 `json:"hs,omitempty"`
	MetaTS    string `json:"mts,omitempty"`
	// Window is the model's context window, when reported.
	Window *uint64   `json:"win,omitempty"`
	Runs   int64     `json:"nr,omitempty"`
	Turns  int64     `json:"nt,omitempty"`
	Events int64     `json:"ne,omitempty"`
	Run    *runState `json:"run,omitempty"`
	// Total is the cumulative token count of the last token_count event, so
	// that a repeated event is not counted again. Records is set once the
	// rollout has token_usage_record lines, which then replace token_count
	// events as the usage measurement.
	Total   *uint64               `json:"tot,omitempty"`
	Records bool                  `json:"rec,omitempty"`
	Tools   map[string]*toolState `json:"tools,omitempty"`
	Order   []string              `json:"to,omitempty"`
}

// subInfo describes a subagent thread.
type subInfo struct {
	Parent   string `json:"parent,omitempty"`
	Root     string `json:"root,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Depth    *int64 `json:"depth,omitempty"`
	Nickname string `json:"nick,omitempty"`
	Role     string `json:"role,omitempty"`
	Path     string `json:"path,omitempty"`
}

// runState is the current run: one Codex turn (task) and the work it caused.
type runState struct {
	ID        string `json:"id"`
	Ord       int64  `json:"ord"`
	UserMsg   string `json:"msg,omitempty"`
	Requested string `json:"req,omitempty"`
	Started   string `json:"st,omitempty"`
	Completed string `json:"done,omitempty"`
	Status    string `json:"status"`
	Model     string `json:"m,omitempty"`
	Reason    string `json:"why,omitempty"`
}

// toolState is a tool call whose output has not been seen yet.
type toolState struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Ord       int64  `json:"ord"`
	Run       string `json:"run,omitempty"`
	Started   string `json:"st,omitempty"`
	InBytes   uint64 `json:"inb"`
	Input     string `json:"in,omitempty"`
	FileName  string `json:"file,omitempty"`
	Redact    uint32 `json:"red,omitempty"`
	Truncated bool   `json:"trunc,omitempty"`
}
