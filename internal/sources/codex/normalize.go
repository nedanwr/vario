package codex

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nedanwr/vario/internal/model"
)

// DefaultProvider is the provider recorded when a rollout does not name one
// (Codex's built-in provider is OpenAI).
const DefaultProvider = "openai"

// Usage sources identify the usage measurement in provider_turns: Codex's
// per-response usage records, or (in rollouts written before they existed)
// the token_count events that follow each response.
const (
	UsageSourceRecord = "codex.token_usage_record"
	UsageSourceCount  = "codex.token_count"
)

// line is the envelope of every rollout line.
type line struct {
	Timestamp lstr            `json:"timestamp"`
	Ordinal   lint            `json:"ordinal"`
	Type      lstr            `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// body is the part of a payload that is decoded for every line.
type body struct {
	Type     lstr `json:"type"`
	TurnID   lstr `json:"turn_id"`
	CallID   lstr `json:"call_id"`
	ThreadID lstr `json:"thread_id"`
	ID       lstr `json:"id"`
}

type sessionMeta struct {
	ID         lstr            `json:"id"`
	SessionID  lstr            `json:"session_id"`
	Timestamp  lstr            `json:"timestamp"`
	Cwd        lstr            `json:"cwd"`
	Originator lstr            `json:"originator"`
	CLIVersion lstr            `json:"cli_version"`
	Source     json.RawMessage `json:"source"`
	Provider   lstr            `json:"model_provider"`
	ForkedFrom lstr            `json:"forked_from_id"`
	Parent     lstr            `json:"parent_thread_id"`
	Nickname   lstr            `json:"agent_nickname"`
	Role       lstr            `json:"agent_role"`
	AgentPath  lstr            `json:"agent_path"`
	HistStart  lint            `json:"subagent_history_start_ordinal"`
	Git        lobj[struct {
		Branch lstr `json:"branch"`
	}] `json:"git"`
}

// threadSpawn is the source of a subagent thread.
type threadSpawn struct {
	Parent    lstr `json:"parent_thread_id"`
	Depth     lint `json:"depth"`
	Nickname  lstr `json:"agent_nickname"`
	Role      lstr `json:"agent_role"`
	AgentPath lstr `json:"agent_path"`
}

type tokenUsage struct {
	Input      lnum `json:"input_tokens"`
	Cached     lnum `json:"cached_input_tokens"`
	CacheWrite lnum `json:"cache_write_input_tokens"`
	Output     lnum `json:"output_tokens"`
	Reasoning  lnum `json:"reasoning_output_tokens"`
	Total      lnum `json:"total_tokens"`
}

const (
	maxTools = 256
)

// normalizer turns the lines of one rollout into records, updating the
// rollout's parse state as it goes.
type normalizer struct {
	s     *Source
	t     rollout
	fst   *fileState
	b     *batcher
	dirty bool
}

func newNormalizer(s *Source, t rollout, fst *fileState, b *batcher) *normalizer {
	return &normalizer{s: s, t: t, fst: fst, b: b}
}

func (n *normalizer) add(r model.Record) { n.b.add(r) }

func (n *normalizer) policyText(s string) string {
	out, _, _ := n.s.policy.Text(s)
	return out
}

func (n *normalizer) env() model.Envelope {
	return model.Envelope{SourceID: n.s.id, Version: n.b.version}
}

func (n *normalizer) scoped() model.Scoped {
	st := n.fst.T
	return model.Scoped{Envelope: n.env(), ConversationID: st.ID, ConversationCreatedAt: model.ParseTime(st.Created)}
}

func ptr[T any](v T) *T { return &v }

func later(a, b string) bool {
	return model.ParseTime(a).After(model.ParseTime(b).Time)
}

func first(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func boolToUint8(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

// unixTime converts Codex's Unix timestamps (seconds, or milliseconds) to RFC 3339.
func unixTime(v lint) string {
	if !v.ok || v.v <= 0 {
		return ""
	}
	t := time.Unix(v.v, 0)
	if v.v > 1e12 {
		t = time.UnixMilli(v.v)
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// localID returns an identifier for a line that has none of its own: the
// thread and the line's offset, which stay the same when the rollout is
// moved or compressed.
func (n *normalizer) localID(off int64) string {
	return n.fst.T.ID + "@" + strconv.FormatInt(off, 10)
}

// line processes one complete rollout line that starts at offset off.
func (n *normalizer) line(off int64, raw []byte) {
	// Rollouts run by T3 Code are collected from T3 Code (see harness.go).
	if n.fst.Own == HarnessT3Code {
		return
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return
	}
	var l line
	if raw[0] != '{' || json.Unmarshal(raw, &l) != nil {
		n.fst.Bad++
		if off == 0 && n.fst.Own == "" {
			n.fst.Own = ownSelf
		}
		return
	}
	var bd body
	if p := bytes.TrimSpace(l.Payload); len(p) > 0 && p[0] == '{' {
		_ = json.Unmarshal(p, &bd)
	}
	if n.fst.T == nil {
		n.fst.T = &threadState{ID: n.t.key}
	}
	st := n.fst.T
	var meta *sessionMeta
	if l.Type == "session_meta" {
		var m sessionMeta
		if json.Unmarshal(l.Payload, &m) == nil {
			meta = &m
		}
	}
	if n.fst.Own == "" {
		// The first line decides who runs the rollout (see harness.go).
		n.fst.Own = ownSelf
		if off == 0 && meta != nil {
			n.fst.Own = ownerOf(string(meta.Originator))
		}
	}
	if n.fst.Own == HarnessT3Code {
		return
	}
	ts := string(l.Timestamp)
	if ts != "" && !model.ParseTime(ts).IsZero() {
		n.fst.LastTS = ts
	} else {
		ts = ""
	}
	// The first line is the thread's session_meta; a fork or subagent
	// repeats its parent's after it (see inherited).
	if meta != nil && (off == 0 || meta.ID == "" || string(meta.ID) == st.ID) {
		n.sessionMeta(meta, ts)
	}
	if n.inherited(&l, meta) {
		// A forked or spawned thread starts with lines copied from its
		// parent; they are collected from the parent's rollout. Repeated
		// usage counts are remembered so that they are not counted here.
		if l.Type == "event_msg" && bd.Type == "token_count" {
			n.tokenCount(&l, off, ts, true)
		}
		return
	}
	n.add(n.rawEvent(off, raw, &l, &bd))
	if ts == "" {
		ts = n.fst.LastTS
	}
	if st.Created == "" {
		if ts == "" {
			return
		}
		st.Created = ts
	}
	if ts != "" && (st.Updated == "" || later(ts, st.Updated)) {
		st.Updated = ts
	}
	n.dirty = true

	switch l.Type {
	case "turn_context":
		n.turnContext(l.Payload, string(bd.TurnID))
	case "event_msg":
		n.event(&l, &bd, off, ts)
	case "response_item":
		n.responseItem(&l, &bd, off, ts)
	case "token_usage_record":
		n.usageRecord(&l, &bd, off, ts)
	case "compacted":
		n.compacted(&l, off, ts)
	}
}

// inherited reports whether the line was copied from the parent thread. A
// forked thread (including a subagent forked from its parent's context)
// starts with its parent's session_meta and history: the lines before the
// ordinal its own history starts at or, without one, the lines from before
// the fork (they keep their original timestamps). Threads that were not
// forked copy nothing; earlier Codex versions record a history start ordinal
// for them as well, which does not mark copied lines.
func (n *normalizer) inherited(l *line, meta *sessionMeta) bool {
	st := n.fst.T
	if meta != nil {
		return meta.ID != "" && string(meta.ID) != st.ID
	}
	if st.Fork == "" {
		return false
	}
	if st.HistStart != nil {
		return l.Ordinal.ok && l.Ordinal.v < *st.HistStart
	}
	if st.MetaTS != "" {
		ts := model.ParseTime(string(l.Timestamp))
		return !ts.IsZero() && ts.Before(model.ParseTime(st.MetaTS).Time)
	}
	return false
}

func (n *normalizer) sessionMeta(m *sessionMeta, ts string) {
	st := n.fst.T
	if m.ID != "" {
		st.ID = string(m.ID)
	}
	st.Originator = string(m.Originator)
	st.Version = string(m.CLIVersion)
	st.Provider = string(m.Provider)
	st.Fork = string(m.ForkedFrom)
	st.MetaTS = first(string(m.Timestamp), ts)
	if st.Created == "" && !model.ParseTime(st.MetaTS).IsZero() {
		st.Created = st.MetaTS
	}
	if m.HistStart.ok {
		st.HistStart = ptr(m.HistStart.v)
	}
	if g := m.Git.v; g != nil && g.Branch != "" && n.s.policy.Messages() {
		st.Branch = n.policyText(string(g.Branch))
	}
	if m.Cwd != "" {
		n.setProject(string(m.Cwd))
	}
	// source is a string (cli, vscode, exec, mcp) or {"subagent": ...},
	// whose value is a string (review, compact) or {"thread_spawn": {...}}.
	src := bytes.TrimSpace(m.Source)
	var s string
	if json.Unmarshal(src, &s) == nil {
		st.Client = s
		return
	}
	var sub struct {
		Subagent json.RawMessage `json:"subagent"`
	}
	if json.Unmarshal(src, &sub) != nil || len(sub.Subagent) == 0 {
		return
	}
	st.Client = "subagent"
	info := &subInfo{Parent: string(m.Parent), Nickname: string(m.Nickname), Role: string(m.Role)}
	if n.s.policy.Messages() {
		info.Path = n.policyText(string(m.AgentPath))
	}
	var kind string
	var spawn struct {
		ThreadSpawn *threadSpawn `json:"thread_spawn"`
	}
	switch {
	case json.Unmarshal(sub.Subagent, &kind) == nil:
		info.Kind = kind
	case json.Unmarshal(sub.Subagent, &spawn) == nil && spawn.ThreadSpawn != nil:
		ts := spawn.ThreadSpawn
		info.Kind = "thread_spawn"
		info.Parent = first(string(ts.Parent), info.Parent)
		info.Nickname = first(string(ts.Nickname), info.Nickname)
		info.Role = first(string(ts.Role), info.Role)
		if ts.Depth.ok {
			info.Depth = ptr(ts.Depth.v)
		}
		if n.s.policy.Messages() && info.Path == "" {
			info.Path = n.policyText(string(ts.AgentPath))
		}
	default:
		var obj map[string]json.RawMessage
		if json.Unmarshal(sub.Subagent, &obj) == nil {
			for k := range obj {
				info.Kind = k
			}
		}
	}
	info.Root = info.Parent
	if m.SessionID != "" && string(m.SessionID) != st.ID {
		info.Root = string(m.SessionID)
	}
	st.Sub = info
}

func (n *normalizer) setProject(cwd string) {
	st := n.fst.T
	if st.Project != "" {
		return
	}
	st.Project = ProjectID(cwd)
	n.add(n.project(st.Project, cwd))
}

// ProjectID derives a project identifier from a working directory without
// revealing it. It is the same identifier the Claude Code source derives, so
// both sources' work in a directory shares a project.
func ProjectID(cwd string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(cwd)))
	return hex.EncodeToString(sum[:8])
}

func (n *normalizer) project(id, cwd string) model.Record {
	pr := model.ProjectRow{Envelope: n.env(), ProjectID: id}
	if n.s.policy.Messages() {
		pr.Title = n.policyText(filepath.Base(filepath.Clean(cwd)))
		pr.WorkspaceRoot = n.policyText(cwd)
	}
	return model.Record{Table: model.TableProjects, Key: id, Row: &pr}
}

// policyName returns a policy setting that is a string, or the name of the
// setting when it is an object ({"granular": {...}} or {"type": "..."}).
func policyName(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	if t, ok := obj["type"]; ok && json.Unmarshal(t, &s) == nil {
		return s
	}
	if t, ok := obj["mode"]; ok && json.Unmarshal(t, &s) == nil {
		return s
	}
	if len(obj) == 1 {
		for k := range obj {
			return k
		}
	}
	return ""
}

type collaboration struct {
	Mode     lstr `json:"mode"`
	Settings lobj[struct {
		Model  lstr `json:"model"`
		Effort lstr `json:"reasoning_effort"`
	}] `json:"settings"`
}

type turnCtx struct {
	Cwd           lstr                `json:"cwd"`
	Model         lstr                `json:"model"`
	Effort        lstr                `json:"effort"`
	Approval      json.RawMessage     `json:"approval_policy"`
	Sandbox       json.RawMessage     `json:"sandbox_policy"`
	Permission    json.RawMessage     `json:"permission_profile"`
	Collaboration lobj[collaboration] `json:"collaboration_mode"`
}

// model is the model a turn context names explicitly: its own, or its
// collaboration mode's.
func (c *turnCtx) model() string {
	if s := c.Collaboration.v; s != nil && s.Settings.v != nil {
		return first(string(c.Model), string(s.Settings.v.Model))
	}
	return string(c.Model)
}

// contextModel returns the model in effect after a turn_context payload.
func (n *normalizer) contextModel(raw json.RawMessage) string {
	var c turnCtx
	if json.Unmarshal(raw, &c) == nil {
		if m := c.model(); m != "" {
			return m
		}
	}
	return n.fst.T.Model
}

func (n *normalizer) turnContext(raw json.RawMessage, turn string) {
	var c turnCtx
	if json.Unmarshal(raw, &c) != nil {
		return
	}
	n.settings(string(c.Model), string(c.Effort), "", c.Approval, first(policyName(c.Sandbox), policyName(c.Permission)), c.Collaboration.v)
	// An explicit model replaces the fallback its run started with, but only
	// for the run this context belongs to.
	if mdl := c.model(); mdl != "" {
		if r := n.fst.T.Run; r != nil && r.Model != mdl && (r.ID == turn || (turn == "" && r.Status == "running")) {
			r.Model = mdl
			n.add(n.run(r))
		}
	}
	if c.Cwd != "" {
		n.setProject(string(c.Cwd))
	}
}

func (n *normalizer) settings(mdl, effort, provider string, approval json.RawMessage, sandbox string, collab *collaboration) {
	st := n.fst.T
	if collab != nil {
		if collab.Mode != "" {
			st.Mode = string(collab.Mode)
		}
		if s := collab.Settings.v; s != nil {
			mdl, effort = first(mdl, string(s.Model)), first(effort, string(s.Effort))
		}
	}
	if mdl != "" {
		st.Model = mdl
		if r := st.Run; r != nil && r.Model == "" {
			r.Model = mdl
			n.add(n.run(r))
		}
	}
	if effort != "" {
		st.Effort = effort
	}
	if provider != "" {
		st.Provider = provider
	}
	if a := policyName(approval); a != "" {
		st.Approval = a
	}
	if sandbox != "" {
		st.Sandbox = sandbox
	}
}

// finish emits the thread's conversation if it changed since the last call.
func (n *normalizer) finish() {
	if !n.dirty {
		return
	}
	n.dirty = false
	if st := n.fst.T; st != nil && st.Created != "" && n.fst.Own != HarnessT3Code {
		n.b.add(n.conversation(st))
	}
}

func (n *normalizer) conversation(st *threadState) model.Record {
	c := model.ConversationRow{
		Envelope:        n.env(),
		ConversationID:  st.ID,
		ProjectID:       st.Project,
		Provider:        first(st.Provider, DefaultProvider),
		Model:           st.Model,
		RuntimeMode:     st.Approval,
		InteractionMode: st.Mode,
		CreationSource:  st.Originator,
		CreatedAt:       model.ParseTime(st.Created),
		UpdatedAt:       model.ParseTime(st.Updated),
	}
	attrs := map[string]any{}
	if st.Version != "" {
		attrs["codexVersion"] = st.Version
	}
	if st.Client != "" {
		attrs["source"] = st.Client
	}
	if st.Sandbox != "" {
		attrs["sandbox"] = st.Sandbox
	}
	if st.Effort != "" {
		attrs["reasoningEffort"] = st.Effort
	}
	if st.Fork != "" {
		attrs["forkedFromId"] = st.Fork
	}
	if n.t.archived {
		attrs["archived"] = true
	}
	if s := st.Sub; s != nil {
		c.ParentConversationID = s.Parent
		c.RootConversationID = s.Root
		c.Relationship = "subagent"
		if s.Kind != "" {
			attrs["subagentSource"] = s.Kind
		}
		if s.Nickname != "" {
			attrs["agentNickname"] = s.Nickname
		}
		if s.Role != "" {
			attrs["agentRole"] = s.Role
		}
		if s.Depth != nil {
			attrs["spawnDepth"] = *s.Depth
		}
	} else if st.Fork != "" {
		c.ParentConversationID = st.Fork
		c.RootConversationID = st.Fork
		c.Relationship = "fork"
	}
	if n.s.policy.Messages() {
		c.Branch = st.Branch
		if st.Sub != nil {
			c.Title = st.Sub.Path
		}
	}
	c.Attributes = n.attributes(attrs)
	return model.Record{Table: model.TableConversations, Key: st.ID, Row: &c}
}

// attributes serializes metadata that is safe in every mode (identifiers,
// versions, counts and flags).
func (n *normalizer) attributes(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	s, _, _ := n.s.policy.JSON(string(b))
	return s
}

// ---- runs -------------------------------------------------------------------

func (n *normalizer) run(r *runState) model.Record {
	row := model.RunRow{
		Scoped:        n.scoped(),
		RunID:         r.ID,
		Ordinal:       r.Ord,
		Provider:      first(n.fst.T.Provider, DefaultProvider),
		Model:         r.Model,
		Status:        r.Status,
		UserMessageID: r.UserMsg,
		RequestedAt:   model.ParseTime(first(r.Requested, r.Started)),
		StartedAt:     model.ParseTime(r.Started),
		CompletedAt:   model.ParseTime(r.Completed),
	}
	if r.Reason != "" {
		row.Attributes = n.attributes(map[string]any{"abortReason": r.Reason})
	}
	return model.Record{Table: model.TableRuns, Key: r.ID, Row: &row}
}

// startRun opens a run for the turn id (or, without one, the next turn).
func (n *normalizer) startRun(id, ts string) *runState {
	st := n.fst.T
	if st.Run != nil && id != "" && st.Run.ID == id {
		return st.Run
	}
	if r := st.Run; r != nil && r.Status == "running" {
		r.Status = "incomplete"
		n.add(n.run(r))
	}
	st.Runs++
	if id == "" {
		id = st.ID + "/turn-" + strconv.FormatInt(st.Runs, 10)
	}
	st.Run = &runState{ID: id, Ord: st.Runs, Requested: ts, Started: ts, Status: "running", Model: st.Model}
	return st.Run
}

// currentRun returns the run a line of turn id belongs to: the open run, or
// one started for it (rollouts of early Codex versions do not mark turns).
func (n *normalizer) currentRun(id, ts string) *runState {
	if r := n.fst.T.Run; r != nil && (id == "" || r.ID == id) {
		return r
	}
	r := n.startRun(id, ts)
	n.add(n.run(r))
	return r
}

func (n *normalizer) runID() string {
	if r := n.fst.T.Run; r != nil {
		return r.ID
	}
	return ""
}

func (n *normalizer) endRun(id, status, reason, ts string) {
	r := n.fst.T.Run
	if r == nil || (id != "" && r.ID != id) {
		return
	}
	r.Status, r.Completed, r.Reason = status, ts, reason
	n.add(n.run(r))
}

// ---- events -----------------------------------------------------------------

type eventMsg struct {
	Type        lstr            `json:"type"`
	TurnID      lstr            `json:"turn_id"`
	StartedAt   lint            `json:"started_at"`
	CompletedAt lint            `json:"completed_at"`
	Window      lnum            `json:"model_context_window"`
	Reason      lstr            `json:"reason"`
	Message     lstr            `json:"message"`
	Phase       lstr            `json:"phase"`
	Images      json.RawMessage `json:"images"`
	LocalImages json.RawMessage `json:"local_images"`
	Item        lobj[item]      `json:"item"`
	Settings    lobj[struct {
		Model    lstr                `json:"model"`
		Provider lstr                `json:"model_provider_id"`
		Effort   lstr                `json:"reasoning_effort"`
		Approval json.RawMessage     `json:"approval_policy"`
		Collab   lobj[collaboration] `json:"collaboration_mode"`
	}] `json:"thread_settings"`
}

// item is an item_completed event's item (the app-server thread item).
type item struct {
	Type    lstr            `json:"type"`
	ID      lstr            `json:"id"`
	Content json.RawMessage `json:"content"`
	Phase   lstr            `json:"phase"`
}

func (n *normalizer) event(l *line, bd *body, off int64, ts string) {
	var e eventMsg
	if json.Unmarshal(l.Payload, &e) != nil {
		return
	}
	st := n.fst.T
	switch e.Type {
	case "task_started":
		if e.Window.ok {
			st.Window = e.Window.ptr()
		}
		r := n.startRun(string(e.TurnID), first(unixTime(e.StartedAt), ts))
		n.add(n.run(r))
	case "task_complete":
		n.endRun(string(e.TurnID), "completed", "", first(unixTime(e.CompletedAt), ts))
	case "turn_aborted":
		n.endRun(string(e.TurnID), "interrupted", string(e.Reason), ts)
	case "thread_settings_applied":
		if s := e.Settings.v; s != nil {
			n.settings(string(s.Model), string(s.Effort), string(s.Provider), s.Approval, "", s.Collab.v)
		}
	case "user_message":
		images := countJSON(e.Images) + countJSON(e.LocalImages)
		n.message(n.localID(off), "user", "", string(e.TurnID), string(e.Message), images, ts)
	case "agent_message":
		n.message(n.localID(off), "assistant", string(e.Phase), string(e.TurnID), string(e.Message), 0, ts)
	case "item_completed":
		it := e.Item.v
		if it == nil || it.ID == "" {
			return
		}
		id := string(it.ID)
		if bd.TurnID != "" {
			id = string(bd.TurnID) + "/" + id
		}
		switch it.Type {
		case "UserMessage":
			text, images := itemText(it.Content)
			n.message(id, "user", "", string(bd.TurnID), text, images, ts)
		case "AgentMessage":
			text, _ := itemText(it.Content)
			n.message(id, "assistant", string(it.Phase), string(bd.TurnID), text, 0, ts)
		}
	case "token_count":
		n.tokenCount(l, off, ts, false)
	case "error":
		n.simpleEvent(n.localID(off), "error", "failed", true, string(e.Message), nil, ts)
	}
}

func countJSON(raw json.RawMessage) int {
	var v []json.RawMessage
	if json.Unmarshal(raw, &v) != nil {
		return 0
	}
	return len(v)
}

// itemText renders the content of a message item as text and counts its images.
func itemText(raw json.RawMessage) (string, int) {
	var parts []struct {
		Type lstr `json:"type"`
		Text lstr `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s, 0
		}
		return "", 0
	}
	var texts []string
	images := 0
	for _, p := range parts {
		switch strings.ToLower(string(p.Type)) {
		case "text", "input_text", "output_text":
			texts = append(texts, string(p.Text))
		case "image", "localimage", "local_image", "input_image":
			images++
		}
	}
	return strings.Join(texts, "\n"), images
}

func (n *normalizer) message(id, role, source, turn, text string, images int, ts string) {
	if text == "" && images == 0 {
		return
	}
	var r *runState
	if role == "user" {
		r = n.currentRun(turn, ts)
		if r.UserMsg == "" {
			r.UserMsg = id
			n.add(n.run(r))
		}
	} else {
		r = n.fst.T.Run
	}
	m := model.MessageRow{
		Scoped:         n.scoped(),
		MessageID:      id,
		Role:           role,
		CreationSource: source,
		TextChars:      uint64(utf8.RuneCountInString(text)),
		CreatedAt:      model.ParseTime(ts),
		UpdatedAt:      model.ParseTime(ts),
	}
	if r != nil {
		m.RunID = r.ID
	}
	if images > 0 {
		m.AttachmentCount = uint32(images)
		list := make([]map[string]string, images)
		for i := range list {
			list[i] = map[string]string{"type": "image"}
		}
		b, _ := json.Marshal(list)
		m.Attachments = string(b)
	}
	if n.s.policy.Messages() {
		var red int
		var trunc bool
		m.Text, red, trunc = n.s.policy.Text(text)
		m.Redactions, m.ContentIncluded, m.Truncated = uint32(red), 1, boolToUint8(trunc)
	}
	n.add(model.Record{Table: model.TableMessages, Key: m.MessageID, Row: &m})
}

// simpleEvent records an execution event that is complete when it is written.
func (n *normalizer) simpleEvent(id, typ, status string, isErr bool, output string, attrs map[string]any, ts string) {
	st := n.fst.T
	st.Events++
	e := model.ExecutionEventRow{
		Scoped:      n.scoped(),
		EventID:     id,
		RunID:       n.runID(),
		Ordinal:     st.Events,
		EventType:   typ,
		Status:      status,
		IsError:     boolToUint8(isErr),
		OutputBytes: uint64(len(output)),
		StartedAt:   model.ParseTime(ts),
		CompletedAt: model.ParseTime(ts),
		UpdatedAt:   model.ParseTime(ts),
		Attributes:  n.attributes(attrs),
	}
	if n.s.policy.Full() && output != "" {
		var red int
		var trunc bool
		e.Output, red, trunc = n.s.policy.Text(output)
		e.Redactions, e.Truncated, e.ContentIncluded = uint32(red), boolToUint8(trunc), 1
	}
	n.add(model.Record{Table: model.TableExecutionEvents, Key: e.EventID, Row: &e})
}

func (n *normalizer) compacted(l *line, off int64, ts string) {
	var c struct {
		Message lstr            `json:"message"`
		History json.RawMessage `json:"replacement_history"`
	}
	_ = json.Unmarshal(l.Payload, &c)
	attrs := map[string]any{}
	if k := countJSON(c.History); k > 0 {
		attrs["replacementItems"] = k
	}
	n.simpleEvent(n.localID(off), "context_compaction", "completed", false, string(c.Message), attrs, ts)
}

// ---- usage ------------------------------------------------------------------

// usageRecord records one API response's usage from a token_usage_record
// line, keyed by the response id.
func (n *normalizer) usageRecord(l *line, bd *body, off int64, ts string) {
	var r struct {
		ResponseID lstr             `json:"response_id"`
		TurnID     lstr             `json:"turn_id"`
		Usage      lobj[tokenUsage] `json:"usage"`
	}
	if json.Unmarshal(l.Payload, &r) != nil || r.Usage.v == nil {
		return
	}
	st := n.fst.T
	if bd.ThreadID != "" && string(bd.ThreadID) != st.ID {
		return // another thread's usage
	}
	st.Records = true
	id := string(r.ResponseID)
	if id == "" {
		id = n.localID(off)
	}
	run := n.runID()
	if r.TurnID != "" {
		run = string(r.TurnID)
	}
	n.providerTurn(id, run, UsageSourceRecord, r.Usage.v, ts)
}

// tokenCount records the usage reported by a token_count event, which Codex
// writes after each response (in rollouts without usage records, the only
// measurement). A repeated event (same cumulative total) is not counted
// again; inherited is set for events copied from the parent thread, which
// are only remembered.
func (n *normalizer) tokenCount(l *line, off int64, ts string, inherited bool) {
	var e struct {
		Info lobj[struct {
			Total  lobj[tokenUsage] `json:"total_token_usage"`
			Last   lobj[tokenUsage] `json:"last_token_usage"`
			Window lnum             `json:"model_context_window"`
		}] `json:"info"`
	}
	if json.Unmarshal(l.Payload, &e) != nil || e.Info.v == nil {
		return
	}
	st := n.fst.T
	info := e.Info.v
	if info.Window.ok {
		st.Window = info.Window.ptr()
	}
	var total *uint64
	if t := info.Total.v; t != nil && t.Total.ok {
		total = t.Total.ptr()
	}
	if total != nil && st.Total != nil && *total == *st.Total {
		return
	}
	if total != nil {
		st.Total = total
	}
	if inherited || st.Records || info.Last.v == nil {
		return
	}
	id := n.localID(off)
	if total != nil {
		id = st.ID + "/usage-" + strconv.FormatUint(*total, 10)
	}
	n.providerTurn(id, n.runID(), UsageSourceCount, info.Last.v, ts)
}

func (n *normalizer) providerTurn(id, run, source string, u *tokenUsage, ts string) {
	st := n.fst.T
	st.Turns++
	t := model.ProviderTurnRow{
		Scoped:           n.scoped(),
		ProviderTurnID:   id,
		ProviderThreadID: st.ID,
		RunID:            run,
		Ordinal:          st.Turns,
		Status:           "completed",
		Provider:         first(st.Provider, DefaultProvider),
		Model:            st.Model,
		Models:           []string{},
		StartedAt:        model.ParseTime(ts),
		CompletedAt:      model.ParseTime(ts),
		UsageSource:      source,
		UsageScope:       "main_agent",
		UsageStatus:      "complete",
		// OpenAI's input_tokens is the total input, of which cached (and
		// cache-written) tokens are subsets, and output_tokens includes
		// reasoning: Vario's convention.
		InputTokens:              u.Input.ptr(),
		CachedInputTokens:        u.Cached.ptr(),
		CacheCreationInputTokens: u.CacheWrite.ptr(),
		OutputTokens:             u.Output.ptr(),
		ReasoningTokens:          u.Reasoning.ptr(),
	}
	if u.Input.ok {
		rest := u.Input.v
		for _, sub := range []lnum{u.Cached, u.CacheWrite} {
			if sub.ok {
				rest -= min(rest, sub.v)
			}
		}
		t.UncachedInputTokens = &rest
	}
	if st.Sub != nil {
		t.UsageScope = "subagent"
	}
	if st.Model != "" {
		t.Models = []string{st.Model}
		t.ModelSource = "turn_context"
	}
	// The response's usage is also the context it occupied.
	if u.Input.ok && u.Output.ok {
		t.ContextUsedTokens = ptr(u.Input.v + u.Output.v)
		t.ContextInputTokens = u.Input.ptr()
		t.ContextCachedInputTokens = u.Cached.ptr()
		t.ContextOutputTokens = u.Output.ptr()
		t.ContextReasoningOutputTokens = u.Reasoning.ptr()
		t.ContextMaxTokens = st.Window
		t.ContextUpdatedAt = model.ParseTime(ts)
	}
	n.add(model.Record{Table: model.TableProviderTurns, Key: id, Row: &t})
}

// ---- response items (tool calls, reasoning) ---------------------------------

type responseItem struct {
	Type      lstr            `json:"type"`
	ID        lstr            `json:"id"`
	CallID    lstr            `json:"call_id"`
	Name      lstr            `json:"name"`
	Namespace lstr            `json:"namespace"`
	Arguments json.RawMessage `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	Status    lstr            `json:"status"`
	Action    json.RawMessage `json:"action"`
	Summary   json.RawMessage `json:"summary"`
	Content   json.RawMessage `json:"content"`
}

func (n *normalizer) responseItem(l *line, _ *body, off int64, ts string) {
	var it responseItem
	if json.Unmarshal(l.Payload, &it) != nil {
		return
	}
	switch it.Type {
	case "function_call":
		n.toolCall(string(it.CallID), toolName(string(it.Namespace), string(it.Name)), rawText(it.Arguments), ts)
	case "custom_tool_call":
		n.toolCall(string(it.CallID), toolName(string(it.Namespace), string(it.Name)), rawText(it.Input), ts)
	case "local_shell_call":
		n.toolCall(first(string(it.CallID), string(it.ID)), "local_shell", rawText(it.Action), ts)
	case "tool_search_call":
		n.toolCall(string(it.CallID), "tool_search", rawText(it.Arguments), ts)
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "local_shell_call_output":
		n.toolOutput(string(it.CallID), it.Output, ts)
	case "web_search_call":
		id := first(string(it.ID), n.localID(off))
		status := "completed"
		if s := string(it.Status); s != "" && s != "completed" {
			status = s
		}
		n.webSearch(id, rawText(it.Action), status, ts)
	case "reasoning":
		n.reasoning(first(string(it.ID), n.localID(off)), it.Summary, it.Content, ts)
	}
}

// rawText returns a JSON string's value, or other JSON as it is.
func rawText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	var s string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil {
		return s
	}
	if string(raw) == "null" {
		return ""
	}
	return string(raw)
}

// toolName names a tool call: MCP tools as mcp__<server>__<tool>, like
// other agents do, and other namespaced tools as <namespace>.<tool>.
func toolName(ns, name string) string {
	switch {
	case ns == "" || ns == "functions":
		return name
	case strings.HasPrefix(ns, "mcp__"):
		return ns + "__" + strings.TrimPrefix(name, "_")
	}
	return ns + "." + name
}

// eventType maps Codex tool names onto Vario's execution event types.
func eventType(tool string) string {
	switch tool {
	case "exec_command", "write_stdin", "shell", "shell_command", "local_shell", "container.exec", "unified_exec":
		return "command_execution"
	case "apply_patch", "edit", "write_file":
		return "file_change"
	case "web_search", "web.run", "web.search":
		return "web_search"
	}
	return "dynamic_tool"
}

var patchFile = regexp.MustCompile(`(?m)^\*\*\* (?:Update|Add|Delete) File: (.+)$`)

func (n *normalizer) toolCall(id, name, input, ts string) {
	if id == "" {
		return
	}
	st := n.fst.T
	tool := &toolState{Name: name, Type: eventType(name), Run: n.runID(), Started: ts, InBytes: uint64(len(input))}
	if prev := st.Tools[id]; prev != nil {
		tool.Ord = prev.Ord
	} else {
		st.Events++
		tool.Ord = st.Events
	}
	if tool.Type == "file_change" && n.s.policy.Messages() {
		if m := patchFile.FindStringSubmatch(input); m != nil {
			tool.FileName = n.policyText(strings.TrimSpace(m[1]))
		}
	}
	if n.s.policy.Full() {
		var red int
		var trunc bool
		tool.Input, red, trunc = n.s.policy.Text(input)
		tool.Redact, tool.Truncated = uint32(red), trunc
	}
	if st.Tools == nil {
		st.Tools = map[string]*toolState{}
	}
	if st.Tools[id] == nil {
		st.Order = append(st.Order, id)
	}
	st.Tools[id] = tool
	for len(st.Order) > maxTools {
		delete(st.Tools, st.Order[0])
		st.Order = st.Order[1:]
	}
	n.add(n.toolEvent(id, tool, nil))
}

// toolOutcome is a tool call's output.
type toolOutcome struct {
	ts       string
	status   string
	isError  bool
	output   string
	exitCode *int64
}

var exitCodeRe = regexp.MustCompile(`(?:"exit_code"\s*:\s*|Process exited with code |Exit code: )(-?\d+)`)

func (n *normalizer) toolOutput(id string, raw json.RawMessage, ts string) {
	st := n.fst.T
	tool := st.Tools[id]
	if tool == nil {
		// The call was not seen (it was copied from the parent thread, or
		// evicted); keep whatever was recorded for it.
		return
	}
	delete(st.Tools, id)
	for i, x := range st.Order {
		if x == id {
			st.Order = append(st.Order[:i], st.Order[i+1:]...)
			break
		}
	}
	out := &toolOutcome{ts: ts, status: "completed"}
	// The output is a string, a list of content items, or (in earlier
	// versions) {"content": ..., "success": ...}.
	raw = bytes.TrimSpace(raw)
	var obj struct {
		Content json.RawMessage `json:"content"`
		Success *bool           `json:"success"`
	}
	switch {
	case len(raw) > 0 && raw[0] == '[':
		out.output, _ = itemText(raw)
	case len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, &obj) == nil && (obj.Content != nil || obj.Success != nil):
		out.output = rawText(obj.Content)
		if obj.Success != nil && !*obj.Success {
			out.isError = true
		}
	default:
		out.output = rawText(raw)
	}
	if tool.Type == "command_execution" {
		if m := exitCodeRe.FindStringSubmatch(out.output); m != nil {
			if v, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				out.exitCode = &v
				if v != 0 {
					out.isError = true
				}
			}
		}
	}
	if out.isError {
		out.status = "failed"
	}
	n.add(n.toolEvent(id, tool, out))
}

func (n *normalizer) toolEvent(id string, t *toolState, out *toolOutcome) model.Record {
	e := model.ExecutionEventRow{
		Scoped:     n.scoped(),
		EventID:    id,
		RunID:      t.Run,
		Ordinal:    t.Ord,
		EventType:  t.Type,
		Status:     "running",
		ToolName:   t.Name,
		InputBytes: t.InBytes,
		FileName:   t.FileName,
		StartedAt:  model.ParseTime(t.Started),
		UpdatedAt:  model.ParseTime(t.Started),
	}
	if n.s.policy.Full() {
		e.Input, e.ContentIncluded = t.Input, 1
		e.Redactions, e.Truncated = t.Redact, boolToUint8(t.Truncated)
	}
	if out != nil {
		e.Status = out.status
		e.IsError = boolToUint8(out.isError)
		e.ExitCode = out.exitCode
		e.OutputBytes = uint64(len(out.output))
		e.CompletedAt = model.ParseTime(out.ts)
		e.UpdatedAt = model.ParseTime(first(out.ts, t.Started))
		if !e.StartedAt.IsZero() && !e.CompletedAt.IsZero() && !e.CompletedAt.Before(e.StartedAt.Time) {
			e.DurationMs = ptr(e.CompletedAt.Sub(e.StartedAt.Time).Milliseconds())
		}
		if n.s.policy.Full() {
			o, red, trunc := n.s.policy.Text(out.output)
			e.Output = o
			e.Redactions += uint32(red)
			e.Truncated = boolToUint8(e.Truncated == 1 || trunc)
		}
	}
	return model.Record{Table: model.TableExecutionEvents, Key: id, Row: &e}
}

func (n *normalizer) webSearch(id, action, status, ts string) {
	st := n.fst.T
	st.Events++
	e := model.ExecutionEventRow{
		Scoped:      n.scoped(),
		EventID:     id,
		RunID:       n.runID(),
		Ordinal:     st.Events,
		EventType:   "web_search",
		Status:      status,
		ToolName:    "web_search",
		InputBytes:  uint64(len(action)),
		StartedAt:   model.ParseTime(ts),
		CompletedAt: model.ParseTime(ts),
		UpdatedAt:   model.ParseTime(ts),
	}
	if n.s.policy.Full() {
		var red int
		var trunc bool
		e.Input, red, trunc = n.s.policy.Text(action)
		e.Redactions, e.Truncated, e.ContentIncluded = uint32(red), boolToUint8(trunc), 1
	}
	n.add(model.Record{Table: model.TableExecutionEvents, Key: id, Row: &e})
}

func (n *normalizer) reasoning(id string, summary, content json.RawMessage, ts string) {
	var parts []string
	for _, raw := range []json.RawMessage{summary, content} {
		var items []struct {
			Text lstr `json:"text"`
		}
		if json.Unmarshal(raw, &items) == nil {
			for _, it := range items {
				if it.Text != "" {
					parts = append(parts, string(it.Text))
				}
			}
		}
	}
	text := strings.Join(parts, "\n")
	n.simpleEvent(id, "reasoning", "completed", false, text, nil, ts)
}

// ---- raw events -------------------------------------------------------------

// rawEvent records the line itself. Its payload is only kept in full mode;
// the metadata holds identifiers and versions only.
func (n *normalizer) rawEvent(off int64, raw []byte, l *line, bd *body) model.Record {
	st := n.fst.T
	ts := model.ParseTime(first(string(l.Timestamp), n.fst.LastTS))
	ev := model.RawEventRow{
		Envelope:      n.env(),
		EventID:       n.localID(off),
		AggregateKind: "thread",
		StreamID:      st.ID,
		EventType:     string(l.Type),
		OccurredAt:    ts,
	}
	if !ts.IsZero() {
		ev.Sequence = ts.UnixMilli()
	}
	if st.Sub != nil {
		ev.AggregateKind = "subagent"
	}
	if bd.Type != "" {
		ev.EventType += "." + string(bd.Type)
	}
	meta := map[string]any{}
	set := func(k string, v lstr) {
		if v != "" {
			meta[k] = string(v)
		}
	}
	if l.Ordinal.ok {
		meta["ordinal"] = l.Ordinal.v
	}
	set("turnId", bd.TurnID)
	set("callId", bd.CallID)
	if l.Type == "session_meta" {
		meta["originator"] = st.Originator
		if st.Version != "" {
			meta["cliVersion"] = st.Version
		}
	}
	if l.Type == "turn_context" {
		if m := n.contextModel(l.Payload); m != "" {
			meta["model"] = m
		}
	}
	ev.Metadata = n.attributes(meta)
	// The session_meta line carries account identifiers and the full system
	// prompt; it is never copied.
	if n.s.policy.Full() && l.Type != "session_meta" {
		var dropped bool
		ev.Payload, _, dropped = n.s.policy.JSON(string(raw))
		ev.PayloadIncluded = boolToUint8(!dropped && ev.Payload != "")
	}
	return model.Record{Table: model.TableRawEvents, Key: strconv.FormatInt(ev.Sequence, 10) + "/" + ev.EventID, Row: &ev}
}
