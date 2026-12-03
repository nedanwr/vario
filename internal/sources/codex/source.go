// Package codex collects conversations, tool executions and token usage
// from the session rollouts the Codex CLI, IDE extension and desktop app keep
// on this machine.
//
// Codex appends one JSON object per line to a rollout per thread:
//
//	<codex home>/sessions/YYYY/MM/DD/rollout-<timestamp>-<thread id>.jsonl
//	<codex home>/archived_sessions/rollout-<timestamp>-<thread id>.jsonl
//
// and later compresses older rollouts in place (.jsonl.zst). Archiving a
// thread moves its rollout. The files are only ever opened for reading,
// without locks.
//
// Collection is incremental and forward-only: the cursor records, per
// thread, how many bytes of its rollout were consumed (always ending on a
// complete line), a fingerprint of the first line and of the bytes just
// before the offset (to detect replaced or rewritten files) and the small
// amount of parse state needed to continue mid-file (the open run and
// unanswered tool calls). New lines are therefore read exactly once in
// normal operation; a rollout that was moved or compressed is opened once to
// check that its content is unchanged, and whole rollouts are re-read only
// by a full re-read (after a privacy change, a forced backfill or a replaced
// file).
package codex

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/nedanwr/vario/internal/model"
	"github.com/nedanwr/vario/internal/privacy"
	"github.com/nedanwr/vario/internal/sources"
)

const Kind = "codex"

// EnvHome is the variable Codex reads its home directory from (default ~/.codex).
const EnvHome = "CODEX_HOME"

const (
	sessionsDir = "sessions"
	archivedDir = "archived_sessions"
)

// DefaultPaths are the Codex home directories checked during discovery, in order.
func DefaultPaths() []string {
	var out []string
	if d := os.Getenv(EnvHome); d != "" {
		out = append(out, d)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if p := filepath.Join(home, ".codex"); len(out) == 0 || out[0] != p {
			out = append(out, p)
		}
	}
	return out
}

// ResolveRoot accepts either Codex's home directory or its sessions (or
// archived_sessions) directory and returns the home directory.
func ResolveRoot(p string) string {
	if p == "" {
		return p
	}
	p = filepath.Clean(p)
	switch filepath.Base(p) {
	case sessionsDir, archivedDir:
		return filepath.Dir(p)
	}
	return p
}

type Source struct {
	root      string
	id        string
	host      string
	policy    *privacy.Policy
	batchSize int

	mu sync.Mutex // serializes reads; the collector runs one loop per source
}

// New prepares a source for the rollouts under path (Codex's home directory
// or its sessions directory).
func New(path string, policy *privacy.Policy, batchSize int) *Source {
	if batchSize <= 0 {
		batchSize = 500
	}
	host, _ := os.Hostname()
	return &Source{root: ResolveRoot(path), id: SourceID(path), host: host, policy: policy, batchSize: batchSize}
}

// SourceID derives a stable identifier for the rollouts of one Codex home
// directory: a hash of this machine's identifier (or host name) and the
// directory. It reveals neither.
func SourceID(path string) string {
	sum := sha256.Sum256([]byte(machineID() + "\x00" + filepath.Clean(ResolveRoot(path))))
	return Kind + ":" + hex.EncodeToString(sum[:8])
}

func (s *Source) Kind() string     { return Kind }
func (s *Source) ID() string       { return s.id }
func (s *Source) Location() string { return s.root }
func (s *Source) Close() error     { return nil }

// ErrUnavailable means the Codex home directory cannot currently be read.
var ErrUnavailable = errors.New("codex rollouts unavailable")

// clock returns the version for records produced now: wall-clock
// milliseconds, never lower than (and always above) the last one used, so
// later revisions of a record always win even if the clock steps back.
func clock(last uint64) uint64 {
	v := uint64(time.Now().UnixMilli())
	if v <= last {
		v = last + 1
	}
	return v
}

func (s *Source) sourceRecord(version uint64) model.Record {
	return model.Record{Table: model.TableSources, Key: s.id, Row: &model.SourceRow{
		Envelope:       model.Envelope{SourceID: s.id, Version: version},
		SourceKind:     Kind,
		HostName:       s.host,
		Location:       s.root,
		CollectionMode: s.policy.Mode(),
	}}
}

// rollout is one discovered rollout file.
type rollout struct {
	// key identifies the thread across moves and compression: the thread id
	// in the file name, or the path without .zst if it has none.
	key  string
	rel  string // slash-separated path below the root
	path string
	size int64
	mod  int64
	// zst is set for compressed rollouts and archived for those in
	// archived_sessions.
	zst      bool
	archived bool
}

var rolloutName = regexp.MustCompile(`^rollout-.*?([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.jsonl(\.zst)?$`)

// parseName reports whether name is a rollout and returns its thread id
// ("" if the name has none) and whether it is compressed.
func parseName(name string) (id string, zst, ok bool) {
	if !strings.HasPrefix(name, "rollout-") {
		return "", false, false
	}
	zst = strings.HasSuffix(name, ".jsonl.zst")
	if !zst && !strings.HasSuffix(name, ".jsonl") {
		return "", false, false
	}
	if m := rolloutName.FindStringSubmatch(name); m != nil {
		id = strings.ToLower(m[1])
	}
	return id, zst, true
}

// listing is the result of discovery: the rollouts found and whether some
// directories could not be read. Cursor entries of rollouts that were not
// found are then kept: the files may still exist.
type listing struct {
	files      []rollout
	unreadable []string
	// dups counts files of a thread other than the one read (a copy that is
	// being compressed or moved).
	dups int
}

func (l listing) keep(string) bool { return len(l.unreadable) > 0 }

// list discovers rollouts below the root in a stable order.
func (s *Source) list() (listing, error) {
	st, err := os.Stat(s.root)
	if err != nil {
		return listing{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if !st.IsDir() {
		return listing{}, fmt.Errorf("%w: %s is not a directory", ErrUnavailable, s.root)
	}
	return scanRollouts(s.root)
}

// isArchived reports whether rel (see rollout.rel) is in archived_sessions.
func isArchived(rel string) bool { return strings.HasPrefix(rel, archivedDir+"/") }

// gone reports whether err means that a path no longer exists.
func gone(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// maxDepth bounds the directory levels searched below sessions/ (YYYY/MM/DD).
const maxDepth = 4

func scanRollouts(root string) (listing, error) {
	if _, err := os.ReadDir(root); err != nil {
		return listing{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	var l listing
	var found []rollout
	walk := func(dir string, archived bool) {
		base := filepath.Join(root, dir)
		_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if err != nil {
				if !gone(err) {
					l.unreadable = append(l.unreadable, rel)
				}
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if p != base && strings.Count(rel, "/") >= maxDepth {
					return fs.SkipDir
				}
				return nil
			}
			id, zst, ok := parseName(d.Name())
			if !ok {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				if !gone(err) {
					l.unreadable = append(l.unreadable, rel)
				}
				return nil
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			key := id
			if key == "" {
				key = strings.TrimSuffix(rel, ".zst")
			}
			found = append(found, rollout{key: key, rel: rel, path: p, size: info.Size(), mod: info.ModTime().UnixNano(), zst: zst, archived: archived})
			return nil
		})
	}
	walk(sessionsDir, false)
	walk(archivedDir, true)
	// One file per thread: a plain rollout over its compressed copy (Codex
	// removes the plain file once the copy is complete), then the larger one.
	sort.Slice(found, func(i, j int) bool {
		a, b := found[i], found[j]
		if a.key != b.key {
			return a.key < b.key
		}
		if a.zst != b.zst {
			return !a.zst
		}
		if a.size != b.size {
			return a.size > b.size
		}
		return a.rel < b.rel
	})
	for i, f := range found {
		if i > 0 && found[i-1].key == f.key {
			l.dups++
			continue
		}
		l.files = append(l.files, f)
	}
	return l, nil
}

// content is a rollout's content, readable at any offset.
type content interface {
	io.ReaderAt
	io.Closer
}

// maxDecompressed bounds the memory used for one compressed rollout; larger
// ones are skipped (and reported by doctor).
const maxDecompressed = 1 << 30

var (
	errTooLarge = errors.New("compressed rollout too large")
	// errCorrupt means the compressed content itself cannot be decoded, as
	// opposed to the file not being readable right now.
	errCorrupt = errors.New("compressed rollout corrupt")
)

type memContent struct{ *bytes.Reader }

func (memContent) Close() error { return nil }

// opened is an open rollout: its content and size, and the size and
// modification time of the file (which differ for a compressed rollout).
type opened struct {
	content
	size      int64
	disk, mod int64
}

// open opens a rollout's content, decompressing a compressed one in memory.
func open(t rollout) (opened, error) {
	f, err := openShared(t.path)
	if err != nil {
		return opened{}, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return opened{}, err
	}
	o := opened{content: f, size: st.Size(), disk: st.Size(), mod: st.ModTime().UnixNano()}
	if !t.zst {
		return o, nil
	}
	defer f.Close()
	b, err := decompress(f)
	if err != nil {
		return opened{}, err
	}
	o.content, o.size = memContent{bytes.NewReader(b)}, int64(len(b))
	return o, nil
}

func decompress(r io.Reader) ([]byte, error) {
	dec, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxDecompressed))
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	b, err := io.ReadAll(io.LimitReader(dec, maxDecompressed+1))
	if err != nil {
		if errors.Is(err, zstd.ErrDecoderSizeExceeded) || errors.Is(err, zstd.ErrWindowSizeExceeded) {
			return nil, errTooLarge
		}
		var pe *fs.PathError
		if errors.As(err, &pe) {
			return nil, err // reading the file failed: try again later
		}
		return nil, fmt.Errorf("%w: %v", errCorrupt, err)
	}
	if len(b) > maxDecompressed {
		return nil, errTooLarge
	}
	return b, nil
}

// Snapshot reads every rollout. Without a previous cursor, or with
// includeHistory, every rollout is read from the start and every line is
// also emitted as a raw event. Otherwise only rollouts that changed since
// prevCursor are read, from where it left off (re-reading replaced files in
// full).
func (s *Source) Snapshot(ctx context.Context, prevCursor string, includeHistory bool, emit func([]model.Record) error) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.list()
	if err != nil {
		return "", err
	}
	prev, ok := parseCursor(prevCursor)
	full := includeHistory || !ok
	cur := &cursor{V: cursorVersion, Files: map[string]*fileState{}}
	if !full {
		cur.Files = prev.Files
	}
	b := &batcher{limit: s.batchSize, emit: emit, version: clock(prev.Clock)}
	if err := emit([]model.Record{s.sourceRecord(b.version)}); err != nil {
		return "", err
	}
	seen := map[string]bool{}
	for _, t := range l.files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		seen[t.key] = true
		fst := cur.Files[t.key]
		if fst == nil {
			fst = &fileState{}
			cur.Files[t.key] = fst
		}
		if !full && fst.unchanged(t) {
			continue
		}
		if err := s.readFile(ctx, t, fst, b, false); err != nil {
			return "", err
		}
	}
	for key := range cur.Files {
		if !seen[key] && !l.keep(key) {
			delete(cur.Files, key)
		}
	}
	if err := b.flush(); err != nil {
		return "", err
	}
	cur.Clock = b.version
	return cur.String(), nil
}

// Changes reads lines appended since cursor. Rollouts that were replaced or
// truncated are re-read from the start.
func (s *Source) Changes(ctx context.Context, cursorStr string, limit int) (sources.ChangeSet, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := parseCursor(cursorStr)
	if !ok {
		return sources.ChangeSet{Reconcile: "no valid cursor"}, nil
	}
	l, err := s.list()
	if err != nil {
		return sources.ChangeSet{}, err
	}
	if limit <= 0 {
		limit = s.batchSize
	}
	var recs []model.Record
	b := &batcher{limit: limit, version: clock(cur.Clock), emit: func(r []model.Record) error { recs = append(recs, r...); return nil }}
	changed, more := false, false
	seen := map[string]bool{}
	for _, t := range l.files {
		seen[t.key] = true
		fst := cur.Files[t.key]
		if fst == nil {
			fst = &fileState{}
			cur.Files[t.key] = fst
			changed = true
		}
		if fst.unchanged(t) {
			continue
		}
		if b.full() {
			more = true
			break
		}
		before := *fst
		if err := s.readFile(ctx, t, fst, b, true); err != nil {
			return sources.ChangeSet{}, err
		}
		if fst.Off != before.Off || fst.Rel != before.Rel || fst.Size != before.Size || fst.MTime != before.MTime ||
			fst.Epoch != before.Epoch || fst.Bad != before.Bad || fst.Skipped != before.Skipped {
			changed = true
		}
		if b.full() && fst.MTime == 0 {
			// Stopped at the limit before the end of the rollout.
			more = true
			break
		}
	}
	if !more {
		for key := range cur.Files {
			if !seen[key] && !l.keep(key) {
				delete(cur.Files, key)
				changed = true
			}
		}
	}
	if err := b.flush(); err != nil {
		return sources.ChangeSet{}, err
	}
	if len(recs) == 0 && !changed {
		return sources.ChangeSet{Cursor: cursorStr}, nil
	}
	if len(recs) > 0 {
		cur.Clock = b.version
	}
	return sources.ChangeSet{Records: recs, Cursor: cur.String(), More: more}, nil
}

// batcher collects the records of a read, keeping only the last revision of
// each entity, and hands them on in batches. Raw events are always kept.
//
// Every batch gets its own version, higher than the previous batch's, so that
// an entity revised by a later line of the same read (a tool call whose
// output follows, a run that completes) always replaces the revision emitted
// in an earlier batch.
type batcher struct {
	limit   int
	emit    func([]model.Record) error
	version uint64
	recs    []model.Record
	index   map[string]int
	total   int
}

func (b *batcher) add(r model.Record) {
	if b.index == nil {
		b.index = map[string]int{}
	}
	if r.Table != model.TableRawEvents {
		k := r.Table + "/" + r.Key
		if i, ok := b.index[k]; ok {
			b.recs[i] = r
			return
		}
		b.index[k] = len(b.recs)
	}
	b.recs = append(b.recs, r)
	b.total++
}

// full reports whether the read reached its record limit.
func (b *batcher) full() bool { return b.limit > 0 && b.total >= b.limit }

// ready reports whether a complete batch is pending.
func (b *batcher) ready() bool { return len(b.recs) >= max(b.limit, 1) }

func (b *batcher) flush() error {
	if len(b.recs) == 0 {
		return nil
	}
	recs := b.recs
	b.recs, b.index = nil, nil
	b.version++
	return b.emit(recs)
}

// maxLine bounds the memory used for one line; longer lines are skipped.
const maxLine = 64 << 20

// readFile reads t from fst's offset (or from the start if the rollout was
// replaced) and feeds every complete line to the normalizer. With bounded set
// it stops after the line at which the batcher reached its limit (in
// Changes, whose records are returned as one batch); otherwise it hands on
// complete batches as it goes.
func (s *Source) readFile(ctx context.Context, t rollout, fst *fileState, b *batcher, bounded bool) error {
	f, err := open(t)
	if err != nil {
		switch {
		case gone(err):
			return nil // deleted (or moved) while listing; found again on the next read
		case errors.Is(err, errTooLarge) || errors.Is(err, errCorrupt):
			// Too large to decompress, or corrupt: skipped until the file
			// changes (doctor reports it). Codex removes the plain rollout
			// only once its compressed copy is complete, and the plain one
			// is read while both exist. Other errors (no permission, I/O)
			// may be temporary and are returned, so the read is retried.
			fst.Rel, fst.Size, fst.MTime, fst.Skipped = t.rel, t.size, t.mod, true
			return nil
		}
		return fmt.Errorf("open %s: %w", t.rel, err)
	}
	defer f.Close()
	size := f.size
	fst.Skipped = false
	// Archiving moves the rollout without changing its content: the
	// conversation is emitted again so that its archived flag follows.
	moved := fst.Rel != "" && isArchived(fst.Rel) != t.archived
	if fst.Off > 0 {
		same, err := fst.verify(f, size)
		if err != nil {
			return fmt.Errorf("read %s: %w", t.rel, err)
		}
		if !same {
			*fst = fileState{Epoch: fst.Epoch + 1}
		}
	}
	fst.Rel = t.rel
	n := newNormalizer(s, t, fst, b)
	if moved && fst.Off > 0 {
		n.dirty = true
	}
	start := fst.Off
	r := bufio.NewReaderSize(io.NewSectionReader(f, start, size-start), 256<<10)
	off := start
	eof := start >= size
	for !eof {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, complete, skipped, err := readLine(r)
		if err != nil && err != io.EOF {
			return fmt.Errorf("read %s: %w", t.rel, err)
		}
		if len(line) == 0 && !complete && skipped == 0 {
			eof = true
			break
		}
		if !complete {
			// A trailing line without its newline is consumed only if it is
			// already a whole JSON value (Codex writes a line and its newline
			// together, so a valid prefix cannot be a partial line).
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 || !json.Valid(trimmed) {
				eof = true
				break
			}
		}
		length := int64(len(line)) + skipped
		if complete {
			length++ // newline
		}
		if off == 0 {
			head := line
			if skipped > 0 {
				// The line was too long to keep: read its prefix again.
				head = make([]byte, min(length, headMax))
				if _, err := f.ReadAt(head, 0); err != nil {
					return fmt.Errorf("read %s: %w", t.rel, err)
				}
			}
			fst.setHead(head, length)
		}
		if skipped > 0 {
			fst.Bad++
			if off == 0 && fst.Own == "" {
				fst.Own = ownSelf
			}
		} else {
			n.line(off, line)
		}
		off += length
		fst.Off = off
		if off >= size {
			eof = true
		}
		if bounded && b.full() {
			break
		}
		if !bounded && b.ready() {
			n.finish()
			if err := b.flush(); err != nil {
				return err
			}
		}
	}
	n.finish()
	if eof {
		// Record what was seen only once everything up to it was read, so
		// that an unchanged path, size and modification time later mean that
		// nothing is left to read.
		fst.Size, fst.MTime = f.disk, f.mod
	} else {
		fst.Size, fst.MTime = 0, 0
	}
	return fst.setTail(f)
}

// readLine returns the next line without its newline. complete is false at
// the end of input without a newline. Lines longer than maxLine are skipped:
// their length is returned in skipped and line is empty.
func readLine(r *bufio.Reader) (line []byte, complete bool, skipped int64, err error) {
	for {
		chunk, e := r.ReadSlice('\n')
		switch {
		case skipped > 0:
			skipped += int64(len(chunk))
		case len(line)+len(chunk) > maxLine:
			skipped = int64(len(line) + len(chunk))
			line = nil
		default:
			line = append(line, chunk...)
		}
		if e == nil {
			if skipped > 0 {
				return nil, true, skipped - 1, nil
			}
			return line[:len(line)-1], true, 0, nil
		}
		if e != bufio.ErrBufferFull {
			return line, false, skipped, e
		}
	}
}
