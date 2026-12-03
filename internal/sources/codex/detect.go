package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/nedanwr/vario/internal/sources"
)

// Detect inspects candidate Codex home directories without modifying them.
func Detect(ctx context.Context, paths []string) []sources.Detection {
	var out []sources.Detection
	for _, p := range paths {
		out = append(out, detectOne(ctx, p))
	}
	return out
}

func detectOne(_ context.Context, path string) sources.Detection {
	root := ResolveRoot(path)
	d := sources.Detection{Kind: Kind, Path: root}
	st, err := os.Stat(root)
	if err != nil {
		d.Detail = "not found"
		if !errors.Is(err, os.ErrNotExist) {
			d.Detail = err.Error()
		}
		return d
	}
	d.Exists = true
	if !st.IsDir() {
		d.Detail = "not a directory (expected Codex's home directory)"
		return d
	}
	l, err := scanRollouts(root)
	if err != nil {
		d.Detail = "cannot read: " + err.Error()
		return d
	}
	d.Compatible = true
	d.Detail = "compatible"
	var active, archived, compressed int
	var size, newest int64
	var newestFile rollout
	for _, f := range l.files {
		if f.archived {
			archived++
		} else {
			active++
		}
		if f.zst {
			compressed++
		}
		size += f.size
		if f.mod > newest {
			newest, newestFile = f.mod, f
		}
	}
	if len(l.files) == 0 {
		d.Detail = "compatible (no sessions yet)"
	}
	d.Facts = append(d.Facts,
		sources.Fact{Name: "sessions", Value: strconv.Itoa(active)},
		sources.Fact{Name: "archived sessions", Value: strconv.Itoa(archived)},
		sources.Fact{Name: "compressed", Value: strconv.Itoa(compressed)},
		sources.Fact{Name: "size on disk", Value: humanBytes(size)},
	)
	if newest > 0 {
		d.Facts = append(d.Facts, sources.Fact{Name: "last activity", Value: time.Unix(0, newest).UTC().Format(time.RFC3339)})
		if m := headMeta(newestFile); m != nil && m.CLIVersion != "" {
			d.Facts = append(d.Facts, sources.Fact{Name: "codex version", Value: string(m.CLIVersion)})
		}
	}
	d.Facts = append(d.Facts, sources.Fact{Name: "source id", Value: SourceID(root)})
	return d
}

// headMeta returns the session_meta that starts a rollout, or nil.
func headMeta(t rollout) *sessionMeta {
	f, err := openShared(t.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var r io.Reader = f
	if t.zst {
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxDecompressed))
		if err != nil {
			return nil
		}
		defer dec.Close()
		r = dec
	}
	head, _, skipped, err := readLine(bufio.NewReaderSize(r, 64<<10))
	if (err != nil && err != io.EOF) || skipped > 0 {
		return nil
	}
	var l line
	var m sessionMeta
	if json.Unmarshal(head, &l) != nil || l.Type != "session_meta" || json.Unmarshal(l.Payload, &m) != nil {
		return nil
	}
	return &m
}

// Report is the result of a full read-only check of the rollouts.
type Report struct {
	Root       string
	Files      int
	Compressed int
	Lines      int64
	Bad        int64
	BadFiles   []string
	Unreadable []string
	Versions   []string
	// Recognized counts lines of the record types the collector maps.
	Recognized int64
	// T3Threads and T3Subagents count the rollouts of threads and subagents
	// run by T3 Code, which are collected from T3 Code (see harness.go).
	T3Threads, T3Subagents int
}

// Inspect reads every rollout once (read-only) and reports unreadable
// files and lines that cannot be parsed. Paths in the report are relative
// to the root; no rollout content is included.
func Inspect(ctx context.Context, path string) (Report, error) {
	root := ResolveRoot(path)
	r := Report{Root: root}
	l, err := scanRollouts(root)
	if err != nil {
		return r, err
	}
	r.Unreadable = append(r.Unreadable, l.unreadable...)
	versions := map[string]bool{}
	for _, t := range l.files {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		r.Files++
		if t.zst {
			r.Compressed++
		}
		f, err := open(t)
		if err != nil {
			if !gone(err) {
				r.Unreadable = append(r.Unreadable, t.rel+": "+err.Error())
			}
			continue
		}
		br := bufio.NewReaderSize(io.NewSectionReader(f, 0, f.size), 256<<10)
		bad := int64(0)
		firstLine := true
		for {
			line, complete, skipped, err := readLine(br)
			if err != nil && err != io.EOF {
				r.Unreadable = append(r.Unreadable, fmt.Sprintf("%s: %v", t.rel, err))
				break
			}
			if len(line) == 0 && !complete && skipped == 0 {
				break
			}
			line = bytes.TrimSpace(line)
			if skipped > 0 {
				bad++
				firstLine = false
				continue
			}
			if len(line) == 0 {
				continue
			}
			r.Lines++
			var ln struct {
				Type    lstr `json:"type"`
				Payload struct {
					Originator lstr            `json:"originator"`
					CLIVersion lstr            `json:"cli_version"`
					Source     json.RawMessage `json:"source"`
				} `json:"payload"`
			}
			if line[0] != '{' || json.Unmarshal(line, &ln) != nil {
				if complete {
					bad++
				}
				firstLine = false
				continue
			}
			if ln.Type == "session_meta" && firstLine {
				if t3Originator(string(ln.Payload.Originator)) {
					if bytes.Contains(ln.Payload.Source, []byte(`"subagent"`)) {
						r.T3Subagents++
					} else {
						r.T3Threads++
					}
				}
			}
			if ln.Type == "session_meta" && ln.Payload.CLIVersion != "" {
				versions[string(ln.Payload.CLIVersion)] = true
			}
			switch ln.Type {
			case "session_meta", "turn_context", "event_msg", "response_item", "token_usage_record", "compacted":
				r.Recognized++
			}
			firstLine = false
		}
		f.Close()
		if bad > 0 {
			r.Bad += bad
			r.BadFiles = append(r.BadFiles, t.rel)
		}
	}
	for v := range versions {
		r.Versions = append(r.Versions, v)
	}
	sort.Slice(r.Versions, func(i, j int) bool { return versionLess(r.Versions[i], r.Versions[j]) })
	return r, nil
}

// versionLess orders dotted version numbers numerically (0.9 < 0.10).
func versionLess(a, b string) bool {
	pa, pb := splitVersion(a), splitVersion(b)
	for i := 0; i < len(pa) && i < len(pb); i++ {
		if pa[i] != pb[i] {
			na, ea := strconv.Atoi(pa[i])
			nb, eb := strconv.Atoi(pb[i])
			if ea == nil && eb == nil {
				return na < nb
			}
			return pa[i] < pb[i]
		}
	}
	return len(pa) < len(pb)
}

func splitVersion(v string) []string {
	var out []string
	cur := ""
	for _, r := range v {
		if r == '.' || r == '-' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	return append(out, cur)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
