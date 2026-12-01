# Codex

Vario collects Codex activity from the session rollouts that Codex keeps on your machine. The Codex CLI, the IDE extension and the Codex desktop app all write them. Only these local files are read. Vario has no access to your OpenAI account, ChatGPT plan, rate limits, billing or usage on other machines.

## Where the data comes from

Codex appends one JSON object per line to a rollout per thread:

```text
<codex home>/sessions/YYYY/MM/DD/rollout-<timestamp>-<thread id>.jsonl
<codex home>/archived_sessions/rollout-<timestamp>-<thread id>.jsonl
```

`<codex home>` is `$CODEX_HOME` if set, otherwise `~/.codex` (`%USERPROFILE%\.codex` on Windows). Codex later compresses older rollouts in place (`.jsonl.zst`). Archiving a thread moves its rollout to `archived_sessions`. Plain and compressed rollouts are read in both places. Subagents (threads Codex spawns) have their own rollouts next to their parent's.

Discovery (`vario sources`, `vario init`) checks `$CODEX_HOME`, then `~/.codex`. Override it with a path to the home directory or its `sessions` directory:

```bash
vario sources add codex --path ~/work/.codex
vario config set sources.codex.path /data/codex
vario init --non-interactive --update --codex-path ~/.codex
```

`init` stores the resolved path, so the background service (which does not inherit `CODEX_HOME`) reads the same directory.

Files are opened read-only and never locked. On Windows they are opened with full sharing, so Codex can keep writing, renaming and deleting them.

## Enabling it

- New setups: `vario init` lists Codex when it is installed and offers to enable it. A non-interactive first `init` enables a detected installation (`--no-codex` to skip).
- Existing setups: `vario sources add codex`. Nothing else changes: the same ClickHouse database and schema are used, and the other sources are unaffected. Restart the collector (`vario service restart`) to pick it up.
- `vario backfill --source codex` imports every existing rollout, including archived and compressed ones. `vario run` (or the service) then collects all enabled sources together. A collector that finds no cursor for a source backfills it automatically.

`vario status` and `vario sources list` show each source's progress separately (for Codex: rollouts and bytes read, and lines skipped as unreadable). `vario doctor` checks the directory and reads every rollout once to report unreadable files and malformed lines (never their content).

## Historical and incremental collection

The cursor records, per thread, the byte offset read so far (always at a line boundary, counted in the decompressed content for a compressed rollout). It also keeps hashes of the first line and of the bytes before the offset, and the small parse state needed to continue mid-file (the open turn and unanswered tool calls). In normal operation only appended bytes are read: an unchanged rollout costs a directory listing entry.

- **Moved and compressed rollouts** are recognized by their thread id. A rollout that was archived or compressed is opened once to check that its content is unchanged, and nothing is sent again. While a rollout and its compressed copy both exist, only the plain one is read.
- **Partial lines**: a trailing line without its newline is left for the next read (unless it is already a complete JSON value).
- **Malformed lines** are skipped and counted; lines over 64 MiB are skipped. A compressed rollout that cannot be decompressed (corrupt, or over 1 GiB decompressed) is skipped until it changes, and `vario doctor` reports it.
- **Replaced, rewritten or truncated rollouts** (different first line, different bytes before the offset, or shorter than the offset) are read again from the start. Rows are keyed by Codex's own ids where it has them, so unchanged rows are not sent again.
- **Deleted rollouts** are dropped from the cursor; rows already delivered stay in ClickHouse.
- Repeated backfills are idempotent; `--force` re-sends everything without changing results.

## What is collected

| Table | Codex data |
| --- | --- |
| `sources` | `source_kind = 'codex'`, host name, Codex home directory, mode. `source_id` is `codex:<hash of machine id and directory>`. |
| `projects` | One per working directory. `project_id` is a hash of the path, the same as Claude Code's for the same directory. Title and path only in `messages`+ modes. |
| `conversations` | One per thread (`conversation_id` = thread id), subagents included. Provider (`model_provider`, `openai` by default), model, approval policy (`runtime_mode`), collaboration mode (`interaction_mode`), the client that started it (`creation_source`: `codex-tui`, `codex_exec`, `Codex Desktop`, ...), Codex version, client kind, sandbox and reasoning effort (attributes). Git branch in `messages`+ modes. |
| `runs` | One per turn (`run_id` = Codex's turn id), with status `running`, `completed`, `interrupted` or `incomplete`. |
| `messages` | User prompts and assistant messages. Assistant commentary and final answers are distinguished by `creation_source` (`commentary`, `final_answer`). Text only in `messages`+ modes; length always. |
| `execution_events` | Tool calls with their output (`event_id` = call id; `exec_command`/`shell`/`write_stdin` → `command_execution` with the exit code when Codex reports one, `apply_patch` → `file_change`, web searches → `web_search`, everything else including MCP tools (`mcp__<server>__<tool>`) and subagent tools → `dynamic_tool`), reasoning summaries (`reasoning`), errors (`error`) and context compactions (`context_compaction`). Status, error flag, timings, input/output sizes always; inputs, outputs and reasoning summaries only in `full` mode; patched file names in `messages`+ modes. |
| `provider_turns` | One per API response, with token usage (see below). |
| `raw_events` | Every rollout line, with type, ids, timestamp and allow-listed metadata (ordinal, turn and call ids, versions). The line itself (`payload`) only in `full` mode. |

Codex's thread titles (kept in `session_index.jsonl`) are not collected.

### Token accounting

Current Codex versions write a `token_usage_record` line for every API response, with the response id and its usage. Each one becomes a provider turn (`provider_turn_id` = the response id, `usage_source = 'codex.token_usage_record'`). Codex also writes a `token_count` event after each response, which repeats the same usage. It is not counted again.

Rollouts written before usage records existed only have the `token_count` events. Each event that advances the thread's cumulative total becomes a provider turn with the event's `last_token_usage` (`provider_turn_id` = `<thread id>/usage-<cumulative total>`, `usage_source = 'codex.token_count'`). Events that repeat the previous total (Codex writes them again when only the rate limits changed) and events without usage are skipped. Either way a response is counted once, however many reads it is collected over.

OpenAI reports `input_tokens` including cached tokens, and `output_tokens` including reasoning, which is Vario's convention:

| Vario column | From Codex's usage |
| --- | --- |
| `input_tokens` | `input_tokens` |
| `cached_input_tokens` | `cached_input_tokens` |
| `cache_creation_input_tokens` | `cache_write_input_tokens`, when reported |
| `uncached_input_tokens` | `input_tokens − cached_input_tokens − cache_write_input_tokens` |
| `output_tokens` | `output_tokens` (includes reasoning) |
| `reasoning_tokens` | `reasoning_output_tokens` (a subset of output) |

`provider` is the thread's model provider and `model` the model of the turn's context (`model_source = 'turn_context'`). Each response's usage is also the context it occupied: `context_used_tokens` is its input plus output, and `context_max_tokens` is the model's context window when Codex reports one.

### Subagents and forks

Each subagent rollout is its own conversation with `relationship = 'subagent'`, `parent_conversation_id` set to the thread that spawned it and `root_conversation_id` set to the session's root thread. The agent's nickname, role and spawn depth are in `attributes`, and in `messages`+ modes its task path is the title. Its responses are provider turns with `usage_scope = 'subagent'`; a thread's own are `main_agent`. Codex records each API call once, in the rollout of the thread that made it, so summing all provider turns of this source counts each call once.

A forked thread (and a subagent forked from its parent's context) starts with a copy of its parent's history, after its own `session_meta` and a copy of the parent's. The copied lines are collected from the parent's rollout only: in the fork, lines before the ordinal where its own history starts (`subagent_history_start_ordinal`) are skipped, or, without one, lines timestamped before the fork. A fork that is not a subagent has `relationship = 'fork'` and the original thread as its parent.

## Threads run by T3 Code

T3 Code runs Codex through `codex app-server`, so every Codex thread in T3 Code is also a Codex rollout on disk. Vario collects T3 Code from its own database, so collecting those rollouts here as well would count the same work twice. Unlike Claude threads (see [Claude Code](claude-code.md#sessions-run-by-t3-code)), T3 Code's database records the token usage of everything it runs through Codex: its threads, the subagents Codex spawns inside them (child threads with their own provider turns) and the tasks it delegates to Codex. This was checked response by response against the rollouts. So these rollouts are not collected here at all:

| Work | Collected from |
| --- | --- |
| Codex threads of the CLI, IDE extension, desktop app and `codex exec` | Codex, in full |
| T3 Code threads run by Codex, their subagents and delegated tasks: conversation, runs, messages, tool calls, usage | T3 Code |

**How threads are recognized.** Codex records the client that started a thread as the `originator` in the rollout's first line (`session_meta`). T3 Code identifies itself as `T3 Code` (`t3code_desktop` in earlier builds). A subagent's rollout carries the originator of the thread that spawned it. The originator comes from the client's connection to the app server, not from the environment. So a `codex` that a T3 Code thread starts from a shell command records its own originator (`codex_exec`, `codex-tui`) and is collected here.

**This does not depend on configuration.** Threads run by T3 Code are attributed to T3 Code even when the T3 Code source is disabled. Neither source can retract rows it has delivered, so switching the attribution with the configuration would count the same work twice. `vario doctor` reports how many threads were run by T3 Code and warns when T3 Code is not collected (`vario sources add t3code`).

## Distinguishing sources in queries and Grafana

All sources share the same tables and views. Filter or group by source:

```sql
SELECT day, splitByChar(':', source_id)[1] AS source, model, sum(output_tokens) AS output
FROM vario.token_usage_daily GROUP BY ALL ORDER BY day DESC;

SELECT * FROM vario.provider_turns_latest WHERE source_id LIKE 'codex:%';
```

## Privacy

The collection modes apply as for every source (see [Privacy and security](privacy.md)). In `metrics` mode no prompt, reply, reasoning summary, tool input or output, branch, path, file name or agent task path from the rollouts leaves the machine. That includes raw events (which carry allow-listed metadata only) and attributes (ids, versions, counts and flags only). As for every source, the `sources` row still exports the host name and the Codex home directory in every mode, so installations can be told apart. Redaction and `max_field_bytes` apply to every text field, and to raw payloads in `full` mode. The `session_meta` line (account ids and the full system prompt) is never copied, in any mode. Codex's encrypted reasoning content is never decrypted; only the reasoning summaries Codex writes in plain text are collected, in `full` mode. A change of privacy settings re-reads all rollouts under the new settings.

Text that is collected is also kept, already redacted, in the local cursor while needed (in `full` mode, the input of a tool call awaiting its output).

## Known limitations

- Only what Codex writes locally is available: no ChatGPT plan quotas, rate limits, billing or account-wide usage, and no usage for Codex cloud tasks or sessions on other machines.
- Thread titles are not collected.
- A thread started by T3 Code and later resumed in the Codex CLI (`codex resume`) is attributed to T3 Code as a whole, so the turns added in the CLI are not collected. A CLI thread later resumed in T3 Code would be collected from both sources. Codex does not record which client wrote each turn.
- Rollouts written before Codex recorded usage per response are measured from `token_count` events, which have no response id. Provider turns of the same response therefore have different ids in rollouts of the two formats. This only matters if Codex rewrote an earlier rollout in the newer format.
- Rows of a rewritten rollout that no longer exist in it stay in ClickHouse.
- Projects carry no creation time (Codex has no project record).
- A compressed rollout is decompressed in memory when it is read, which needs memory up to its decompressed size (at most 1 GiB; larger ones are skipped).
- If a future T3 Code version stopped recording the usage of what it runs through Codex, that work would not be collected until Vario is updated.
