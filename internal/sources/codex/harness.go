package codex

import "strings"

// Threads run by T3 Code.
//
// T3 Code runs Codex through `codex app-server`, so every Codex thread in T3
// Code is also an ordinary rollout on disk. Vario collects T3 Code from its
// own database, which records each thread's conversation, tool calls and
// token usage, including the subagents Codex starts within a thread (child
// threads with their own provider turns) and the tasks T3 Code delegates to
// Codex (whose usage there matches the rollouts' usage records exactly).
//
// So that every API call is counted once, rollouts written for T3 Code are
// not collected here at all: no conversations, runs, messages, execution
// events, provider turns or raw events. This does not depend on whether a T3
// Code source is configured: neither source can retract rows it has
// delivered, so switching attribution with the configuration would count the
// same work twice. Doctor warns when such threads exist and T3 Code is not
// collected.
//
// A rollout is T3 Code's when its session_meta (the first line) names T3
// Code as the originator: Codex records the client that started the thread
// there ("T3 Code", "t3code_desktop" in earlier builds). The originator comes
// from the client's app-server handshake, not from the environment, so a
// `codex` that a T3 Code thread runs from a shell command records its own
// originator (codex_exec, codex-tui) and is collected here. A subagent's
// rollout records the originator of the thread that spawned it.
const (
	// HarnessT3Code identifies threads run by T3 Code.
	HarnessT3Code = "t3code"
	// ownSelf marks rollouts of Codex's own clients (any other originator).
	ownSelf = "-"
)

// ownerOf attributes a rollout with the given originator.
func ownerOf(originator string) string {
	if t3Originator(originator) {
		return HarnessT3Code
	}
	return ownSelf
}

// t3Originator reports whether originator is one T3 Code identifies itself
// with: "T3 Code" and "t3code_desktop" so far, compared without case,
// spaces, dashes or underscores.
func t3Originator(originator string) bool {
	norm := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-', '_':
			return -1
		}
		return r
	}, strings.ToLower(originator))
	return strings.HasPrefix(norm, "t3code")
}
