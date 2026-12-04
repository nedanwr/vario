# Changelog

Notable changes to Vario are listed here. Versions follow [Semantic Versioning](https://semver.org); before 1.0, and especially between beta releases, minor versions and prereleases may contain incompatible changes, which are always called out in this file.

## [Unreleased]

### Added

- **`vario update`** updates Vario to the newest release on the installed version's channel (stable for a stable release, beta otherwise) and restarts the background service if it runs the updated executable. Like the installers, it verifies the download against the release's SHA-256 checksums and checks that the new binary runs and reports the expected version before replacing anything. `--check` only reports whether an update is available, `--version` picks a release, and downgrades are refused. See [Upgrading](docs/operations.md#upgrading).

### Fixed

- **Large backlogs no longer stall on a slow link.** Inserts were limited only by row count (`clickhouse.max_insert_rows`), so a backlog of large rows, such as the raw events of a Codex or Claude Code history, could be sent as one insert of tens of MiB that never finished within `clickhouse.timeout` and was retried indefinitely. Inserts are now also limited to 8 MB uncompressed by the new setting `clickhouse.max_insert_mb`; a single larger row is still sent on its own. Rows queued before upgrading are grouped under the new limit too. Nothing is lost or counted twice: a retry after a timed-out insert may store rows a second time, which the `*_latest` views count once, as before.

## [0.1.0-beta.4]

Adds Codex as a third source. No schema migration or configuration change is needed: an existing installation keeps collecting as before, and Codex is collected only once you enable it (`vario sources add codex`; `vario doctor` mentions it when Codex is installed).

### Added

- **Codex source** (`codex`): collects the session rollouts of the Codex CLI, IDE extension and desktop app (`~/.codex`, or `$CODEX_HOME`), active, archived and compressed (`.jsonl.zst`), including subagents, into the existing tables: conversations, runs (turns), messages, tool calls with exit codes, reasoning summaries, errors, compactions, raw events and token usage per API response (each response counted once, in both the current rollout format and the earlier one). Enable it with `vario init` (offered when detected) or `vario sources add codex`, import history with `vario backfill --source codex`. See [docs/codex.md](docs/codex.md).
- **No double counting with T3 Code.** T3 Code runs Codex through `codex app-server`, so its Codex threads are also Codex rollouts. T3 Code's database records them in full, including the usage of their subagents and of delegated tasks, so the Codex source skips every rollout whose originator is T3 Code. `codex` sessions started from a shell inside T3 Code record their own originator and are collected. This attribution does not depend on whether T3 Code is enabled, and `vario doctor` warns when it is not. See [Threads run by T3 Code](docs/codex.md#threads-run-by-t3-code).
- `vario doctor` checks Codex rollouts for unreadable or undecompressable files and malformed lines.
- `vario init` flags `--codex-path` and `--no-codex`.
- For development: `VARIO_DEBUG=1 vario init --dry-run` runs the setup wizard against a fake, in-memory ClickHouse and a sandbox directory, keeping both between runs. The flag is hidden and refused without `VARIO_DEBUG`. See [Configuration and commands](docs/configuration.md#commands).

### Changed

- **Quicker `vario init`.** A new _Quick setup_, the default for a new configuration, signs in with an administrative account and creates database `vario`, a restricted user `vario` with a generated password and Vario's schema after a single review of the planned changes. It replaces about a dozen database, user, password and schema questions. The previous guided setup is still available as _Custom setup_. In the setup menu, _Manually managed_ (now _Manual_) moves from option 2 to option 3.
- **Arrow-key menus.** In a terminal, every multiple-choice prompt (`vario init`, `vario migrate`, `vario destination switch`) is navigated with ↑/↓ (or j/k) and Enter; typing an option's number still works. Piped or redirected input keeps the numbered prompt, so scripts that answer with numbers are unaffected. `NO_COLOR` turns off the highlight. Menus taller than the window scroll.
- **Shorter `vario init` output.** The planned ClickHouse changes are summarized in four lines (every step and its SQL is one option away), applying them prints one line unless a step fails, and a successful login check prints one line instead of the full report. `vario migrate` and `vario doctor` keep the detailed output.
- **One question for sources.** `vario init` lists T3 Code, Claude Code and Codex with where each was found and asks once to collect from every detected source; choosing sources and locations individually is still available.
- `vario init` no longer suggests `vario backfill` for each source: `vario run` (and the background service) imports a new source's history on its first run. It no longer suggests `vario migrate` when it has just created the schema.
- **`vario init` offers to start collecting.** After saving, init asks whether to install and start the background service (macOS), so `vario service install` is no longer a separate step. It is never installed without asking, the question is skipped when no source is enabled or the login check failed, and `--non-interactive` never installs it. "To run in the background: vario service install" is no longer suggested on platforms without the background service.
- **Installers are served from the website.** The install commands are now `curl -fsSL https://vario.nedanwr.dev/install | sh` and `irm https://vario.nedanwr.dev/install.ps1 | iex`. They run the same scripts; the `raw.githubusercontent.com` commands keep working.
- Shorter wording in `vario init`: a one-line introduction, "ClickHouse URL", a two-line warning for the content-collecting modes, and the arrow-key hint shown only above the first menu.

### Fixed

- `vario config show` now marks deprecated settings as "# deprecated, ignored" (the note was computed but never printed).

### Privacy

- The collection modes apply to Codex as to the other sources. In the default `metrics` mode no prompt, reply, reasoning summary, tool input or output, branch, path, file name or agent task path is collected from rollouts. The `session_meta` line (account ids and the system prompt) is never collected, in any mode, and encrypted reasoning is never decrypted.

### Known limitations

- Codex thread titles are not collected. A T3 Code thread resumed in the Codex CLI is attributed to T3 Code as a whole. The full list is in [docs/codex.md](docs/codex.md#known-limitations).

## [0.1.0-beta.3]

Adds Claude Code as a second source. No schema migration or configuration change is needed: an existing installation keeps collecting T3 Code as before, and Claude Code is collected only once you enable it (`vario sources add claudecode`; `vario doctor` mentions it when Claude Code is installed).

### Added

- **Claude Code source** (`claudecode`): collects Claude Code's local session transcripts (`~/.claude/projects`, or `$CLAUDE_CONFIG_DIR`), including subagent transcripts, into the existing tables: conversations, runs, messages, tool calls, reasoning, API errors, compactions, raw events and token usage per API response (cache reads and writes tracked separately, each response counted once). Enable it with `vario init` (offered when detected) or `vario sources add claudecode`, import history with `vario backfill --source claudecode`. No schema migration is needed. See [docs/claude-code.md](docs/claude-code.md).
- **No double counting with T3 Code.** T3 Code runs Claude through the Agent SDK, so its Claude threads are also Claude Code transcripts. Those threads are collected only from T3 Code. The Claude Code source skips them, and keeps just the token usage of subagents Claude starts inside them, which T3 Code does not record. They are recognized by T3 Code's MCP tools together with T3 Code's entrypoint (`t3-code`, or `sdk-ts` from earlier builds). Terminal sessions, other Agent SDK applications and `claude` sessions that Claude starts from a shell command inside T3 Code (which inherit its entrypoint) are collected in full. This attribution does not depend on whether T3 Code is enabled, and `vario doctor` warns when it is not. See [Sessions run by T3 Code](docs/claude-code.md#sessions-run-by-t3-code).
- `vario sources` without a subcommand shows every supported source, whether it is installed and how it is configured. `vario doctor` checks Claude Code transcripts for unreadable files and malformed lines and mentions detected but unconfigured sources.
- `vario init` flags `--claudecode-path` and `--no-claudecode`.

### Privacy

- The collection modes apply to Claude Code as to T3 Code. In the default `metrics` mode no prompt, reply, reasoning, tool input or output, title, branch, path or file name is collected from transcripts. The `session-owner` line (account and organization ids) is never collected, in any mode.
- As for T3 Code, every mode exports the machine's host name and the transcript directory (`sources` table).

### Known limitations

- Claude Code deletes transcripts older than `cleanupPeriodDays` (30 days by default) when it starts. Older history cannot be backfilled, and work is kept only if Vario collected it before then.
- After `vario backfill`, the first `vario run` re-reads and re-sends every source in full once. The rows are the same, so the views and totals are unaffected. Earlier betas behave the same way.

The full list is in [docs/claude-code.md](https://github.com/nedanwr/vario/blob/master/docs/claude-code.md#known-limitations).

## [0.1.0-beta.2]

Fixes the Windows installer on PowerShell 7. Vario itself is unchanged from 0.1.0-beta.1; no migration or configuration change is needed.

### Fixed

- `install.ps1` failed on PowerShell 7 with "the downloaded binary does not run on this system or reports ''". Windows PowerShell 5.1 was not affected. The `install.ps1` attached to the 0.1.0-beta.1 release still has the bug; use the installer from `master` or this release.

## [0.1.0-beta.1]

First public beta. Vario is usable for day-to-day collection, but it has not yet been run widely outside its development environment. Expect rough edges and report problems at <https://github.com/nedanwr/vario/issues>.

### Capabilities

- **T3 Code collector** (the only supported source): reads T3 Code's local database (`~/.t3/userdata/statev2.sqlite`) read-only, imports existing history (`vario backfill`), then syncs continuously and reconciles periodically (`vario run`).
- **Collected data**: conversations, runs and messages; execution events (commands, tool calls, file changes, web searches, reasoning, errors, checkpoints); token usage per provider turn with cached, cache-creation, uncached, output and reasoning tokens tracked separately; raw source events as an audit log. What is collected depends on the collection mode (see Privacy).
- **ClickHouse delivery** over the HTTP(S) interface into a database you choose, with ready-made views (`*_latest`, `token_usage_daily`, `tool_usage`) that count each record once.
- **Durable local spool**: collection survives network outages, ClickHouse downtime and reboots. Delivery is at-least-once.
- **Setup and administration**: `vario init` (guided setup with administrative credentials that are never stored, or a manually managed setup), `vario migrate` (additive, previewable schema migrations), `vario doctor`, `vario status`, `vario config`, `vario sources`.
- **Destination safety**: a ClickHouse database that was replaced or restored from a backup, or a changed URL or database name, stops delivery until you decide with `vario destination switch`; queued rows are never sent to the wrong database.
- **Background service on macOS**: `vario service install` sets up a per-user LaunchAgent.
- **Release archives** for macOS, Linux and Windows (amd64 and arm64) with SHA-256 checksums and reproducible builds. `vario version` reports the version, commit and build date.
- **Installers**: `curl -fsSL https://raw.githubusercontent.com/nedanwr/vario/master/scripts/install.sh | sh` (macOS, Linux) and `irm https://raw.githubusercontent.com/nedanwr/vario/master/scripts/install.ps1 | iex` (Windows) install the newest beta, or a given `--version`, from GitHub Releases. They verify checksums, install per user without administrator rights, and never touch the configuration or the background service. Each GitHub Release also carries the archives, `checksums.txt` and both installers.

### Support

- **Sources**: T3 Code only.
- **ClickHouse**: tested with self-hosted **24.8 LTS** and **25.8 LTS**. ClickHouse Cloud, other managed services and clusters are untested.
- **Platforms**: the background service is **macOS only**. On Linux and Windows, run `vario run` under your own supervisor (systemd, Task Scheduler, ...). The test suite runs on Linux in CI; macOS and Windows binaries are cross-compiled there and not executed. Binaries are not signed, and the macOS binaries are not notarized.

### Privacy

- The default `metrics` mode collects token usage, models, timings, tool names, statuses, exit codes and sizes, but no message text, titles, paths or tool inputs/outputs.
- `messages` and `full` collect conversation content, tool inputs/outputs, reasoning and diffs. They must be enabled explicitly (`allow_sensitive_content = true`, which `vario init` sets only after you type `yes`).
- Every mode exports the machine's host name and the T3 Code database path.
- Redaction of known credential formats is applied before anything is written, but it cannot detect every secret or any personal data. Treat `messages` and `full` data in ClickHouse as sensitive.
- Lowering the collection mode does not erase content already stored in ClickHouse, its earlier row versions or backups.
- No telemetry: Vario sends data only to the ClickHouse endpoint you configure.

### Beta compatibility

- The configuration file, command-line flags and output, and the ClickHouse schema may still change in later betas. Schema changes are shipped as additive migrations applied with `vario migrate`; Vario never drops or alters existing tables. Any change that needs manual action will be described in this file.
- Downgrading is not supported. An older Vario refuses to migrate a schema migrated by a newer one, and local state (`~/.vario/data/state.db`) converted by a newer version is not guaranteed to work with an older one.
- The output of `vario status` and `vario doctor` is meant for people, not scripts. Exit codes are documented in [docs/configuration.md](https://github.com/nedanwr/vario/blob/master/docs/configuration.md).
- Installations built from source before this beta are upgraded in place; see [Upgrading from a development build](https://github.com/nedanwr/vario/blob/master/docs/operations.md#upgrading-from-a-development-build).

### Known limitations

- Delivery is at-least-once: base tables can hold duplicate rows until ClickHouse merges them. Query the views, or use `FINAL` or `argMax(..., version)`.
- Messages or items hard-deleted in T3 Code remain in ClickHouse. Events that T3 Code prunes before Vario reads them are missing from `raw_events`.
- Changing the privacy settings re-sends every record and sanitizes only the latest version of each; at most 1023 such changes are possible per database.
- The operational ClickHouse password is stored in a `0600` file (or `$VARIO_CLICKHOUSE_PASSWORD`), not in the OS keychain.
- On ClickHouse 24.8, `CHECK GRANT` is unavailable, so the login check cannot list privileges (inserts are still verified).
- Vario authenticates to ClickHouse only with a user name and password; it does not provision LDAP, Kerberos, certificate or SSH-key users.

The full list is in [docs/operations.md](https://github.com/nedanwr/vario/blob/master/docs/operations.md#current-limitations).

[0.1.0-beta.4]: https://github.com/nedanwr/vario/releases/tag/v0.1.0-beta.4
[0.1.0-beta.3]: https://github.com/nedanwr/vario/releases/tag/v0.1.0-beta.3
[0.1.0-beta.2]: https://github.com/nedanwr/vario/releases/tag/v0.1.0-beta.2
[0.1.0-beta.1]: https://github.com/nedanwr/vario/releases/tag/v0.1.0-beta.1
