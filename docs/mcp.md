# MCP surface

Gortex exposes a knowledge-graph query surface over the [Model Context Protocol](https://modelcontextprotocol.io): **100+ tools, 18 resources, 3 prompts**. Agents call the same surface from stdio, the daemon Unix socket, or the MCP 2026 Streamable HTTP endpoint.

- [Daemon availability and embedded fallback](#daemon-availability-and-embedded-fallback)
- [When the daemon is down or restarts](#when-the-daemon-is-down-or-restarts)
- [Compact MCP surface](#compact-mcp-surface)
- [Tool discovery (lazy mode)](#tool-discovery-lazy-mode)
- [Restricting the tool surface (presets)](#restricting-the-tool-surface-presets)
- [Core navigation](#core-navigation)
- [Graph traversal](#graph-traversal)
- [Search & traversal extensions](#search--traversal-extensions)
- [Dataflow (CPG-lite)](#dataflow-cpg-lite)
- [Structural search](#structural-search)
- [Diagnostics & code actions](#diagnostics--code-actions)
- [Proactive notifications](#proactive-notifications)
- [Coding workflow](#coding-workflow)
- [Agent-optimized (token efficiency)](#agent-optimized-token-efficiency)
- [Response re-cutting](#response-re-cutting)
- [Analysis](#analysis)
- [Proactive safety](#proactive-safety)
- [Code quality](#code-quality)
- [Code generation](#code-generation)
- [PR review](#pr-review)
- [Multi-repo management](#multi-repo-management)
- [Worktree views and checkouts](#worktree-views-and-checkouts)
- [Live editor buffers (overlay sessions)](#live-editor-buffers-overlay-sessions)
- [Speculative execution](#speculative-execution)
- [MCP resources (18)](#mcp-resources-18)
- [MCP prompts (3)](#mcp-prompts-3)

## Daemon availability and embedded fallback

`gortex mcp` connects to and may auto-start the shared daemon. If no compatible daemon can be reached, it does not start a private in-process server by default: it answers the MCP host itself until a daemon connects (see [When the daemon is down or restarts](#when-the-daemon-is-down-or-restarts)). This prevents multiple MCP clients from silently indexing the same repository in parallel.

To retain the legacy standalone behavior, opt in from the user-level config (`~/.gortex/config.yaml`, or `$XDG_CONFIG_HOME/gortex/config.yaml`):

```yaml
mcp:
  allow_embedded: true
```

Repository-local `.gortex.yaml` files cannot enable this machine-level permission.

With the opt-in, daemon-unavailable launches—including `gortex mcp --index ...`—use a private temporary SQLite store that is removed on exit and rebuild the tree on every launch. `gortex mcp --proxy` never uses the embedded server, even with the opt-in. If the embedded server cannot be prepared, `gortex mcp` writes the reason to stderr and answers the host as it does without the opt-in.

By default, an explicit `--index` stores the embedded notebook in the repository's `.gortex/` directory. Use `gortex mcp --index /path/to/repo --private-notebook` to keep the same index root and use the persistent user notebook cache instead. The daemon and embedded sessions with an inferred root also use this cache. Notebook entries saved there for one checkout can appear in sessions for other checkouts. The flag does not enable embedded mode or move existing entries.

The embedded server is an agent session like any other MCP client: its working directory is the launch directory when that lies inside the indexed tree, caller-named paths stay confined to the indexed repository, and out-of-repository writes or `track_repository force` are refused. Use the `gortex` CLI against a running daemon for those.

In embedded mode, `gortex mcp --index /path/to/worktree` binds `change(operation:"detect")` to that directory, even if the client starts elsewhere. The index can be a Git working tree root or a folder inside one; a folder reports only its own changes, with paths relative to it. Omit the repository selector or pass the same absolute path. A different selector is refused so Git cannot report changes from another checkout. If the client inherits `GIT_INDEX_FILE`, detection refuses to run unless it can verify that file is the selected checkout’s own Git index. Detection also refuses when the client inherits `GIT_DIR`, `GIT_COMMON_DIR`, `GIT_WORK_TREE`, `GIT_IMPLICIT_WORK_TREE`, `GIT_OBJECT_DIRECTORY`, `GIT_ALTERNATE_OBJECT_DIRECTORIES`, `GIT_SHALLOW_FILE`, `GIT_GRAFT_FILE`, `GIT_REPLACE_REF_BASE` or `GIT_NAMESPACE`, because each can point Git at another repository. Unset these variables when launching the client to use the default index.

## When the daemon is down or restarts

`gortex mcp` keeps the MCP host's stdio connection open whether or not a daemon is up: at startup, and when the daemon exits, restarts, or is replaced by an incompatible version. It connects in the background (the first attempt at once, then every 250 ms, doubling to 1 s, with no cutoff) and answers the host itself in the meantime. It exits only when stdin closes, when its parent process is gone (Unix), or when writing to stdout fails. A daemon that stops reading counts as gone once 5 s pass with no part of a frame written; a large frame on a slow but live daemon does not trip it.

### Startup

Unless the embedded server is allowed, `gortex mcp` reads stdin at once. (With `mcp.allow_embedded`, it still runs the daemon check first, to choose between the daemon and the embedded server.) The daemon check (auto-starting the daemon when `GORTEX_AUTOSTART` allows, or replacing a daemon older than the binary) runs in the background, and the first connect attempt waits for it. Frames the host sends in the first 500 ms, or until that first attempt resolves, are held in order, so a daemon that is about to answer gets the real `initialize`; after that the proxy answers them as described below.

The first connection reports an older daemon once on stderr. On macOS and Linux, automatic replacement of a supervised daemon requires the loaded launchd or systemd service to launch the same executable as the client. Symlinks and identical copies qualify. The supervisor query and executable comparisons share a two-second budget. The service PID must match the process on the selected socket. A loaded service without a running PID cannot trigger an automatic restart. If the client cannot verify that the executable matches, it leaves the service running and reports both paths when available. On macOS, the restart uses the launchd domain that supplied the executable.

The client asks the supervisor even when the home directory has no service definition. If the query fails or times out, the client checks for the user's unit file or plist. An installed or inaccessible definition prevents manual replacement. If the definition is absent, the client can stop the older daemon and start its replacement directly. A connection still requires compatible protocols.

To move a pinned service to a new executable, wait until clients can reconnect. Update the executable path in the service definition and check its execute permission. On macOS, unload the existing LaunchAgent with `launchctl bootout` and load the updated plist with `launchctl bootstrap` in the same domain. On Linux, update `ExecStart`, run `systemctl --user daemon-reload`, then run `systemctl --user restart com.zzet.gortex`. Verify the running version with `gortex daemon status`. Restarting without updating the loaded definition runs the pinned executable again.

When no daemon runs and none will be started for this session (autostart is off, or `gortex daemon stop` left a stop intent), `-32098` says so: `daemon_state` is `stopped`, `required_action` is `start_daemon`, and the message names the start command (`gortex daemon start`, or the service unit's start command when one is configured). When a service unit is configured and autostart is on, the supervisor owns the daemon and no `start_daemon` is given.

### Starting the daemon again

While no daemon is connected, the proxy re-runs the startup daemon check itself: 10 s after a connection is lost, and every 10 s after a check that left it without one. It covers a daemon that crashed and a start that never brought one up. The check never starts a daemon the user stopped (the stop intent is checked again once the spawn lock is held, and before a daemon older than the binary is replaced, so one the user is stopping is neither stopped nor replaced by the check), one a service unit owns, or one whose last start failed within the 5 s spawn cooldown. A daemon that comes up after a re-run and is lost within 30 s doubles the wait before the next check, up to 5 minutes, and records an `ensure_failed` event with cause `daemon_exited_after_start`; a connection that lasts at least 30 s resets the wait to 10 s. In the mismatch state it is skipped while the incompatible daemon is still reachable, and when that daemon is newer than the binary; once an older incompatible daemon has gone, the check starts this binary's daemon. A daemon it starts is dialed at once. When the host goes away while a check is running, the proxy waits up to 10 s for it, so a stale-daemon handoff is not cut off between stopping the old daemon and starting the new one.

### While no daemon is connected

| Request | Answer |
|---|---|
| `ping` | `{}` |
| `initialize`, `server/discover`, `tools/list`, `resources/list`, `resources/templates/list`, `prompts/list` | Answered by the proxy from a catalogue built the way the daemon builds its own, with real schemas: the session's surface from `GORTEX_TOOLS` / `--tools`, over the global config's `mcp.tools` and `GORTEX_MCP_TOOLS_*`. The instructions end with a line saying the session started without the daemon, that `-32098` means it is starting or unavailable, and to re-read the list on `notifications/tools/list_changed`. Results of 2026-07-28 requests carry `ttlMs: 0`. |
| `subscriptions/listen` | Acknowledged by the proxy, see [2026-07-28 sessions](#2026-07-28-sessions). |
| `tools/call` and any other request | `-32098` at once, `retryable: true`. The request also triggers an immediate reconnect attempt, at most one per 250 ms. |
| Notifications, and replies to daemon requests | Dropped. Stderr gets one line per kind per minute. |

The proxy cannot see a platform `.gortex.yaml` or the daemon's own `--tools`, so a cold list can differ from the daemon's. The host is told to read the list again once a daemon is connected, whether it is the same instance or a new one.

The catalogue is built off the relay the first time it is needed in an outage and dropped when a daemon connects, so a connected proxy holds none. Until it is ready, that request and every frame after it wait in arrival order; a daemon that connects first answers them itself. If the build fails, stderr says why and these requests get `-32098` like any other.

### `-32098`: daemon unavailable

| Situation | `retryable` | `delivery_unknown` |
|---|---|---|
| The request arrived while no daemon was connected | `true` | `false` |
| A mutating request was in flight when the connection dropped | `false` | `true`: the daemon may have applied it. Do not retry automatically; check the state first. It is never re-sent. |
| A request was in flight, but none of its bytes reached the daemon | `true` | `false` |
| A read was in flight and no daemon came back within 5 s | `true` | `true` |
| Any request while the daemon is incompatible | `false` | `false` (`true` for a read that was in flight) |

`data` carries:

| Field | Meaning |
|---|---|
| `retryable`, `delivery_unknown` | As in the table above. |
| `daemon_state` | `starting` (no connect attempt has failed yet), `stopped` (nothing listens on the daemon socket, or the daemon closed the connection), `unreachable` (a daemon is there, but connecting or restoring the session failed), `incompatible` (see below). |
| `cause` | The error behind the outage, or `version_mismatch`. |
| `required_action` | `start_daemon` when no daemon will start by itself (see [Startup](#startup)). |

When the reachable daemon speaks an incompatible protocol, waiting does not help, and every request (except `ping`) gets the non-retryable form, with these extra fields:

| Field | Meaning |
|---|---|
| `required_action` | `restart_mcp_host` when the daemon is newer than this binary: restart the MCP host so it starts the upgraded `gortex`. `restart_daemon` otherwise: if the service uses another executable, update its path, reload the service definition and start the new version. Otherwise run `gortex daemon restart`. The protocol number decides; the release decides only when the protocols are equal or the daemon's is unknown, and a development build on either side then gets `restart_daemon`. |
| `daemon_version`, `daemon_protocol` | The daemon's release and protocol number (`null` when unknown). |
| `proxy_version`, `proxy_protocol` | This binary's release and protocol number. |

The message text names the same action. The proxy writes one stderr line when it finds the mismatch, checks again every 30 s, and returns to normal once a compatible daemon answers. The state holds when the incompatible daemon merely goes away: the action it names is still what brings up a daemon this binary can use. The mismatch is found by connecting: at startup, a daemon the startup check replaced (an older daemon handed off to this binary's) is not a mismatch, and `gortex mcp` no longer exits on one.

### `-32097`: session reset

`data` carries `retryable: true`, `session_reset: true` and `required_action: "reorient_then_retry"`. It answers:

- a read that was in flight when the connection dropped, when a new daemon instance took over: the read did not run there, and the session it ran in is gone;
- the first mutating `tools/call` after a new daemon instance took over a session whose state could not be carried over (the write fence). `data.lost` then lists that state. The call was not executed; re-orient, then retry it, and the retry is forwarded.

Replies the daemon had already sent when the connection dropped still reach the host: a mutation that finished before the drop gets its real result, not `-32098`. Requests still in flight are answered, and waiting reads replayed, in the order the host sent them.

### Reads in flight

A request in flight is replayed only if it is a read: `initialize`, `server/discover`, `ping`, the list methods, or a `tools/call` of `capabilities`, `explore`, `search`, `read`, `relations`, `trace`, `workspace` or `recall`. It waits up to 5 s for the next connection. On the same daemon instance it is sent again once; the daemon answers a request it already ran from its response cache. On a new instance it gets `-32097`, and when the wait runs out it gets `-32098` with `delivery_unknown: true`.

### After a reconnect

On the **same daemon instance** (it kept the session), the proxy re-opens the host's `subscriptions/listen` and replays waiting reads. If the host read a list or handshake from the proxy's catalogue during the outage, it first gets `notifications/tools/list_changed` (a 2026-07-28 host only when its listen opted in); otherwise it is sent nothing.

On a **new daemon instance**, the proxy restores the session before it forwards anything: it sends the host's `initialize` and `notifications/initialized` (or its `server/discover`), then the last planning-mode toggle that succeeded, then re-opens the host's `subscriptions/listen`. The host does not initialize again. Then:

- An initialize-era host gets `notifications/message` with `data.code: "gortex_session_reset"` (and `previous_daemon_instance`, `daemon_instance`, `logical_session_id`), then `notifications/tools/list_changed`. A 2026-07-28 host gets only what its listen opted in to. Several restarts within 2 s are reported by one set of notifications.
- The first forwarded `tools/call` result carries one more text item: "Gortex daemon restarted; session state was reset (lost: …; restored: planning mode). Re-orient before relying on earlier context."
- If state was lost, the write fence refuses the first mutating call once with `-32097`. Reads are always forwarded.

| Session state | After a new daemon instance takes over |
|---|---|
| `initialize` / `server/discover` | Restored. |
| Planning mode | Restored from the last toggle that succeeded. Nothing is sent when that toggle switched to editing, since a new daemon starts in editing mode. If the new daemon rejects it, or a toggle was in flight when the connection dropped (so the mode is unknown), planning mode is listed as lost and the write fence is armed; an unknown mode is never replayed. |
| An open `subscriptions/listen` | Re-opened under the host's own id. |
| `tools_search` promotions and subscriptions (`subscribe_*`, or `session` with operation `subscribe`) | Not restored and not fenced: the host re-reads the list after `tools/list_changed`. |
| Anything else a successful call left in the daemon's session (for example overlays, change records, or the active project), as the daemon's tool effect registry classifies it | Lost. Listed in `lost` and in the result note, and fenced. |

A compact-surface call is classified by the legacy tool its operation runs, and `lost` names that tool: `overlay` with operation `push` is listed as `overlay_push`, and an `edit` call leaves no session state.

### Event log

The proxy appends one JSON line per episode to `mcp-proxy-events.jsonl` in the Gortex cache directory (`~/.gortex/cache`, or `$XDG_CACHE_HOME/gortex`): its exit, the loss of a daemon connection, an incompatible daemon, and a daemon start that failed. Each is written once per episode, not once per retry. Before a write would take the file past 1 MiB it is renamed to `mcp-proxy-events.jsonl.1`, replacing an older one, so the log never spans more than two files.

A line carries `at`, `event` (`exit`, `disconnect`, `mismatch`, `ensure_failed`), `cause`, `pid`, `client_name` and `client_version` from the host's `initialize` (at most 64 bytes each), `proxy_version`, `daemon_version`, `daemon_instance` and `generation` (the connection count). `cause` is a fixed word, such as `stdin_eof`, `orphaned`, `eof`, `refused`, `missing_socket`, `write_timeout` or `version_mismatch`, with an errno name appended where there is one, never an error's text. A failed start (`ensure_failed`) names its step: `spawn_failed`, `spawn_cooldown`, `lock_timeout` or `handoff_failed`, or `daemon_exited_after_start` for a started daemon that was lost within 30 s. Request and tool arguments, tool names, results, file contents, paths and environment values are never recorded.

`gortex doctor` shows the newest event and the newest abnormal one (anything but the host closing stdin, going away, or cancelling).

### 2026-07-28 sessions

A host on MCP 2026-07-28 (one that sends `server/discover`, `subscriptions/listen`, or requests whose `_meta` name that protocol) receives no notification it did not opt in to.

- **Listen while no daemon is connected.** The proxy acknowledges it with `notifications/subscriptions/acknowledged`: the requested filter, narrowed to what the server supports (`toolsListChanged` and `resourceSubscriptions`), tagged with the listen's id as `io.modelcontextprotocol/subscriptionId`. A filter that establishes nothing is closed at once, as the daemon closes it.
- **Re-open.** The daemon drops a listen when the connection closes, so the proxy re-opens it on every connect, under the host's own id, so the daemon's notifications carry the id the host already holds. The daemon's acknowledgement of the re-open is not forwarded when the host already has one; if the daemon establishes fewer notification types, stderr says so once.
- **After a restart.** With `toolsListChanged`, the host gets one `notifications/tools/list_changed` tagged with its subscription id. Without a listen, or without that opt-in, it gets nothing, and the note in the next result is the only signal.
- **Cancel.** A `notifications/cancelled` for the listen's id forgets it, even while no daemon is connected, so it is never re-opened.
- **End.** The listen ends once, under its id: with the non-retryable `-32098` when the daemon is incompatible, or with the daemon's own response when it rejects or closes the re-opened listen.

## Compact MCP surface

The compact surface consolidates the legacy catalogue into 21 domain tools with compact, stable schemas. Every MCP client connection selects it automatically in `hide` mode unless a higher-precedence forwarded, operator, or instruction-profile policy overrides it — whether or not its `initialize` carried a `clientInfo.name`. Only internal session-less callers (the HTTP dashboard and `/v1` REST routes) retain the server default. Select it explicitly with the neutral `compact` preset alias:

```bash
GORTEX_TOOLS=compact gortex mcp
```

With that surface, the client receives all 21 names in its first `tools/list`: `explore`, `search`, `read`, `relations`, `trace`, `analyze`, `ask`, `change`, `review`, `pr`, `recall`, `workspace`, `response`, `capabilities`, `edit`, `refactor`, `remember`, `workspace_admin`, `overlay`, `session`, and `publish_review`. They are static for the session—there is no `tools_search` promotion or `tools/list_changed` dependency. `capabilities` discovers operation schemas, not additional tool names. Session-lifetime controls use `session`, for example `{"operation":"subscribe","channel":"diagnostics"}`; durable workspace changes remain under `workspace_admin`.

```jsonc
// Search file names with search.files, not workspace.list_files.
{"name":"search","arguments":{"operation":"files","query":"server.go"}}

// text matches a literal substring by default. Opt in for regex alternation.
{"name":"search","arguments":{"operation":"text","query":"foo|bar"}}
{"name":"search","arguments":{"operation":"text","query":"foo|bar","options":{"regexp":true}}}

// Read a source file.
{"name":"read","arguments":{"target":{"file":"internal/mcp/server.go"}}}

// List a file's symbols with IDs (metadata only; options.include_source:true adds source).
{"name":"read","arguments":{"operation":"symbols","target":{"file":"internal/mcp/server.go"}}}

// Preview a file edit; omit dry_run (or set false) to apply it.
{"name":"edit","arguments":{"target":{"file":"internal/mcp/server.go"},"match":"old text","replacement":"new text","dry_run":true}}

// Preview a batch. Each change uses its own op and fields, not match/replacement.
{"name":"edit","arguments":{"operation":"batch","changes":[{"op":"edit_file","path":"internal/mcp/server.go","old_string":"old text","new_string":"new text"}],"dry_run":true}}

// Ask for the operation schema and request_shape by domain and operation, not query.
{"name":"capabilities","arguments":{"domain":"edit","operation":"batch","detail":"schema"}}

// Include the full conditional view selector when validating an explicit view.
{"name":"capabilities","arguments":{"domain":"edit","operation":"batch","detail":"full_schema"}}
```

In the default coding-agent text view, a literal miss such as `foo|bar` may include a hint about `options.regexp:true`. The search never retries as a regex. Setting `options.regexp:false` or choosing an explicit output format suppresses the hint.

The compact surface delegates to the existing handlers. Existing `agent`, `core`, `full`, and specialist presets retain their legacy schemas; the CLI, HTTP routes, and legacy MCP names remain compatible. Names shared by both surfaces (such as `explore`, `analyze`, and `review`) advertise the compact schema only in a compact session. See the [compact MCP surface specification](mcp-facade-v1.md) for effects, schemas, migration, and acceptance gates.

Authorization follows observable effects. `analyze` is strictly read-only: `blame`, coverage enrichment, SQL rebuild, and Temporal verification are exposed through `workspace_admin`; model-assisted concepts/search and lazy graph enrichment are fixed off on local read operations. Stateful `nav` is exposed as `session(operation="cursor")`. `change.contract` cannot acknowledge risk; durable acknowledgement is explicit through `remember(operation="risk_ack")`.

### Checking a change

`session(operation:"change")` checks a code change and remembers what it checked. Use it on a diff that already exists, or around a planned edit. The answer has a verdict, the affected code, the tests worth running, the coverage of every check and the next action. It works the same for edits made through Gortex and in an editor.

```jsonc
// An existing diff, in one call.
{"name":"session","arguments":{"operation":"change","arguments":{"action":"validate","scope":"all"}}}

// A planned change: begin before editing, finish afterwards.
{"name":"session","arguments":{"operation":"change","arguments":{"action":"begin","intent":"Require an origin when publishing",
  "proposals":[{"symbol":"Registry::publish","signature":"fn publish(&self, entry: Entry, origin: Origin)"}]}}}
{"name":"session","arguments":{"operation":"change","arguments":{"action":"finish","change_id":"<change_id>"}}}
```

| Action | Arguments | What it does |
|---|---|---|
| `begin` | `intent`, and optionally `repo`, `file` or `symbols`, `proposals` | Records the working copy and checks the plan. Edits that were already there stay apart from the ones that follow. |
| `validate` | `scope` (`all`, `unstaged`, `staged`, or `compare` with `base_ref`), and optionally `repo` | Checks a diff. |
| `refresh` | `change_id`, and optionally `file` or `symbols`, `proposals` | Compares a planned change with its baseline and leaves it open. New targets or proposals replace the old ones. |
| `finish` | `change_id` | Checks what changed since `begin`, or continues a partial `validate`. |
| `status` | `change_id`, and optionally `cursor` | Reads the last report, or its next page, without checking anything. Without `change_id` it lists this session's records. |
| `discard` | `change_id` | Drops the record. No file is touched. |

An argument that the action does not take is refused. That includes the request-level freshness settings (`require_fresh`, `require_exact`, `wait_deadline`, `freshness_scope`): the operation does its own bounded wait for the graph, and `coverage` lists what was still pending. `capabilities(domain:"session", operation:"change", detail:"schema")` returns the action schema and an example of each action.

**Reading the report.**

- `complete:false` means that something was not checked. `coverage` names what, and `next_action` says whether another call can help. Missing evidence is never reported as a pass.
- `compiler_and_tests` is always `not_run`. Gortex runs neither; the report lists the commands for you to run.
- A signature change that keeps its callers usually closes with `complete:false` and the call sites listed. The graph does not store arguments, so Gortex cannot tell whether an edited call passes the new ones. Check the listed sites, or let the compiler do it.
- `begin` with an intent and no targets returns ranked `candidates`. They are suggestions and are not analyzed. Confirm one by passing its `id` in `symbols` to `refresh`.

**Pages.** The first page always holds the verdict, the worst findings, the counts, the coverage and the next action. The evidence behind them is paged: pass `next_cursor` to `status` with the same `change_id`. A cursor is valid until the record is checked again. A budget too small for the first page returns `budget_too_small` with the size needed; the report is saved and can be read with `status`. Reports are JSON by default, or text with `output:{"compact":true}`.

**Records.** A record belongs to the MCP session that made it, expires after 30 idle minutes, and is lost when the daemon restarts. It is bound to one checkout: a later call that gives no `view` reads that checkout, even if the session has moved from the main checkout to a linked worktree or back, and a `view` of another checkout is refused. The operation needs no workflow phase, changes none, and does not acknowledge risk. It is refused when tool policy blocks one of the checks that it reports.

## Tool discovery (lazy mode)

The fallback server default is a curated **`core`** preset in **`defer`** mode (see [presets](#restricting-the-tool-surface-presets)): ~34 dev-cycle workhorse tools are published eagerly in the initial `tools/list`, and the rest of the ~180-tool catalogue is deferred—fetched on demand through `tools_search`. Named MCP clients instead default to the static compact surface described above. Opt into the full eager surface with preset `full` (`GORTEX_TOOLS=full`).

`tools_search` returns each deferred tool's schema **inline** (in a `<functions>{…}</functions>` block) and promotes it into `tools/list`, firing `notifications/tools/list_changed`. Clients that honour that notification (or read the inline schema) reach deferred tools transparently. `GORTEX_LAZY_TOOLS=1` is the older, all-or-nothing switch that defers everything except a hard-coded hot set regardless of preset; the `core`/`defer` default supersedes it for the common case.

```jsonc
// With GORTEX_LAZY_TOOLS=1 set:
// Browse — list deferred tool names without schemas.
{"name":"tools_search","arguments":{}}

// Fetch schemas for specific tools by name (auto-promotes them into tools/list).
{"name":"tools_search","arguments":{"query":"select:flow_between,taint_paths,find_clones"}}

// Keyword search with required-token filter, ranked, capped at max_results.
{"name":"tools_search","arguments":{"query":"+overlay drop","max_results":5}}

// Fuzzy keyword match across name + description.
{"name":"tools_search","arguments":{"query":"memories invariants"}}
```

Returned tools are auto-promoted (`promote:false` opts out) and the server fires `notifications/tools/list_changed`. The `tool_profile` tool reports the active surface — which tools are live vs. deferred, their scopes and categories, the active preset (below), and (with a `tool` argument) a single tool's enabled status.

**Two front doors over one set of handlers.** The same tool handlers back both the MCP transport and the `gortex` CLI. The daemon routes a tool call **by name** over its socket, independent of which tools a given client eagerly published in `tools/list` — so the CLI reaches the **full** surface, including tools that are deferred under the `core` preset, with no `tools_search` round-trip. `gortex call <tool>` invokes any tool by name, and the dedicated CLI verb groups (`gortex edit …`, `gortex memory …`, `gortex analyze`, `gortex flow` / `taint` / `clones` / `feedback`) are ergonomic front-ends over the most-used tools. Driving Gortex through those verbs mounts no tool schemas into the model's context — see [`cli.md`](cli.md#full-tool-surface-from-the-cli) and the consumption-path trade-off in [`cli.md`](cli.md#choosing-a-consumption-path).

## Restricting the tool surface (presets)

The full ~180-tool surface is more than many agents need. A **tool preset** picks what the server publishes — the basis both for the lean shipped default and for a minimal, headless editing harness (an agent on a trusted box driving a remote daemon through a small, fixed tool set).

Eight built-in presets:

| Preset | Surface |
|--------|---------|
| `facade-v1` (**default for named MCP clients**) | Stable config identifier for the 21 static, effect-homogeneous domain tools; operation schemas are discovered through `capabilities`, with no tool promotion. Aliases: `compact`, `facade`, `agent-v2` |
| `agent` | Legacy lean coding-agent working set (~20 tools): `explore` (the one-shot localization verb) + search/navigate + read (incl. `batch_symbols`) + orient + edit/verify. Parameter descriptions are compacted (the full prose is one `tools_search` / `full` hop away). Aliases: `coding-agent` |
| `core` (**fallback server default**) | the curated dev-cycle set (~35 tools): orient (incl. `explore`) + search/navigate + read + edit + verify/test + `analyze` + review + the memory workflow. Aliases: `default`, `classic` |
| `full` | every tool (the pre-`core` behaviour — opt back in here) |
| `readonly` | everything except the mutating tools (`edit_file`, `write_file`, `index_repository`, …) |
| `edit` | the minimal headless editing set — orient + navigate + mutate + verify (`smart_context`, `search_symbols`, `find_files`, `edit_file`, `verify_change`, `get_test_targets`, …) |
| `nav` | read-only navigation / exploration; no editors |
| `localization` | the diet "where is the code that does X" set (~10 tools, read-only, compacted descriptions): `smart_context` + search + trace + read. The eager list is sourced from the instruction-profile table, so this surface and the `localization` profile's instructions body cannot drift. Aliases: `locate`, `find` |

For legacy presets, `tool_profile` and `tools_search` are always kept. The compact surface uses `capabilities` instead and is closed: it always contains exactly its 21 public tools, so `allow` / `deny` deltas are ignored for `facade-v1`. Select a legacy or custom surface when per-tool deltas are required.

**Client-aware default.** With no higher-precedence selection, every MCP client connection gets the compact 21-tool surface in `hide` mode. `clientInfo.name` is informational and does not select the surface: an empty name gets the same tools as a named client. Only internal session-less callers (the HTTP dashboard and `/v1` REST routes) retain the server default. Client identity and wire format are separate: an unknown named client still gets the compact tools but remains on JSON unless it is independently GCX-capable (or requests `format: "text"` explicitly on `read_file` / `search_text`). `GORTEX_TOOLS` always overrides. The `gortex mcp` proxy forwards its `GORTEX_TOOLS` / `--tools` to the daemon in the handshake, so a client's preset applies over the shared daemon (it can both narrow and widen the surface, not just subtract).

### Search paths

For `search.text`, `search.symbols` and `search.files`, `options.path` accepts comma-separated alternatives relative to the repository root; flat `{a,b}` groups expand (no brace escapes; at most 64 per pattern and 256 paths in total), while comma-free groups such as `{id}` stay literal. In a comma list, `a{b.go,c.go` is an unclosed group and is refused. A literal file or directory selects that path and its descendants. Wildcards use the same rules as `search.files`'s `glob` and `fidelity_globs`:

- `*_test.go` matches basenames at any depth. `internal/analysis/*_test.go` selects direct children, and `internal/analysis/**/*_test.go` includes nested directories.
- `*` and `?` stay within a segment. A whole `**` spans zero or more segments. Both `internal/*` and `internal/**` select the entire subtree.
- Without `*` or `?`, `routes/[id]` is a literal directory. In `routes/[id]/*.ts`, `[id]` matches one character (`i` or `d`); use `routes/[[]id]/*.ts` for a literal `[id]` directory.

Text search filters files before its result limit. Symbol search narrows retrieval to a literal directory where possible, applies the glob to bounded candidate batches, and may fetch deeper for an underfilled page. A relaxed retry after a kind or language miss keeps explicit paths, saved-scope paths and inline globs such as `path:pkg/*.go`. Only a literal inline clause such as `path:pkg` can be dropped, and only when it is the sole path filter. Index exclusions still apply.

### Line-addressable text view (`read.file` and `search.text`)

When `format` is omitted, recognized coding-agent MCP sessions (`knownAgentClients`, `antigravity` / `antigravity-client`, and `codex-mcp-client`) receive a multiline, line-addressable `text` view for `read(operation:"file")` (`read_file`) and `search(operation:"text")` (`search_text`) instead of single-line JSON or TOON. Every other tool keeps its existing format negotiation (`defaultFormatForClient`), and unknown clients, CLI `gortex call`, hooks, and session-less `/v1` HTTP routes stay on JSON by default.

- **Default display budgets:** `9,000` bytes for `antigravity` / `antigravity-client` (leaving headroom under Antigravity CLI's ~10 KB spill threshold) and `40,000` bytes for other coding agents and explicit `format: "text"`. Pass `output: { max_bytes: 0 }` (or `max_bytes: 0` / `max_tokens: 0`) to disable the display cap.
- **`read.file` layout:** In every output format, file reads send session reminders in `_meta.diagnostics` rather than appending them to the file content. Short key-value header (`path`, `lines`, `bytes`, `etag`, optional provenance/warnings, and `next:` / `retrieve_full_line:` / `retrieve_full:` hints) followed by `---` and literal source lines (1 source line per output line, no JSON/HTML escaping). Following `next:` reproduces exact source windows; when budget truncation splits a bounded `offset`+`limit` read, `next:` carries the remaining limit so continuation stops at the requested end (and single-line overflow omits `next:` once that range is exhausted). A single over-budget line returns a UTF-8-safe prefix plus `retrieve_full_line:` (`max_bytes: 0`) and, when lines remain in range, `next:`. On budget-truncated transformed or binary reads, `retrieve_full:` repeats the same request (preserving read/transform options) with `max_bytes: 0` to disable the display budget.
- **`search.text` layout:** Short header (`query`, `matches`, optional `scope` / `warning`) followed by `---` and one `<path>:<line> [<symbol>] <text>` row per line. Byte-budget truncation is reported separately from match-`limit` truncation (`matches: <shown>/<total>` vs `<shown>/<total>+`); oversized rows in multi-match overflows are capped per row with an exact `inspect full line:` hint so one minified line does not hide later matches.
- **Opting out and opting in:** Pass `output: { format: "json" }` (or `"gcx"` / `"toon"`) on any client to restore JSON or TOON. Pass `output: { format: "text" }` (or `format: "text"`, including `gortex call --format text`) on any client to opt into the line-addressable text view explicitly. `capabilities(detail:"schema")` advertises `output.format` (`["json", "text", "gcx", "toon"]`), `output.max_bytes`, and `output.max_tokens` for `read.file` and `search.text`.

**Instruction profiles.** The machine's active instruction profile (`gortex instructions switch <core|localization|full>` — see [`cli.md`](cli.md#gortex-instructions--instruction-profiles)) can carry a tool preset; sessions pick it up between the forwarded spec and the client-aware default. Full precedence: **forwarded spec (`GORTEX_TOOLS` / `--tools`) > operator-pinned `mcp.tools` config > active instruction profile > client-aware default > server default**. The operator's policy is a ceiling for every agent session, a forwarded spec and the client-aware default included: its `deny` entries are never published, offered by `tools_search`, or callable, in `defer` mode as well as `hide`, and a compact-surface operation that dispatches to a denied tool is refused (and reported unavailable by `capabilities`); when it is restrictive (`hide` mode or the `readonly` preset), a session can only narrow it. A repository's own deny entries and narrowing form a second ceiling for the sessions working in that repository only. The `gortex` CLI's own sessions declare the operator role and are not capped; Gortex's hooks declare a hook role with a fixed, read-mostly tool allowlist (feedback recording is its one write), exempt from the ceilings but not from deny entries (see [SECURITY.md](../SECURITY.md#how-a-session-is-classified)).

Tool names in installed instructions are examples, subject to the tools actually advertised for the session. An explicit legacy preset such as `GORTEX_TOOLS=core,+distill_session,+query_notes,+query_memories` keeps its legacy editors; the absence of the compact `change` alias does not disable those callable editors. Follow the server's session guidance, including read-only policies and explicit denials.

After upgrading, `gortex instructions switch full` (or your selected profile) refreshes an already installed managed global inline block and the active profile. `instructions regen` and daemon startup refresh profile files, not every existing inline instruction file. Rerun your usual `gortex init` command in repositories with managed project instruction blocks to refresh those blocks. Start a new agent/MCP session afterward; existing sessions retain their loaded guidance and tool surface.

**Two modes** (`mode`):

- `defer` (the default mode for `core`) — non-allowed tools are kept out of the cold `tools/list` but stay reachable through `tools_search`, which returns their schema inline and promotes them (firing `notifications/tools/list_changed`). The lean-but-complete surface: nothing is lost, the rare tool is one discovery call away.
- `hide` (the default for `facade-v1` and the explicit `edit` / `nav` / `readonly` harness presets) — non-allowed tools are removed from `tools/list` **and** calls to them are hard-blocked. The locked-down surface; works identically on every client.

Select a preset three ways (precedence: **env > flag > config > default**).
Tool policy in a tracked repository's own `.gortex.yaml` may **add `deny`
entries or narrow** the surface for the sessions working in that repository —
those whose working directory lies in it — never widen it, and never for any
other session on the daemon. A restrictive preset (`readonly`, `edit`, `nav`,
`localization`) is applied in `hide` mode, and `mode: hide` alone narrows the
default preset; both cap that repository's agent sessions on top of the
operator's policy. Any other `preset`, `mode` or `allow` is ignored (with a
startup warning for the directory the daemon starts in), because it would widen
the surface every agent working in that repository gets; to widen the surface
for your own client, set `GORTEX_TOOLS` / `--tools` in the MCP client config
instead. The `.gortex.yaml` in the directory the daemon starts in is not
operator config: it never sets the server-wide policy. A repository's limits are read when it is tracked or reindexed, or on
`gortex daemon reload`; a newly committed narrowing applies after that. A
session opened in a parent directory that contains exactly one tracked
repository inherits that repository's limits; one containing several gets
none. Narrowing limits the repository's own sessions; it does not restrict
other sessions' access to its files. Your operator config
(`~/.gortex/.gortex.yaml` or `--config`) sets the preset, mode and allow list,
keeps its `deny` entries, and is the only config that pins the policy over
instruction profiles and client defaults. An `mcp.tools` block in the global
`~/.gortex/config.yaml` is operator config too; it sits under
`~/.gortex/.gortex.yaml` (that file's fields win, `deny` entries from both are
kept); an empty `mcp.tools: {}` block sets nothing and pins nothing:

> **Upgrading.** Earlier releases let a repository's `.gortex.yaml` set
> `mcp.tools.preset` / `mode` / `allow` freely. A repository that commits, for
> example, `preset: full`, `mode: defer` over a hiding policy, or an `allow`
> list now gets the operator's surface plus its `deny` entries. Move the widening to each client's MCP config, e.g.
> `"env": {"GORTEX_TOOLS": "full"}` on the `gortex mcp` server entry.

```yaml
# ~/.gortex/.gortex.yaml — operator config file
mcp:
  tools:
    preset: full          # compact | agent | core (default) | full | readonly | edit | nav
    mode: defer           # defer | hide
    allow: [find_files]   # add tools on top of the preset
    deny: [write_file]    # remove tools from the preset
```

```bash
# env (overrides config) — spec is "preset,+add,-remove"
export GORTEX_TOOLS="edit,+analyze,-write_file"
export GORTEX_TOOLS_MODE=hide

# CLI flags (override config; env still wins)
gortex mcp --tools edit --tools-mode hide
gortex daemon start --tools readonly      # propagates to the detached child
```

**Per-connection (client-driven) scoping.** The selectors above applied to `gortex daemon start` narrow the *whole daemon* for every client. To let one client pick its own surface while the daemon keeps serving the full set to everyone else, set `--tools` / `GORTEX_TOOLS` on that client's **`gortex mcp`** invocation — the stdio proxy filters just that connection's `tools/list` and blocks calls to tools outside the set. Because the filter applies from the first `tools/list`, it works on **every** MCP client (no `tools/list_changed` dependency).

```jsonc
// An MCP client config giving this client a minimal editing surface,
// against a daemon that still serves the full catalogue to others:
{
  "command": "gortex",
  "args": ["mcp", "--tools", "search_symbols,find_files,edit_file,verify_change"],
  // or: "args": ["mcp", "--tools", "edit"]  (a named preset)
  // or: "env": { "GORTEX_TOOLS": "readonly" }
}
```

A spec whose first token isn't a known preset (`search_symbols,find_files,…`) is an **explicit allow list** — exactly those tools — for experts who want to hand-pick the surface. A known preset followed by names (`edit,find_files`) keeps preset semantics plus the extra tools.

`tool_profile` reports the active `preset` / `preset_mode`, the narrowed `live` set, and a `categories{}` map grouping every tool into a functional family (nav / read / edit / analysis / review / pr / memory / overlay / subscription / enrich / workspace / admin) for prefix-style filtering.

**Prompt-injection screening.** Every tool call is screened by middleware that scans arguments and result text for injection patterns. On a hit it attaches a non-blocking `_meta.gortex_security` advisory — the call still succeeds and the result body is never mutated. Disable with `GORTEX_MCP_SANITIZE=0`.

**Unknown-option guard.** Tools published with a closed schema (`additionalProperties: false`) enforce it at dispatch. By default an unknown option still executes the call and the result carries an `_ignored_options` rider naming the unknown keys and the valid ones — the self-correct signal for a mistyped or hallucinated option (#597). `GORTEX_TOOL_ARG_GUARD=reject` upgrades that to a refusal before the handler runs; `GORTEX_TOOL_ARG_GUARD=0` / `false` / `off` / `no` disables enforcement. Response-shaping keys generic layers honor on any tool (`format`, `fields`, `max_bytes`, `max_tokens`, `cursor`) are always accepted. Facade tools keep open schemas, so their dispatcher applies the same guard per operation: `read(operation:"file", options:{line_range:…})` names `options.line_range` and lists the options `read.file` takes. `analyze`, `explore`, `review` and `ask` calls in the old flat shape, outside a facade session, are checked too. Aliases and legacy call shapes that reach the handler are accepted, `analyze` options are checked per kind, so `window_days` works on `hotspots` and is reported on `cycles` (`capabilities(domain:"analyze", operation:"<kind>", detail:"schema")` lists what a kind reads), and a value the operation fixes itself (`keep` on `change.simulate`) is reported when the caller asks for a different one. Unknown `search` fields, repository selectors and `target` / `to` selectors are refused in every mode.

## Core navigation

| Tool | Description |
|------|-------------|
| `graph_stats` | Node/edge counts by kind, language, per-repo stats, session token savings, and an `edge_identity_revisions` counter (edges re-keyed when their provenance changed) |
| `search_symbols` | Find symbols by name (replaces Grep). Inline `kind:`/`flavor:`/`lang:`/`path:` field clauses (also a top-level `flavor` param) + `query_class` / `max_per_file` tuning; accepts `repo`, `project`, `ref`, `scope` params. `flavor:` filters type nodes by their structural shape — `class`/`struct`/`enum`/`interface`/`trait`/`protocol`/`object`/`record`/`type_alias`/`newtype`/`message`/`service`/`table`/`view`/`module`/… — with `flavor:component` spanning every UI component (React / Vue / Svelte / SwiftUI / Compose / Flutter / Angular / …); a `kind:class`-style value that is only a flavor routes to this filter automatically. `corpus: code\|docs\|all` selects the corpus (`docs` has its own retrieval channel + prose-tuned ranking); `vocab_anchored: true` constrains LLM expansion to the repo's own vocabulary; a zero-result identifier query is auto-decomposed into leaf terms (`decomposed: true`) |
| `search_text` | Trigram-accelerated literal (or `regexp: true`) code search across the repo — the alt grep backbone. Returns file/line/text rows with enclosing symbols when available. `path` takes a repository-relative path or an absolute path inside a tracked repository, as in `search_symbols`, `find_files` and `smart_context`; an absolute path in another checkout of the repository (a linked worktree, or the primary checkout when the request searches a worktree) is refused with the `view` that selects it. Exact `git_ref` views use the [bounded literal scan](#literal-search-on-a-git-ref). |
| `find_files` | Find source files by **name** — the file-name counterpart of `search_symbols`. `query` (basename/path substring, ranked exact > prefix > substring) and/or `glob` (e.g. `internal/**/*_test.go`), with optional `fuzzy` subsequence matching and `path` / `repo` scoping. File nodes are excluded from the symbol index, so `search_symbols kind:file` cannot return them — use this |
| `winnow_symbols` | Structured constraint-chain retrieval — `kind`, `language`, `community`, `path_prefix`, `min_fan_in`, `min_fan_out`, `min_churn`, `text_match` with per-axis score contributions |
| `get_symbol` | Symbol location and signature (replaces Read). Accepts `repo`, `project`, `ref` params |
| `get_file_summary` | All symbols and imports in a file. Accepts `repo`, `project`, `ref`, `max_bytes` / `max_tokens` budget caps |
| `get_editing_context` | **Primary pre-edit tool** — symbols, signatures, callers, callees. Accepts `max_bytes` / `max_tokens` budget caps; `compress_bodies` stubs bodies, and `fidelity_globs` (e.g. `internal/**:full,*_test.go:omit,vendor/**:compress`) sets a per-glob full/compress/omit tier |
| `get_repo_outline` | Narrative single-call repo overview — top languages, communities, hotspots, most-imported files, entry points |
| `plan_turn` | Opening-move router — returns ranked next calls with pre-filled args for a task description (~200 tokens) |

Under full ACK, `search_symbols` can retry once before ranking when the serving store proves an equivalent retirement of the superseded projection. It still returns the typed, retriable `projection_superseded` refusal when that proof is missing or the retry budget expires. Local ACK and pinned or editor-overlay searches do not take this retry.

### Literal search on a Git ref

For Git LFS files, the scan searches the committed pointer text. It does not fetch LFS objects.

Use `search(operation:"text", query:"needle", view:{kind:"git_ref", graph_id:"…", value:"refs/remotes/origin/topic"})` to search indexed files in an exact committed view. The server lists the files of the selected tree, not of any working copy, and applies the index's exclude, language, `max_file_size` and content limits; per-directory ignore files are not consulted. It scans them with the same decoding, binary exclusion and redaction as a source scan. A file over the per-file or remaining byte bound is skipped, and a cancelled or timed-out scan returns the matches found so far; both mark the response `incomplete`. Repository and path filters apply before the result limit. The response identifies the resolved commit and tree. It does not include files granted from disk, working-copy edits or enclosing symbols.

This scan can read up to 20,000 files or 128 MiB, with a 64 MiB ceiling per file. If the scan reaches a file, byte or result bound, the response includes `incomplete: true` and `count_is_exact: false`. Narrow the path and retry. The view still lacks the trigram index, so requesting `require_complete`, requiring the `search.text` capability, or using a regular expression still returns a capability error. Commit selectors and fallback views remain unsupported.

## Graph traversal

| Tool | Description |
|------|-------------|
| `get_dependencies` | What a symbol depends on |
| `get_dependents` | What depends on a symbol (blast radius) |
| `get_call_chain` | Forward call graph. Accepts `max_bytes` / `max_tokens` budget caps |
| `get_callers` | Reverse call graph. Defaults to adaptive evidence selection decided independently per callee: resolved and inferred callers stay strongest first, known name-only callers are hidden and counted (`heuristic_suppressed`, `text_matched_suppressed`) when that callee also has inferred or stronger evidence, and unstamped legacy bindings stay last with `origin_unstamped:true`; explicit `min_tier` bypasses selection. `name_only_candidates` reports scoped unbound call sites exactly, and `min_tier:"text_matched"` expands up to 200 projected rows (`name_only:true`) while `total_edges` counts every eligible match. Carries a `caveat` whenever the answer must not be taken at face value, so a pre-edit safety check isn't silently disarmed: `likely_unused` (indexed, nothing uses it), `possible_extraction_gap` (no edges at all — the extractor probably missed it), or `coverage_incomplete` (the only evidence is import-level, unresolved same-name candidates, or callers matched by name alone — including a populated caller list where *every* row is a known name-only match — or the daemon is still starting and has not linked everything yet) |
| `find_usages` | Every reference to a symbol. Defaults to adaptive evidence selection: resolved and inferred references stay strongest first; known `text_matched` rows are hidden and counted when inferred or stronger evidence exists; unstamped zero-confidence legacy bindings stay last with `origin_unstamped:true`. Responses report `heuristic_suppressed`, `text_matched_suppressed` (known-name-match subset), and exact `name_only_candidates`; `min_tier:"text_matched"` expands possible matches (projected rows marked `name_only:true`, capped at 200) and includes all eligible matches in `total_edges` / `usage_summary.n_refs`. Each usage carries its reference `context` (parameter_type / return_type / field / value / type / attribute / call); pass `context:` to filter (e.g. "where is this type used as a parameter?"). `return_usage:` filters by how a call consumes the result, and `flavor:` filters by where a usage originates — a type flavor resolves the usage's enclosing owner type ("usages from inside a struct"), and `flavor:component` keeps usages originating inside a UI component; each usage surfaces the resolved `from_type_flavor` / `from_ui_component`. `limit` caps rows (`0` = no page cap), `group_by:"file"` groups after global selection and capping, and `max_bytes` / `max_tokens` budget caps remain distinct from hidden matches. Carries the same `caveat` as `get_callers` — `likely_unused` / `possible_extraction_gap` / `coverage_incomplete`, the last also on a populated result whose every usage is a known name-only match |
| `find_implementations` | Types implementing an interface |
| `find_overrides` | Methods that override (children) or are overridden by (parents) a method — backed by `EdgeOverrides` |
| `get_class_hierarchy` | Multi-hop inheritance subgraph around a type, interface, or method. Walks `EdgeExtends` + `EdgeImplements` + `EdgeComposes` (type nodes) and `EdgeOverrides` (method nodes); `direction` ∈ up / down / both, `include_methods` pulls members + their override chain |
| `get_cluster` | Bidirectional neighborhood |

**Usage/caller evidence semantics.** Adaptive selection runs after scope, test, context, return-usage, flavor and speculative filters, and before the page cut. Default results retain `lsp_resolved` / `lsp_dispatch` / `ast_resolved` / `ast_inferred` rows strongest first. Known `text_matched` rows are hidden only when the eligible set has inferred or stronger evidence; unbound placeholders are counted as `name_only_candidates` and expanded only on explicit `min_tier:"text_matched"`. Unstamped zero-confidence bindings are indeterminate: legacy ones, and links to one of several functions with the same name in the caller's file or folder, for example a C function that a header declares and a .c file defines, overloads, or a package and its external tests. They survive, sort last, carry `origin_unstamped:true`, never trigger the all-name-match warning, and are not counted as known name matches. An explicit `min_tier` bypasses adaptive selection (`ast_resolved` = confirmed only, `ast_inferred` adds type inference, `text_matched` adds known name matches and projected candidates), and an explicit floor that empties an otherwise eligible set carries `tier_filtered`. Hidden rows are omitted from `edges`, `nodes` and compact/diagram output; counts are reported (`heuristic_suppressed`, with `text_matched_suppressed` as the known-name-match subset, never summed as two totals). For `get_callers` the adaptive decision is per callee and `heuristic_suppressed` includes callers disconnected by a suppressed direct edge; callers reachable through another retained branch survive. `name_only_candidates` counts distinct scoped unbound places (calls; for `find_usages` also reads and writes, for a field or method only those on an object such as `x.name`; each row's `kind` says which; TypeScript records only the first read and the first write of a name per function, and Go records a field read only in call arguments, in struct literals and after `return`) independent of row filters and stays exact past the 200-row projection cap; a candidate cut marks `truncated:true`, while `limit:0` removes only the usage page cap. Explicit expansion computes `total_edges` and `usage_summary.n_refs` from selected bound rows plus all eligible matched candidates, not just the projected 200. `suppression_caveat` says in one sentence how many rows are hidden and how to get them, and warns when the target file is pending re-enrichment. `get_callers` emits `seed_id`; federation uses it to avoid merging different canonical symbols matched from one bare request. Federation reapplies the shared policy to the union, treats missing provenance as unknown (neither suppressed nor suppressing), lets known evidence win duplicate-site deduplication, and reports merged suppression/candidate counts as maximum observed source counts with `counts_lower_bound:true` when peer identities cannot be reconciled. Mixed-version federation preserves missing provenance as unknown. Older peers that already backfilled an unstamped edge to `text_matched` without transmitting `origin_unstamped` cannot be distinguished from explicit name matches. Such rows may still be adaptively suppressed during merge. Upgrade all peers for consistent provenance handling.

## Search & traversal extensions

| Tool | Description |
|------|-------------|
| `find_declaration` | Use-site → declaration resolver. Accepts a literal substring or (with `regex: true`) a regex matching a use site like `fooBar(`; returns the declaration node plus the matching use locations. Trigram-prefiltered. Optional `path_prefix` / `kind` filters |
| `walk_graph` | Token-budgeted free-form graph traversal — walks arbitrary `edge_kinds` (CSV) outward / inward / both from a starting symbol; auto-stops at `token_budget`. Surfaces `budget_hit` / `stopped_at_depth` on the response. `community` (ID or label) confines the walk to a detected community |
| `context_closure` | Dependency-closure context selection — given a set of seed files / symbols, walks the transitive import / dependency closure and packs it under one `token_budget` (reusing the graded-manifest tiers), ranked by graph distance from the nearest seed or, with `rank: "proximity"`, by seeded random-walk proximity |
| `graph_query` | Ad-hoc graph-query escape hatch — small read-only DSL with `nodes` / `traverse` / `filter` stages joined by `\|`, e.g. `nodes kind=interface name~Handler \| traverse implements in \| filter path=internal/mcp/`. Bounded by `limit` and a five-stage cap |
| `nav` | Per-session symbol cursor — verb-dispatched via `action`: `goto` / `into` (a callee) / `up` (a caller) / `sibling` / `back` / `where` / `read`. Adjacency preview rides on every response; the cursor lives in session state and resets on disconnect |

## Dataflow (CPG-lite)

| Tool | Description |
|------|-------------|
| `flow_between` | Ranked dataflow paths between two symbols — walks `value_flow` / `arg_of` / `returns_to` edges |
| `taint_paths` | Pattern-driven source→sink dataflow sweep for security and architecture audits |

## Structural search

| Tool | Description |
|------|-------------|
| `search_ast` | Cross-language structural search by AST shape — raw tree-sitter S-expression `pattern` or a bundled `detector` (e.g. `sql-string-concat`, `weak-crypto`, `hardcoded-secret`) |

## Diagnostics & code actions

Wired across every running language server (gopls, tsserver, pyright, rust-analyzer, …). Server-driven capability registration via `client/registerCapability` / `client/unregisterCapability` is honoured live, so servers (jdtls, tsserver, rust-analyzer) that announce features *after* `initialize` no longer return empty results.

| Tool | Description |
|------|-------------|
| `subscribe_diagnostics` | Opt the session into push `notifications/diagnostics`; initial state replays immediately, deltas thereafter. Filter by `min_severity` / `path_prefix` |
| `unsubscribe_diagnostics` | Opt back out — idempotent, fires automatically on session disconnect |
| `get_diagnostics` | Latest stored diagnostics for a file; `wait: true` blocks on the first publish |
| `get_code_actions` | LSP code actions (quickfix / organizeImports / refactor / source) at a file location |
| `apply_code_action` | Apply a single code action to disk — atomic temp+rename |
| `fix_all_in_file` | Loop codeAction → apply → re-collect until convergence over the whole file |

## Proactive notifications

Four additional push channels modeled on `subscribe_diagnostics` — per-session opt-in, delta-filtered, initial replay, auto-cleanup on disconnect.

| Tool | Description |
|------|-------------|
| `subscribe_workspace_readiness` | `notifications/workspace_readiness` — daemon warmup phase transitions (snapshot_loaded → parallel_parse → deferred_passes_all → global_resolve → end_batch → watcher_started → ready), plus one `{event:"repo_state", repo, repo_path, state:"ready"}` event each time a configured repository registers. Last-known phase replayed to late subscribers. A graph tool *called during warmup* does not need this subscription to cope: for a session whose repository is already registered it returns an in-band `warming` block plus best-effort partial results; for a session whose repository warmup has not registered yet it returns `repo_loading` (see [Startup states](#startup-states)) |
| `unsubscribe_workspace_readiness` | Opt back out — idempotent |
| `subscribe_daemon_health` | `notifications/daemon_health` — periodic ticker (default 15 s, `interval_ms` clamped to 1 s..5 min) snapshots uptime, alloc/sys/heap, num_goroutine, num_gc, tracked_repos, sessions, lsp_alive, graph nodes/edges, live checkout `coordinators`, the process-wide SQLite page cache (`sqlite_page_cache_bytes`, `sqlite_page_cache_peak_bytes`) and the OS view of the process: resident set (`rss_bytes`, `rss_peak_bytes`), Linux proportional set (`pss_bytes`, `pss_file_bytes`), macOS physical footprint (`footprint_bytes`, `footprint_peak_bytes`); an OS figure is omitted where the platform has no reader. Ticker only runs while ≥1 subscriber is attached |
| `unsubscribe_daemon_health` | Opt back out — idempotent |
| `subscribe_stale_refs` | `notifications/stale_refs` — per-session intersect of watcher symbol-change events against the session's viewed/modified working set. Fires only when a change actually touches what *this* session has consumed |
| `unsubscribe_stale_refs` | Opt back out — idempotent |
| `subscribe_graph_invalidated` | `notifications/graph_invalidated` — coarse "the graph was rebuilt, drop cached results" signal. `{node_count, edge_count, reason, ts}`; unfiltered |
| `unsubscribe_graph_invalidated` | Opt back out — idempotent |

## Startup states

After a daemon start, a repository is served once warmup registers it, which on a large store is minutes after the socket accepts connections. Until then a session whose working directory is inside a configured repository (or above one, or in a linked worktree of one) is neither tracked nor untracked, and gets its own answers:

| State | When | `tools/call` | `initialize` instructions |
|---|---|---|---|
| loading | configured, warmup job queued or running (or a background retry attempt is in flight) | `repo_loading`, `retryable:true`, with `phase`, `percent`, `repo`, `repo_path` | a LOADING preamble ahead of the ordinary instructions |
| rebuilding | configured, warmup is running a whole-repo re-track (forced, high churn, or resuming an interrupted one) | `repo_rebuilding`, `retryable:true`, with this repository's own `phase`, `percent`, `files_done`, `files_total` | a LOADING preamble with the rebuild's progress |
| prefix collision | the configured root's prefix belongs to another root | `prefix_collision`, `retryable:false`, with `prefix`, `owner_path`, `owner_state` | owner-specific naming guidance (never retried automatically; native reads allowed) |
| failed | the warmup job ended without registering it | `repo_unavailable`, `retryable:false`, with `reason` | failure reason, native-read allowance, and whether background retries are still scheduled |
| missing | the configured path does not exist | `repo_unavailable`, `retryable:false` | restore-or-untrack guidance and native-read allowance (retried once the path returns) |
| ready | registered | served normally | ordinary |

While loading or unavailable, `index_health` (also `workspace(operation:"index")`), `explain_view`, `capabilities`, `tools_search` and the `subscribe_*` / `unsubscribe_*` tools answer; `index_health` lists only the caller's repository. While loading, `workspace(operation:"repos")` answers too, with the caller's repository and its load state under `loading`. `track_repository`, `index_repository` and `workspace_admin(operation:"track")` for a loading repository answer `{status:"already_configured", state:"loading"}`; once its load has failed they run normally for manual repair. Every other tool call, `resources/read` and `prompts/get` returns `repo_loading` (`repo_rebuilding` while rebuilding) or `repo_unavailable` / `prefix_collision` (while failed, missing, or colliding), and mutations stay refused.

For failed or missing configured repositories (prefix collisions excepted), the daemon runs a background retry loop after warmup: transient causes (WAL pressure and missing paths once the directory exists again) retry on a growing backoff schedule (`5s`, `15s`, `30s`, `60s`, `2m`, `5m`, `10m`), while other failures stop after 3 attempts (and a panicked load stops immediately). Removing the repository from configuration stops retrying it. While an attempt is running, the repository temporarily moves back to `loading` (tools return `repo_loading` and new sessions get the LOADING preamble) before ending `ready` or returning to `repo_unavailable`; once retries stop, the guidance no longer promises another automatic retry.

Tools start working **in place** when the repository registers: no reconnect is needed. The session's cached scope is dropped at registration, and a session whose `initialize` reported the repository as loading receives one `notifications/message` saying it is ready. A directory outside every configured repository still gets `repo_not_tracked`. The control-socket probe that hooks and the CLI pre-flight read reports the same per-repository `state` (`loading`, `ready`, `failed`, `missing`, `prefix_collision`), the hook lets native Read/Grep/Edit through for `loading`, `failed`, `missing`, and `prefix_collision` repositories instead of denying them (never trapping an agent with both graph tools and native reads refused), and the CLI maps `repo_loading` to "the daemon is still loading <repo>" (and `repo_rebuilding` to "the daemon is rebuilding <repo>"): on a terminal it waits up to `--loading-wait` (default 30 s), otherwise it exits with code 75 (`EX_TEMPFAIL`).

A known prefix collision takes precedence over loading guidance: re-tracking
that configured root returns `prefix_collision`, never `already_configured`.
Use `name` for a new root, or edit the configured root's `name` and reload.
`owner_state` is `present`, `missing` or `unknown`; only `missing` suggests
inspecting an untrack of the owner.

`track_repository` may answer `accepted` while its detached initial index
continues. Its final outcome is retained for ten minutes under the canonical
root and the request's `name`, `as_worktree` and `force` options. A retry reads
that outcome without starting another index. Collision outcomes are errors with
structured `error_code: prefix_collision`, `prefix`, `owner_path` and
`owner_state` fields. Changing the options, configured ownership or live owner
invalidates reuse, so choosing a different name can repair the request. Native
file reads and edits remain available while a collision prevents graph access.

From an agent session, `track_repository` and `workspace_admin(operation:"track")`
accept only the root of a real git work tree, never your home directory or a
filesystem root, and refuse `force`. Ancestors of home, hidden directories
under home and system trees are refused too, except for the work tree that
contains the session's own working directory. An agent-session refusal comes back before
any indexing starts and names the `gortex track <path>` command an operator
can run instead; see
[Roots that cannot be tracked](multi-repo.md#roots-that-cannot-be-tracked).

## Request lifetime (why a call can never hang)

Every tool call and resource read is bounded, on every transport. A request that
overruns its budget is **abandoned**: the client gets a terminal, structured
error so the session keeps serving later requests. The handler itself can keep running — it may be inside a
store call that cannot be interrupted — so treat any side effect of an abandoned
call as *unknown* and re-read before assuming it did or did not land.

| Layer | Bound | Knob |
|---|---|---|
| Tool call / resource read / prompt fetch (all transports) | 60 s | `GORTEX_MCP_TOOL_TIMEOUT` (Go duration; `off` disables) |
| Long-budget tool call (see [Long tool calls](#long-tool-calls)), all transports and the daemon socket | 15 min, never shorter than the default bound | `GORTEX_MCP_LONG_TOOL_TIMEOUT` (Go duration; `off` disables) |
| Daemon socket, per JSON-RPC request | 60 s, terminal `-32001` (long-budget tool calls get the long bound; `deadline_ms` reports the request's own bound) | — |
| Daemon socket and HTTP `/mcp`, shared concurrent dispatches | Twice the visible CPU count, at least 8 and at most 16 | `GORTEX_MCP_MAX_CONCURRENT_DISPATCHES` (max 64) |
| Daemon socket and HTTP `/mcp`, tool dispatch queue wait | Up to 5 s, clamped to the request deadline minus 100 ms; terminal `-32002` includes `queue_wait_ms` and `retry_after_ms` | `GORTEX_MCP_DISPATCH_QUEUE_WAIT` (Go duration, max 30 s; `0`/`off` restores the instant refusal) |
| Control RPC (`daemon status` / `search_symbols` / `proxy`) | 30 s, terminal `timeout` | — |
| Control RPC (`shutdown`) | unbounded on the daemon — the store flush precedes the ack. `gortex daemon stop` bounds its own wait at 30 s, then watches the process for up to 2 min and force-kills | — |
| Control RPC (`track` / `untrack` / `reload` / `enrich_*`) | unbounded by design | — |

MCP tool calls to the daemon, over its socket or `/mcp`, share three admission
lanes. REST `/v1/tools/<name>` calls run their handlers directly and are not
admitted through these lanes. Mutating calls have two reserved slots and can
also use free shared slots. A dry-run rename (`rename_symbol` or `refactor`
`rename` with `dry_run: true`) writes nothing and is admitted as a fast read;
a rename that writes stays mutating. Slow calls (`outline`, `dead_code`,
analysis, and the `ask` research agent, which makes up to 16 model calls)
hold at most two slots; other calls use the fast lane. A long-budget
mutating call (see [Long tool calls](#long-tool-calls)) is admitted only
from capacity that non-mutating calls could also use, so long-running writes
never occupy the two slots reserved for edits. Free slots
serve queued mutating calls first, then fast, then slow, with one bound: while
a queued slow call has room in the slow lane, at most four grants in a row go
to the other lanes before the slow lane takes the next one. That turn never
uses the two reserved mutation slots, so writes keep their reservation and a
flood of writes and fast reads cannot starve the slow lane. Sessions take turns
within each lane; a session holding four slots yields to another waiting
session. For small cap overrides, the reservation is `min(2, cap-1)` and the
slow limit is `min(2, cap-reservation)`, so cap 1 remains usable.

Each lane permits at most 16× the total dispatch cap to wait. Queue time counts
against the request timeout, leaving 100 ms for a refusal to reach the client.
Busy replies are retryable and include `retry_after_ms`, estimated from the
lane's observed drain rate and clamped to 100–5,000 ms (1 s before observations).
An edit that waits for graph publication returns mutation capacity before
entering the slow lane, and stops queueing for it once publication lands: a
finished publication never waits for a slot. If slow admission fails after the
disk commit, the edit returns its pending receipt instead of a retryable busy
refusal.

Cancellation returns logical lane capacity within 100 ms while the process
has room in its four-handler draining allowance. Abandoned handlers, including
inner tool handlers whose middleware has already returned, stay counted until
they actually return. When all four drains are occupied, further cancelled
handlers remain capacity-charged; physical dispatcher work stays bounded by
the configured cap plus four. Initialization (`initialize` or `server/discover`)
and notifications share total capacity but are exempt from tool reservations;
notifications wait without a queue budget. `notifications/cancelled` takes no
slot on either transport, so a full pool cannot hold back the cancellation that
frees it. `subscriptions/listen` stays unbounded and consumes no dispatch slot.

Daemon status exposes `mcp_dispatch`: lane in-flight, queued, draining and
cancelled-but-held counts, refusals, reserved-slot use and queue-wait histograms
for admitted, refused and cancelled calls. Histogram buckets are disjoint
upper bounds in milliseconds and include zero-wait admissions. The metrics
surface reports the corresponding `views_mcp_dispatch_*` series without
session or request identifiers.

The handler bound fires just inside any deadline the transport already imposed,
so the client receives the tool-shaped diagnosis rather than an opaque transport
timeout. Track / reload / enrichment are deliberately left unbounded: they are
long by design, and a user who starts one is waiting on purpose. Shutdown is
unbounded for a different reason — abandoning a half-done store flush is worse
than a slow stop — so the *command* carries the bound instead.

`GORTEX_MCP_TOOL_TIMEOUT` is read in the server's own process, so set it in the
**daemon's** environment (or, when embedded fallback is enabled, the `gortex mcp` process),
not in the MCP client's config. It can always tighten the bound. It can only
*raise* it past 60 s on the embedded stdio server and Streamable HTTP — on the
daemon socket the per-request lifetime is a hard 60 s that clamps it. Tools
that legitimately run longer than a minute have their own budget instead; see
below.

### Long tool calls

Some tools are long by construction: they index, scan the whole graph, or run
a model. They get a longer budget, the **long** class, on every transport and on
the daemon socket, so a host that moves long calls to the background gets the
chance to do so instead of seeing a timeout after a minute. Every other tool
keeps the default bound.

| Group | Tools |
|---|---|
| Index and enrichment | `index_repository`, `reindex_repository`, `enrich_churn`, `enrich_releases` |
| Checkout administration | `reconcile_checkouts`, `set_primary_checkout`, `untrack_repository` |
| Whole-graph generation and scans | `generate_wiki`, `generate_docs`, `export_graph`, `find_clones`, `run_inspections`, `audit_health` |
| Whole-graph `analyze` kinds | the kinds the expensive-analysis gate runs one at a time (`dead_code`, `cycles`, `hotspots`, `clusters`, `bottlenecks`, `pagerank`, …) plus `sast`, `hygiene`, `review`, `domain`, `health_score` |
| Model loops | `ask`, `critique_review`; `search_symbols` with `assist: "deep"`; `review`, `review_pack` and `triage_prs` with `use_llm: true` |

Facade operations use the budget of the legacy tool they run. Examples
include `workspace_admin` with `operation: "reindex"` and `analyze` with
`kind: "inspections"`. Native `analyze` operations use their own kind.

`track_repository` keeps the default bound: its first index goes on after the
call, which answers `accepted` shortly before the bound. A call that the daemon
passes on to another server also ends after 60 s, whatever its class.

`GORTEX_MCP_LONG_TOOL_TIMEOUT` sets the long bound (default `15m`). Like
`GORTEX_MCP_TOOL_TIMEOUT`, it is read by the daemon itself, so it belongs in
the daemon's environment: the shell that runs `gortex daemon start`, or the
environment of the `gortex mcp` process that auto-starts the daemon (an
already-running daemon ignores a later client's value). `gortex daemon
install-service` writes it into the service unit when it is set, since a
supervised daemon otherwise starts without it. `off` removes the bound for long
calls: an operator choice for slow machines, at the cost of a wedged long call
never being abandoned. The long bound is never shorter than the default bound.
`GORTEX_MCP_TOOL_TIMEOUT=off` disables the handler deadline. The daemon
socket still enforces its separate request budget.

Hosts with a fixed transport timeout below the long bound (some cap a call at
5 minutes) cut a long call off themselves; set the long bound under that limit
for such hosts.

**Progress.** When the request carries `_meta.progressToken`, a long call
sends `notifications/progress` at least every 7.5 s: the indexing, clone and
resolver stages report as they go, `ask` reports each agent step, `generate_wiki`
and `run_inspections` report their stages, and a heartbeat repeats the last
stage with the elapsed time when a handler has nothing new to say. Progress
keeps the host's idle timer alive and gives the user a status line. Nothing is
sent after the call has returned.

**Latency per tool.** Every tool call writes one row to the query log
(`query-log.jsonl` under the cache directory; `GORTEX_QUERY_LOG`,
`GORTEX_QUERY_LOG_DISABLE`) with `duration_ms`, `outcome` (`ok`, `error`,
`timeout`, `abandoned` when the client or the transport gave up first,
`refused` when admission turned the call away) and `budget` (`default` or
`long`) with `budget_ms`. Calls the daemon ends before any handler runs are
recorded too. `analyze` with `kind: "retrieval_log"` adds a `tools` table:
per-tool count, p50, p95 and max latency, and outcome counts, keyed by the
canonical tool (and by kind for `analyze`).

## Coding workflow

| Tool | Description |
|------|-------------|
| `get_symbol_source` | Source code of a single symbol (80% fewer tokens than Read). Returns `tokens_saved` per call. `compress_bodies` stubs bodies (with an optional `keep` subset); `max_lines` salience-truncates to a control-flow skeleton |
| `batch_symbols` | Multiple symbols with source and a capped 1-hop callers/callees sample (`callers_truncated` / `callees_truncated` mark a cut; full neighbourhood is `get_callers` / `get_call_chain`) |
| `find_import_path` | Correct import path for a symbol |
| `explain_change_impact` | `change.impact` counts distinct dependents outside the selected symbols. Direct means depth 1, indirect means depths 2 and 3. Module-level calls count as `file` entries. A verified parameter type counts its enclosing callable once. A plausible signature with one visible owner lists it at the type-use depth with `inferred_parameter_type: true` and `confidence_label: INFERRED`. These rows count toward `total_affected` and `inferred_count` before paging, but do not raise risk, supply test coverage or lead to more callers. `unverified_parameter_type` is informational, not a lower bound on its own. `complete` describes the search, not certainty about every binding. Aliases with no resolved edge can still be missed. Locals, parameters and value producers are not dependents merely because their values flow into a function. Target the enclosing declaration for impact or use `trace.flow` to inspect bindings. |
| `change_contract` | Symbol, range and diff inputs share one 3 s reach lookup, with a scan allowance of 5,000 rows per distinct declaration (50,000 total at most). If only the 50-result limit per depth is reached, narrow the request rather than retrying the same batch. The impact phase gets up to about 3.5 s, leaving the rest of the request deadline for guards and the response. A cut-short walk sets `blast.lower_bound` and adds an `impact_incomplete` warning; a blocking guard still takes precedence. A save affecting one of several repositories can limit the whole batch; stores with detached reads can still report callers during the save. Unresolved recent edits also set `blast.pending` and `blast.lower_bound`; pending alone is informational. With `risk_gate` enabled, review and acknowledge each load-bearing symbol and each symbol that a bounded caller scan or a failed published PageRank query could not clear (`ack:true` with the reviewed `symbols`). An unpublished PageRank generation is optional. A fresh acknowledgement preserves any evidence warning and clears only that symbol's gate. It cannot override a failed caller read or another blocking guard. |
| `get_recent_changes` | Files/symbols changed since timestamp. Rows are clamped to the session workspace and narrowed further by `repo`/`project`/`scope`; each multi-repo row names its `repo` |
| `edit_symbol` | Edit a symbol's source directly by ID — no Read needed. Line-ending tolerant: an LF-authored `old_source` matches a CRLF file (and vice versa) and the replacement adopts the file's endings (`eol_normalized: true` rides on the response). Optional `base_sha` content-hash guard refuses the write when the on-disk SHA has drifted; every success carries `new_sha` so the next edit can pipeline without re-reading |
| `edit_file` | Edit any file (markdown, config, spec, template, source) by exact string replacement — accepts absolute paths or repo-rooted paths. Line-ending tolerant: an LF-authored `old_string` matches a CRLF file (and vice versa) and the replacement is written with the file's own endings (`eol_normalized: true` rides on the response). Same `base_sha` / `new_sha` drift guard. Kills Read-before-Edit for files not in the graph |
| `write_file` | Create or overwrite any file — atomic temp+rename, re-indexes on write. Same `base_sha` / `new_sha` drift guard |
| `mutation_status` | What a file mutation actually did, after the fact. Reports `disk_status` (`committed` / `not_applied` / `failed` / `in_flight`) separately from `graph_status` (`fresh` / `pending` / `stale` / `failed` / `superseded`), selected by `receipt`, `mutation_id`, `path`, or a batch `transaction_id`. A batch can also report `graph_status=untracked`: replay the identical batch with the same ID to re-admit publication. Use it instead of retrying when an edit call was abandoned at its deadline |
| `rename_symbol` | Coordinated multi-file rename with all references — definition, graph usages, receiver lines, and test names that embed the old identifier. A C++ method also gets its in-class declaration (not a graph node), and a virtual method its whole override family; a C++ rename that cannot cover all of that (base method outside the graph, overloaded declaration, class not in the graph, a non-virtual method linked as an override of its namesake, a declaration or family site in a file still being reindexed) is refused. An out-of-line method of a lower-case class (`void my_class::run()`) is indexed as a free function, so its declaration is not renamed. Replacement is whole-identifier, so renaming `Get` leaves `GetUser` intact. Every target line is re-verified against disk and every affected file is parse-gated before anything is written, so the rename lands completely or is refused; `dry_run: true` returns the identical edit list without writing. Successful responses carry `status` (`applied` / `would_apply` / `no_edits`) plus per-file `bytes_written` / `new_sha` / `reindexed`. An existing unindexed target returns a structured `symbol_not_indexed` error only when the configured extractor anchors the requested declaration. Its `safe_fallback.request` is a guarded exact edit of that declaration line (`scope: declaration_only`); same-file and cross-file references remain explicitly unproven, and the refusal itself writes no bytes |
| `move_symbol` | Relocate a function / method / type / variable / const to another file. Cross-package moves rewrite every qualified reference, drop the source import, add the target import, synthesise the target file if missing. Go for now |
| `inline_symbol` | Replace every callsite of a trivial single-statement / single-expression callee with the body — refuses cleanly on defer, spawn, close-over-scope, multi-return, or side-effecting arg. `delete_after: true` removes the declaration. Go for now |
| `safe_delete_symbol` | Atomic dead-code removal with a graph-aware safety gate. A `cascade` parameter (`off` / `preview` / `apply`) drives a fixed-point orphan-propagation pass; cross-workspace and out-of-closure callers (and, by default, test-only callers) disqualify a candidate |
| `set_planning_mode` | Switch the session between a guaranteed no-writes planning phase and editing mode |
| `change_session` | One checked record of a code change: `validate` an existing diff in one call, or `begin` before editing and `finish` afterwards. Compact clients call it as `session(operation:"change")`; see [Checking a change](#checking-a-change) |
| `workflow` | Drive a phase-enforcement state machine (explore → implement → verify) — editing tools are gated until the implement phase |

### Symbol refactors versus whole-file lifecycle

`move_symbol` and `safe_delete_symbol` (the facade's `refactor move` / `refactor delete`) relocate or remove **one symbol**, selected by symbol ID. `move_symbol` supports Go and TypeScript/JavaScript ES modules; any other language is refused with an explicit unsupported-language error. In Go, a cross-package move rewrites every qualified reference and fixes the imports on both sides, while a same-package move leaves callers untouched. In TypeScript and JavaScript, the declaration moves with its comments, the imports it uses go with it, and every relative import and re-export of the name is pointed at the new file. An importer whose only load of the source was the rewritten statement keeps a bare import of the source in its place, so the source's side effects still run, in the same order. Likewise, when the moved code was the only user of an import in the source, the source keeps a bare import of that module in the statement's place, unless another import still loads it; `import type` statements are dropped. A `const`, `let`, class or enum moved into a file that already uses the name goes after that file's imports, so it is initialized before those uses. Default exports, CommonJS, `export *`, namespace imports of the name, imports through a path alias, a value import used only as a type, and moves that would create an import cycle between the two files are refused. So is a declaration that runs code when its module loads, and a move that would make a file load the target for the first time when the target runs code at load time or imports a module the source does not, and a TypeScript import only the moved code used whose bindings are used only as types, since whether it loads at runtime depends on compiler settings. A rewritten import joins or follows the file's first load of the target, and each rewritten file must load its modules in the same order as before, or the move is refused. An existing target may start importing a module only if that module is a relative file whose top-level code, and that of everything it loads, only declares things; for a package, import it in the target first. `safe_delete_symbol` works for any indexed language: it computes the referencing edges first and refuses the delete while any remain unless `force` is set, and `propagate` turns that refusal into a per-caller delete-and-patch plan. When a delete takes every statement of a Python block, such as the only method of a class, a `pass` line takes its place; `inserted` lists it, in the dry run too. In any language the parse gate reads, a delete that would add syntax errors to a file is refused before anything is deleted; so is one that would leave a Python decorator behind. A dry run reports the refusal as `commit_error`. Caller lines that `propagate` removed by then stay removed, and the response says `partial_failure`.

For a method, `safe_delete_symbol` also counts **possible uses**: calls of its name that are linked to nothing, in a file of the same language that is in the method's folder or imports something from there. They are listed as references of the kind `possible_use`, at most five of them, and `propagate` plans them as `manual`. Such a call can mean another method of that name, so look at it first; `force: true` deletes anyway. A cascade leaves a method with a possible use out. This protects many methods that are called without a link, but not all of them: a call in a file that does not import the method's package is not counted, and a call through an interface often has no such trace. It was measured on Go code. In languages whose imports the index does not link, only calls within the folder count.

A real (`dry_run:false`) `safe_delete_symbol`, `rename_symbol`, `inline_symbol`, or `move_symbol` to another package does not read references while the startup or a re-index could be hiding one. A move within one package is not checked. Every refusal below is the retriable `file_view_pending` error and writes nothing, so a retry is safe; a dry run answers from the graph as before.

- **Startup.** Until the daemon has resolved the references in and between the repositories, the call refuses at once with `reason:"references_unresolved"`, and `phase` and `percent` while they are known. If resolving them failed, the message says to retry later or restart the daemon. A dry run then carries `complete:false` and a `reference_count_note`: more places can appear. The call does not wait for the semantic enrichment that follows. `force` of `safe_delete_symbol` overrides this check, except for `cascade:"apply"`.
- **Whole-repository re-index.** While any repository is being rebuilt, the call refuses at once with `reason:"reindex_in_flight"` and `repositories` naming the ones in flight.
- **File re-index.** From the moment a re-index parks a file's incoming references until it has re-added the file's rows (one file, or a rename within one batch), a graph read can see the file half replaced. The call reads the references only while no file is in that window: it waits up to the relation wait (250 ms, or an earlier `wait_deadline`), and otherwise — or when such a window opens or closes before it writes — refuses with `reason:"reindex_in_flight"`.
- **References waiting to be bound again.** A re-index that changes a symbol (or replaces a Go module provider, or renames a JavaScript binding) parks the references bound to it on an unresolved placeholder until resolution binds them again, which for a watcher batch happens in a later catch-up. While a reference that was bound to the symbol, to a cascade member, or, for a C++ method rename, to any C++ method of that name, is still parked, the call refuses with `reason:"references_pending_rebind"`, the parked count, and up to 20 of the parked call sites. For this error only references that were bound to that symbol count; an unresolved call that merely shares its name can be a possible use instead (see above). The check also holds across a daemon restart that interrupts a re-index, because the parked edge keeps its previous target until resolution processes it. `force` of `safe_delete_symbol` overrides this check.

An edit that names its target by symbol can arrive while an earlier edit of the same file is still publishing, when the file on disk declares the symbol but the graph does not hold it yet.

- **`edit_symbol`, `move_symbol` and `batch_edit`'s `edit_symbol` op** resolve the target from the file's current contents and apply.
- **`rename_symbol`, `safe_delete_symbol` and `inline_symbol`** also need the symbol's references, which are not published yet. They refuse with the retriable `symbol_edit_pending` error. The first group returns it too when the current contents cannot be read that way.
- **The refusal writes nothing.** It names the earlier edit's `reindex_receipt` when one is known. In a batch, the failed item carries `error_code`, `retriable` and `reindex_receipt`, and the whole batch is aborted. Send it again with a new `transaction_id`: the same ID returns the aborted receipt.

A symbol that the file does not declare still gets the plain `symbol not found`.

On an automatic linked Git worktree, single-file `edit_symbol` (when called without `require_fresh`, `wait_deadline`, `require_complete`, non-source `capabilities`, editor buffer overlays, or `contract:` targets) verifies directly against the checkout's physical working copy instead of waiting on a pending worktree graph route:

- **Canonical IDs and physical-only lookup.** Responses return canonical repo-prefixed `file` paths and `symbol` IDs, and `symbol not found` on that physical path omits fuzzy graph ID suggestions.
- **Positional and embedded-script IDs.** Positional (`_L<n>`, `@<n>`, `@+<n>`, suffixed `doc:`), `#script:<line>`, and `TODO` symbol IDs remain editable when the indexed file bytes are unchanged, and fail closed with `symbol cannot be told apart from same-named declarations added or removed since the file was indexed` (or `symbol_edit_pending` when a pending receipt exists) once the file is cold or drifted on disk.
- **Replaced worktree root on dry run.** `dry_run: true` on an automatic worktree whose root directory was replaced refuses with `view_read_only: checkout root was replaced`.
- **Primary before-image guard.** `edit_symbol` commits on primary checkouts enforce the same pre-write before-image guard (`file changed since it was read — re-read and resubmit`, or `base_sha mismatch` when `base_sha` was supplied) as `edit_file` and `write_file`.
- **Pending baseline delta reason.** On the first physical worktree edit (`edit_file`, `write_file`, or `edit_symbol`) before a pending file projection exists for that path, `file_view.delta_reason` reports `"baseline_graph_pending"` instead of comparing against the primary checkout's graph.

`batch_edit`'s `move_file` and `delete_file` operate on a **whole file** of any language and rewrite nothing: no callers, no imports, no symbol analysis. They take a path selector, and source and destination must both resolve inside an indexed repository. A destination is never overwritten — an existing destination fails the transaction — and a symlink source or a destination path with any symlink component below the repository root is refused, so a lifecycle write cannot escape the repository. Optional `expected_sha256` pins the complete source bytes and fails the transaction on drift. The receipt records before/after digests per touched path, and a commit failure rolls every touched file back. Two batch paths that name one file are refused rather than given independent futures — a hard link, a case alias on a case-insensitive filesystem (which is what a case-only rename is), or a symlink and the file it points at. Two destinations that do not exist yet and whose names differ only by case or by Unicode normalisation (NFC versus NFD) — or that are the same name spelled through two paths to one directory — are refused on the same grounds, on every filesystem and even under a directory the batch would create: nothing on disk distinguishes them, so the batch cannot say which file was meant.

`dry_run: true` writes nothing and returns the resolved plan. A lifecycle entry carries `resolved_path` and `source_state`; a `move_file` entry adds `resolved_destination` and `destination_state`. A path state is `{exists, kind, git, ignored}` plus `sha256` on a source that is a regular file — a destination never carries a digest. `git` is `tracked` / `untracked` / `ignored` / `absent` / `unknown` (git unavailable, not a repository, timed out, or a path git refuses to answer for, such as one that crosses a symlinked directory). A content edit is reported only when its path aliases another path in the batch, and then carries `resolved_path` and its status and nothing else. A lifecycle precondition, the destination guard, or the aliasing rule reports `status: "conflict: …"` spelled exactly like the abort it predicts; an argument failure reports `status: "failed: …"` — including an `edit_symbol` item whose file cannot be located because the request has no resolvable root or reads a committed tree, which the real run would refuse the same way; and the top-level `conflicts` counts both. Content edits are not checked against disk until the locked commit, so an absent path, a directory, or an `old_string` that is not there still reports `planned`.

### Content hashes: five fields, five meanings

Several tools return a hash and none of them are interchangeable. Pick by what
you need to prove, not by which field is nearest.

| Field | Algorithm | Covers | Observed when |
|---|---|---|---|
| `base_sha` (request) | git blob SHA-1 | the full file the caller read earlier | — (a value you supply) |
| `new_sha` (response) | git blob SHA-1 | the bytes the tool was **about to** write | **before** the write |
| `content_sha256` (`read_file`) | SHA-256 | the full file on disk | during the read |
| `before_sha256` / `after_sha256` (mutations) | SHA-256 | the full file on disk, before and after | before / **after** the write |
| `etag` | SHA-256 of the response payload | the returned representation, not the file | as the response is built |

Two consequences worth internalising:

- **`new_sha` is a pipelining token, not physical evidence.** It is a git blob
  SHA-1 (`sha1("blob <len>\0" + data)`, the same value `git hash-object` prints)
  computed from the in-memory buffer *before* `AtomicWriteFile` runs. It is what
  you feed to the next call's `base_sha`. It is not a SHA-256, it is not read
  back from disk, and `dry_run` returns one for bytes that were never written.
- **`etag` is not a file hash.** It covers the JSON response — window, elision,
  redaction and all — so two reads of an unchanged file with different options
  carry different ETags.

To prove what is actually on disk, ask for it explicitly with
`physical_evidence: true` (see below). Anything else is a prediction or a
cache key.

### Disk-verified receipts (`physical_evidence`)

`read_file`, `edit_file`, `write_file` and `edit_symbol` accept
`physical_evidence: true` (with an optional `digest`, `sha256` only, which is
also the default). The read side returns `content_sha256` plus `hash_scope`,
`content_source`, `same_buffer_as_content` and `resolved_path`; the mutation
side returns `before_sha256` / `after_sha256` re-read from disk **after** the
atomic write, plus `resolved_path`, `byte_count` and `verified_at`. Both are
`hash_algorithm: sha256`, `hash_scope: full_file`, `content_source: disk`.

Contract details that matter for an evidence workflow:

- **The mutation digest is an observation, not a prediction.** The file is read
  back through the same hardened path `read_file` uses — non-regular files
  refused, symlink resolution recorded, repo-root confinement re-checked against
  the target that supplied the bytes.
- **A creating `write_file` reports `before_absent: true`** instead of a
  `before_sha256`, so "no prior bytes" is distinguishable from "not requested".
- **`dry_run` + `physical_evidence` is refused.** A dry run writes nothing, so
  there are no disk bytes to attest.
- **Evidence failure never fails the call.** If the read-back cannot be
  completed or confinement is violated, the write is still reported as applied
  and the response carries `evidence_error` with no digests — failing the call
  would invite a retry that applies the edit twice.
- **Secret-shaped config leaves are withheld.** `before_sha256` digests bytes
  the caller did not supply, so a `.env`-shaped file refuses the receipt (the
  edit itself still works). Read its digest with
  `read_file{allow_secrets: true}` if you genuinely need it.
- Multi-file mutations (`rename_symbol`, `batch_edit`) do not yet take the flag;
  `batch_edit`'s transaction journal carries its own `before_sha256` /
  `after_sha256`, computed from in-memory buffers for crash recovery — not a
  disk observation.

Whether the graph caught up with the write is a separate question, answered by
`graph_status` (and the `reindexed` / `reindex_pending` / `reindex_generation`
fields behind it) on every mutation response. Whether the write happened *at
all* is a third question — see the next section.

In a linked worktree, `graph_status=superseded` means the checkout changed
before the edit's graph refresh ran, usually because a newer edit replaced its
bytes. It is terminal but not a failure, so there is nothing to retry or repair.
When a newer edit of the same file is on record, `mutation_status` names its
receipt in `superseded_by`.

### Mutating tools and the transport deadline

A tool call is bounded (`GORTEX_MCP_TOOL_TIMEOUT`, default 60s). When a handler
outruns that budget the transport is released and the handler keeps running, so
a write can land *after* the client was answered. The single-file edit tools
make that observable instead of leaving it unknown:

- **Before the disk commit**, a cancelled request is refused and nothing is
  written. The response says `disk_status=not_applied` and retrying is safe.
- **After the disk commit**, the abandoned-call error names what landed —
  path, `new_sha`, and a receipt id — and carries a machine-readable
  `mutation_commit={...}` tail. Re-applying the edit would duplicate it.
- **Either way**, the receipt is queryable for 30 minutes with
  `mutation_status` (facade: `change` with `operation: "receipt"`), which
  reports the disk state and the graph-freshness state independently.
- `edit_file` / `write_file` / `edit_symbol` accept an optional `mutation_id`
  idempotency key. Retrying with the same key and the identical edit replays
  the original result without writing again; reusing it for a different edit is
  refused.

Successful single-file edit responses carry `disk_status`, `graph_status`, and
`mutation_receipt` alongside the existing `new_sha` / `reindexed` fields.

### Guarded batches on linked worktrees

A live automatic linked checkout can accept a batch of one or more
`edit_file` replacements even while its graph is building. Use the session's
checkout or select it explicitly. Both forms below describe the same request;
send **one** of them. Set `dry_run` to the boolean `true` to check paths and
plan order without reserving the transaction or testing the text matches.

```json
{"operation":"batch","changes":[{"op":"edit_file","path":"repo/api.go","old_string":"func Old()","new_string":"func New()"},{"op":"edit_file","path":"repo/use.go","old_string":"Old()","new_string":"New()"}],"options":{"transaction_id":"rename-api-1"}}
```

Legacy `batch_edit`:

```json
{"edits":[{"op":"edit_file","path":"repo/api.go","old_string":"func Old()","new_string":"func New()"},{"op":"edit_file","path":"repo/use.go","old_string":"Old()","new_string":"New()"}],"transaction_id":"rename-api-1"}
```

Every target must be an existing regular file in that checkout, with a stable
file identity. Absolute paths must start with the checkout root as Gortex
reports it: one that reaches the root through a symlink, such as `/tmp` for
`/private/tmp` on macOS, is refused. Repo-relative paths always work. Save
editor buffers first. Replacements on the same file run in input order. The
server checks the checkout, HEAD and original files before installation. Other
programs can see individual file replacements. If a failure interrupts
installation, recovery restores only files it can prove it installed. If HEAD
changes or a file no longer belongs to the transaction, recovery can report
`recovery_conflict` and leave partial changes and backups for manual
reconciliation. The receipt then says for each entry in `files` what the file
holds. `on_disk: new` files hold the intended change and `original` files were
not changed. `unknown` files hold neither, so something else wrote them: check
those before editing again. An operation is `applied` when all its files are
`new`, so a move that wrote its destination but kept its source is not.
`skipped` does not mean untouched: `on_disk` decides, for example when another
program overwrote the file after the operation wrote it.

Mixed, symbol and whole-file batches still need the routed view. Use
`require_fresh: true` to wait for the graph. A `wait_deadline`,
`require_complete: true` or a requested non-source capability also keeps the
batch on the routed path. Put `require_complete`, `required_capabilities` and
`optional_capabilities` at the top level, not inside `options`.

A reply such as `disk_status=committed graph_status=pending` means the files
are on disk. A file's `readback_exact` refers to its verified live projection,
not the whole graph. Check `change` with
`{"operation":"receipt","options":{"transaction_id":"rename-api-1"}}` in the same
checkout. If recovery is needed, resend the original request including the same
ID, item order and path spellings. Do not start a second transaction.

For `edit.batch` (legacy `batch_edit`), the optional `transaction_id` identifies
the durable transaction. The server allocates one if omitted and includes it in
the success or `batch_transaction={...}` deadline response. Supply the ID
before sending the edit if you need to recover from losing the entire reply.

If a linked worktree's route moves while its batch is being prepared, the batch
is refused with `view_read_only`, exactly as if it had moved before admission.
No file was changed and the transaction is not recorded, so send the identical
request again, with the same `transaction_id` if you set one.

Clients can request `commit_evidence: "v1"` or `commit_evidence: "v2"` on
`edit.batch` or `batch_edit`. Check the advertised enum first. Only the original committing
invocation receives `result._meta["gortex/commit_evidence"]`, even when graph
publication is pending. **A deadline response carries no evidence**, even if
the transaction subsequently commits. Previews, failures, rollback, status,
retries, replay, recovery and graph refresh never supply it.

The envelope shares `version`, `transaction_id`, `disk_status` and, for linked
worktrees, `checkout_id`, `checkout_incarnation` and `checkout_root` across its
`files`. Each changed file has its resolved absolute `path`, `before_sha256` and
`after_sha256` (empty for absence). No source text is returned in evidence.
`version` echoes the requested version. In v2, optional `graph_status` mirrors
the response at reply time. It is for display, not proof of the write.

- `replacements` lists actual execution order, one entry per occurrence, including
  `replace_all`. `edit_index` indexes the original request array from zero. `offset`
  is the zero-based byte position in the file at that step, after all preceding
  replacements; `inserted_bytes` is the replacement length in bytes.
- To reconstruct the original, verify the current disk digest, then walk each
  file's replacements backwards in memory. Check the inserted bytes against
  that request item's new text and substitute its old text. Verify the resulting
  before digest before attributing anything.
- A file that cannot be replayed gets a `reason` instead of partial replacements:
  `eol_normalized`, `whole_file` (including both sides of a move), `non_regular_file`,
  `replacement_limit` (1,024 occurrences per batch), or `missing_replacements`
  (the write committed but no replacement record was available). Skip these
  files unless you already have both verified images.

For exact matches both versions use the request bytes verbatim. Version 1
omits replacements for the entire file if any match needed line-ending
normalization. In v2, each such `edit_file` or `edit_symbol` occurrence has
an `eol` field. Exact occurrences never have it. To reverse a normalized match:

1. Replace CRLF with LF **once** in both request fragments, preserving lone CRs.
2. Restore each LF in the old fragment using `eol`: `lf` or `crlf` for a uniform
   removed span, or `mixed` with `crlf_mask`. Only mixed spans have a mask.
   Decode it as canonical padded standard Base64, one bit per LF, least
   significant bit first in each byte. A set bit means CRLF; clear means LF.
   The byte length is the LF count rounded up to whole bytes (eight LFs per
   byte). Unused high bits are zero.
3. Expand each LF in the new fragment to CRLF only if a strict majority of
   the removed span's line endings were CRLF. Ties use LF. Check these actual
   bytes against `inserted_bytes` and the file at `offset` before reversing.
   Different occurrences of `replace_all` can have different lengths.

If the original span cannot be reconstructed or the batch would exceed
64 KiB of decoded masks, v2 reports `reason: "eol_normalized"` for the whole
file instead of returning partial evidence.

Query the original checkout with `change` operation `receipt` and
`options.transaction_id`, or ask for batch status without edits. Neither lookup
writes files or admits publication. If the journal was interrupted or
`graph_status=untracked`, replay the identical edits under the same ID to
resume recovery or publication without repeating the source writes. Pending
publication is still tracked and can finish on its own. A `failed` publication
is terminal for that transaction; repair it separately with
`workspace_admin` operation `reindex`.

Once a batch commits, it can return `disk_status=committed` and
`graph_status=pending` even during daemon startup, before the watcher is ready.
For canonical batches, full ACK gives graph admission and publication a shared
wait budget, and local ACK does not wait for publication unless the request
sets `require_fresh`. A request that sets it uses the freshness deadline as
its budget. Checkout batches return after ticket admission without waiting
for publication. Files that another registered worktree owns are published by
that worktree's refresh, and the batch reports its result. Check the same
transaction ID for the final verdict; do not resend to make a pending batch
finish.

`physical_evidence` and `disk_status` answer different questions and compose:
the first attests *what bytes* are on disk, the second whether the write
happened at all. A call abandoned before its response returns no evidence block
— only the receipt — which is exactly when `disk_status` is the field you need.

### Source mutation acknowledgement policy

The daemon's startup configuration chooses when source edits acknowledge.
`local` is the default. It returns after the disk commit, exact file projection
when available, and watcher admission, typically within a few hundred
milliseconds. Cross-file relations (callers, usages, impact) for the edited
symbols publish in the background and can lag the reply by a few seconds.

`full` waits for the complete admitted patch, for up to the existing
three-second publication budget. Select it to restore the behaviour of releases
before v0.64.14:

```yaml
edit:
  ack: full
```

Both policies release source path locks before waiting; a graph failure never
reverses a disk commit. Invalid modes are rejected. This is daemon
configuration, not a tool argument, and the response's `ack_mode` records the
policy used for the operation.

To wait for fresh relations on a single call without changing the daemon
policy, send the existing request metadata `require_fresh:true` with
`freshness_scope:"relations"` (or `"file"` / `"derived"`) and an absolute
RFC3339 `wait_deadline`. The reply then returns once that tier is fresh or the
deadline passes, under either policy. Reads can do the same, or check
`graph_freshness` first (see [Publication tiers and freshness](#publication-tiers-and-freshness)).

Each committed source-file response adds `commit_seq`, the actual raw-byte
`content_sha256` when known, `readback_exact`, and `graph_status_hint`.
`file_view` is an object: `state`, `delta_state`, `counts`, `symbols`,
`truncated`, and `syntax_health`. Available counts include `before`, `after`,
`added`, `removed`, `changed`, and `total_changes`; they remain complete when
`symbols` displays only the first 20 deterministic changes. Each displayed row
has `change`, `id`, `kind`, `start_line`, `end_line`, and `signature`.
An unauthenticated prior symbol set yields an unavailable delta and null counts.
Syntax health is checked only when the acknowledgement's parse supplies an exact
verdict; unknown health has `checked:false` and null `errors`.

`readback_exact:true` requires that this write's projection is still live.
`tier_state.file` describes that physical file view independently of the
graph's `file_graph`, `relations`, and `derived` stages. A newer write or
invalidation can make a replay's file view unavailable or historical. Replays
and `mutation_status` refresh live receipt evidence without parsing or writing
again. Transactional batches retain journal authority and report per-file
`file_views`; restarting does not reconstruct an original process-local
projection sequence from the journal. Report default-local and explicit-full
measurements separately; changing the mode does not establish a latency target.

### Publication tiers and freshness

`readback_exact:true` means the written bytes can be used immediately; continue
without polling. Graph relations and derived analyses can publish later. Check
`graph_freshness` and `complete` (not `fresh` alone) before acting on callers,
usages, impact, or rename plans. Before a rename, deletion, or signature change,
send `require_fresh:true`, `freshness_scope:"relations"`, and an absolute
RFC3339 `wait_deadline`, and confirm that `graph_freshness` is `"fresh"` and
`complete` is not `false`. An answer with `complete:false` never reports
`fresh:true`; `fresh_reason` names the cause (`graph_<state>` such as
`graph_pending` or `graph_failed` when a non-fresh `graph_freshness` state is
present, or `incomplete_answer` when `complete:false` has no more specific
graph state).
`freshness_scope` accepts `file`, `relations`, and `derived` as request metadata;
it is intentionally absent from tool schemas. Text and declaration capability
scopes do not select a publication tier.

Pending or failed answers carry a visible tier line in text/TOON/compact output;
GCX preserves its `GCX1` header and places the line immediately after it. JSON
carries the same fields in its freshness block. An idle fresh answer gains no
fields. Never classify a symbol as dead while its file is pending.

When the graph lags, `read_file` and `read.file` report `content_freshness:"exact"`
in JSON `freshness` and text `_meta.freshness` for unmodified disk text, including
complete line windows. This excludes compressed or redacted text, editor buffers
and committed views. A changed mtime no longer marks that text `stale:true`. It sets
`graph_freshness:"pending"` if no publication tier already reports the lag.
Check `graph_freshness` and `complete` before relying on graph results.

`mutation_status` reads live `ack_at`, `file_graph_at`, `relations_at`, and
`derived_at` stamps when a watcher ticket or a linked checkout's publication
observed them. Missing stamps mean unobserved work. A linked checkout publishes
an edit's working-tree generation in one step: `file_graph_at` equals
`relations_at`, and the three graph stamps are equal only when `derived` is
fresh. Its `derived` tier means what the primary's does. It reads `partial`,
with no `derived_at`, when the publication still owes the edited files
deferred semantic enrichment or the edit's affected closure was truncated;
clone rows still to be recomputed do not make it partial. `partial` is
terminal on the receipt: it does not turn `fresh` when a later follow-up
lands. Every graph tier reads `failed` when its ticket ends without a
publication, or `superseded` when the checkout moved on first.
Unknown receipt or mutation IDs return `state:"lost"` immediately;
a lost receipt cannot certify freshness. After restart, relation queries remain
pending until the shared startup resolver has published; that startup pending
may name no files yet, and an empty pending set alone proves neither watcher
authority nor freshness. File reads still check current disk state. CLI verbs
print the freshness line on stderr; the persistent `--require-fresh` flag sets
`require_fresh` on the request and exits with code 4 when the requested tier
remains pending or failed. A raw `require_fresh:true` argument alone is
dispatch only — the server waits, but the CLI exit-4 policy applies only
under `--require-fresh`.

`mutation_status` also carries `tier_after_commit_ms`: for `file_graph`,
`relations` and `derived`, the milliseconds from the disk commit to that tier's
stamp, on the daemon's clock, or `null` while the tier is unpublished. It is
the daemon-side publication latency of the edit, read beside the latency a
caller observes, not a replacement for it. While `graph_status` is pending, the
receipt's `repository_lane` names what holds the mutation lane of the edit's
repository (holder kind, since, held time), the callers queued for it, and the
topology gates the holder takes. Daemon status (`repository_lanes`,
`reach_topology`) and `index_health` (`repository_lanes`) report the same
lanes, with past tenures in daemon status.

For a queued `move_symbol`, check `graph_status` and `graph_status_terminal`
on the `physical_commit` of each `move_file_observation`. Both files can be
`fresh` without `shared_owner_accounting_v1`. This proof requires a single
timer and a direct run of the original set by the primary watcher, with no
retries. The daemon must still be able to verify every original receipt
and ticket.

The child can omit `shared_owner_accounting_v1_availability` when it has no
recorded set execution. When present, `state` is `pending` while the callback
finalizes the proof, `unavailable` with a `reason`, or `frozen` with the
verified proof. For example, `preexisting_work` means the watcher already
had a batch queued or work pending for a file when it admitted the set.
Count shared execution and background work once across the files. Do not
use these shared timings as per-file measurements.

The receipt of a committed single-file linked edit (`edit_file`, `write_file`,
`edit_symbol`) closes its timing accounting on the same poll that first reads
it published, as a primary receipt does. Batch tickets (a linked `batch_edit`
and its journal recovery) and refresh or recovery tickets keep their existing
accounting: they carry neither the background refusal nor the physical attempt
below. The edit's checkout ticket is served by one coordinator refresh cycle,
not a watcher's debounced attempt:

- **Generations.** `reindex_generation` and `applied_generation` are both in the
  ticket's admission-sequence domain. The coordinator completes a ticket only
  once the routed generation holds that ticket's own committed bytes, so the two
  are equal. `dirty_generation_id` names the routed working-tree generation.
- **Background.** No measured `requested_background` window exists, because the
  cycle arms no requested-background timer. The receipt carries the frozen
  `requested_background_unavailable` refusal instead: `serving_attempt_binding_mismatch`,
  `binding_predicate: checkout_refresh_cycle`.
- **Physical attempt.** When the first cycle that owes the ticket completes it,
  `phase_timing.patch_wall_ms` and `phase_timing.patch_accounting` describe that
  cycle, from its `cycle_started` instant to `ticket_completed`, with
  `execution_disposition: checkout_refresh_cycle`. The builder's phases stay on
  `publication_phases` and are not relabelled as patch laps, so the patch-lap
  partition reads `not_observed`. A ticket that rode a cycle already in flight
  for other tickets has no patch window. A ticket carried across deferred,
  rescheduled, or retried cycles has no patch window either: the final serving
  cycle by itself is not a first-try physical attempt.
- **Acknowledgement.** The edit ACK returns before publication, so
  `acknowledgement` counts `reindex_wait` as `not_applicable`, with a null
  duration.

### Reading a symbol that a pending edit removed

An edit can remove a declaration (delete, rename, move) while the indexed graph
still holds it, between the edit's ACK and its graph publication. A source read
of that symbol (`get_symbol_source`, or `read` with `operation:"source"`) in
that window returns a typed error: `isError:true` with one text block holding

```json
{"error_code":"symbol_not_found","message":"symbol not found: <id>",
 "data":{"id":"<id>","reason":"removed by pending edit",
         "suggested_tools":["get_file_summary","search_symbols"],
         "did_you_mean":["<candidate id>"]}}
```

The typed form appears when all of these hold: the edited file's view is live
and matches the bytes on disk, that view no longer has the id, and the indexed
graph still holds the exact id in that file within the caller's scope. The
check reads the indexed graph under the request's own deadline, so a busy store
makes it slower but does not change the answer. `did_you_mean` lists up to five
nearby ids (after a rename it includes the new name) and is left out when there
are none. The error is not retriable. A JSON body may also carry a `freshness`
block; other output formats return the same body, because errors are not
re-encoded.

Every other definite miss is the plain one: an `isError` text reply whose
first line is `symbol not found: <id>`, optionally followed on that line by
` — did you mean: <ids>`. That covers a read after the edit is published, an id
that never existed, a symbol outside the caller's scope, and a pending removal
the server could not confirm because the indexed graph could not be read. (A
read whose file view could not be built in time gets the retriable
`file_view_pending` refusal instead; it is not an absence.) Treat both forms as
the same definite absence: check `error_code` when the text is a JSON object,
otherwise check the first line. `get_symbol` reports the same removal as
non-error guidance (`condition:"symbol_not_found"`, `recoverable:true`), as it
does for its plain miss.

`batch_symbols` (and `read` with `operation:"symbols"`) keeps every failure on
its own row so one missing or pending id never drops the rest of the batch.
Both a plain miss and a pending-edit removal keep `"error":"symbol not found"`,
`"error_code":"symbol_not_found"`, and `"retriable":false` (the row already
carries `"id"`), so clients distinguish a confirmed removal by `"reason"`
(`"removed by pending edit"`), `"suggested_tools"`
(`["get_file_summary","search_symbols"]`), and optional `"did_you_mean"`.
Transient per-row failures set `"retriable":true`: `"error_code":"file_view_pending"`
(with `"reason":"projection_deferred"`) when that file's view was deferred, and
`"error_code":"repo_loading"` while bulk query indexes are unavailable. When
`include_source:true` encounters a deferred file on an existing symbol, that row
keeps its metadata and sets `"source_state":"pending"` and
`"source_reason":"external_write"` instead of `"source"`.

CLI verbs (`gortex node`, `gortex call`) start the error message with the line
`symbol not found: <id>` for both forms, in every output format. The plain
form may add its ` — did you mean` suffix on that line; the typed form puts its
JSON body on the next line.

## Agent-optimized (token efficiency)

| Tool | Description |
|------|-------------|
| `explore` | One-shot localization: free task/bug text in, the ranked neighborhood out — likely symbols with source + call paths (1-hop callers/callees), a file map, and a completeness cue, packed under a `token_budget` (default 9000; bodies demote to signatures past it, truncation reported honestly). The opening move for any task-shaped request — folds the whole search/read/callers exploration phase into one call |
| `smart_context` | Task-aware minimal context — replaces 5-10 exploration calls. The working set is ranked through the full rerank pipeline. Always emits a `blast_radius` block (callers grouped by file + covering tests + a `no covering tests found` warning) and a file-clustered `working_set`; seed count and `token_budget` scale with graph size when unset. `fidelity: "graded"` returns a graph-distance-tiered `context_manifest` (large interchangeable symbol families are skeletonized to one representative) under one `token_budget`; `estimate: true` projects token cost without fetching; `if_none_match` dedups an unchanged pack to `not_modified` |
| `get_edit_plan` | Dependency-ordered edit sequence for multi-file refactors |
| `get_test_targets` | Lists statically linked tests and their `run_commands`. `total_files` counts linked files; `uncovered` lists symbols without static links, not runtime coverage gaps. When available, `inferred_candidates` and `inferred_run_commands` suggest additional checks without changing those counts or required verification. Tests can reach a symbol through other functions, so on a tracked checkout `require_fresh:true` waits for every pending edit in the checkout; when the wait expires, the answer is still given, with `graph_freshness:pending`. |
| `get_untested_symbols` | Inverse of `get_test_targets` — functions/methods not reached from any test (test files and annotation-discovered tests), ranked by fan-in |
| `suggest_pattern` | Extracts code pattern from an example — source, registration, tests |
| `export_context` | Portable markdown/JSON context briefing for sharing outside MCP |
| `feedback` | `action: "record"`: report useful/missing symbols. `action: "query"`: aggregated stats — most useful, most missed, accuracy metrics |
| `ask` | Optional in-process LLM research agent (`-tags llama` + `llm.model`) — navigates the graph and returns a synthesized answer; `chain: true` for cross-repo call-chain tracing |

## Response re-cutting

Gortex captures every large tool response into a bounded per-session ring; these tools re-cut a captured response without re-issuing the original query.

| Tool | Description |
|------|-------------|
| `ctx_stats` | List the session's buffered responses — handles, tools, line / byte / token counts |
| `ctx_grep` / `grep_results` | Regex (or literal) search over a buffered response — structured `matches[]` plus a grep-style block with `-A`/`-B`/`-C` context |
| `ctx_slice` | An explicit line range of a buffered response |
| `ctx_peek` | Head + tail preview of a buffered response |
| `head_results` | The first N lines of a buffered response |

## Analysis

| Tool | Description |
|------|-------------|
| `get_communities` | Functional clusters (Louvain). Without `id`: list all. With `id`: members and cohesion for one community. Members and files are clamped to the session workspace; the partition is global, so a `repo`/`project`/`scope` narrowing is widened to the workspace and the response discloses it |
| `get_processes` | Discovered execution flows. Without `id`: list all. With `id`: step-by-step trace. Clamped to the session workspace and narrowed further by `repo`/`project`/`scope` — out-of-scope steps are excised by subtree so the surviving chain keeps its real call shape |
| `detect_changes` | Git diff mapped to `changed_symbols`, plus `impact_seed_ids` (one `impact_seed_id` row per seed in compact output) for follow-up analysis without locals, parameters or untracked symbols. The file-level view (`changed_files` / `file_changes` with added/modified/deleted/renamed) stays populated for changes carrying no indexed symbol. Optional `path` (`change.detect` → `target.file`) selects one file, including both sides of a rename. `unstaged` and `all` include non-ignored untracked files; `staged` and `compare` use tracked diff entries only. When Git cannot discover a repository from a plain folder, detect answers `not_a_git_repository` with a hint to `change(operation:"ranges")`, which reads the graph. |
| `index_repository` | Index or re-index a repository path |
| `reindex_repository` | Incrementally re-index a tracked repository — whole-root, or scoped to an optional `paths` subset. Multi-repo aware |
| `contracts` | API contracts. `action: "list"` (default): detected HTTP/gRPC/GraphQL/topics/WebSocket/env/OpenAPI. `action: "check"`: orphan providers/consumers |
| `find_co_changing_symbols` | Ranked git co-change neighbours for a symbol — over the mined cosine-weighted `co_change` edge layer |
| `search_artifacts` | Full-text search over the context-artifacts manifest — DB schemas, API specs, infra configs, ADRs registered via `.gortex.yaml::artifacts` |
| `get_artifact` | Fetch one context artifact by id, with its content and the symbols it references |

On an automatic worktree, `detect_changes` can report Git files before the graph is published. With `graph_status:pending` and `complete:false`, an empty `changed_symbols` list means symbol mapping has not run. For post-edit symbol checks, request `require_fresh:true`, `freshness_scope:"relations"` and a future RFC3339 `wait_deadline` on the first call. This waits for the selected worktree, not a particular edit receipt. Check `complete` and freshness before relying on the result.

Outside automatic worktrees, `detect_changes` and `explain_change_impact` wait up to 250 ms for edits in the answer's relation scope: the symbols' files, their callers, files naming the symbols, and the diff's changed files. Edits outside that scope do not delay the answer. Pending or failed edits return the usual analysis with `complete:false`, `graph_freshness:pending|failed`, `freshness_scope:relations`, `pending_files` (at most 16), and `pending_file_count`; failures include a recovery hint. Every answer reports `barrier_wait_ms`. An earlier `wait_deadline` shortens the wait; `require_fresh:true` instead waits until its request deadline and returns an error if the scope is still lagging. With `require_fresh:true`, a complete `detect_changes` answer reports `fresh:true` and `graph_freshness:fresh` when the graph stayed current during its read, and so do a `change_contract` answer that found every named symbol and finished its caller walk, and a `preview_edit` answer whose simulation is complete; otherwise, and in compact output, it still reports `fresh:false`. `wait_deadline` also bounds the impact walk's wait for a graph publication in flight. Without one, `explain_change_impact` stops waiting after the same 250 ms, or up to 100 ms later when it has found no callers; `detect_changes` waits up to 3 s and then answers without callers. After a wait that a deadline or the 250 ms ended, the walk reads beside the publication, which may be replacing rows, so callers can be missing: the answer carries `complete:false`, `graph_freshness:pending` and `reason:publication_in_flight`, and its `summary` says that a save is running. An empty list in such an answer is not evidence that there are no callers. For a symbol missing from the graph, `explain_change_impact` waits up to 3 s for the publication before it lists the id in `unresolved_ids`. `require_fresh:true` returns an error instead. Text answers begin with `relations: pending|failed (N files)`; GCX preserves `GCX1` on line 1 and puts the relations comment on line 2. Stop and post-edit briefings bound detection to 300 ms and report pending relations instead of silently omitting the briefing. An opt-in absolute RFC3339 `answer_deadline` makes `detect_changes` answer by that time even when the full answer is not ready, with `files_pending:true`, `complete:false` and the `repo_root` it diffs instead of a file list, cancelling the full run; the briefings set it after their `wait_deadline`.

`detect_changes` carries a completeness envelope on normal answers: `complete` (on the full answer the same rule as `explain_change_impact`, `!lower_bound`, narrowed by every phase that ran out of time; `true` on an empty symbol set only when every changed file was joined; `false` on the file-only answer), `timings_ms` (`freshness`, `git_diff`, `lower`, `impact`, `memberships`, `serialize`), and `counts` (`repos`, `hunks`, `files`, `seed_symbols`, `affected`). When impact ran it adds `truncated`, `lower_bound`, `boundaries` (at most 16), `reach_mode` (`index` or `live_walk`) and `enrichment` (`complete`, `partial` or `unavailable` community and process labels). When reachability analysis is skipped, including on zero-symbol and file-only answers, the response omits `reach_mode`. Each phase gets the smaller of its fixed cap and a share of what is left of the request deadline minus a 2 s reserve (git 40 % up to 30 s, symbol lowering 25 % up to 30 s, impact 25 % up to 3 s, memberships the rest). An earlier `answer_deadline` also bounds phases after the Git diff, with a shorter serialization reserve when needed. If the answer timer fires first, the outer fallback still reports `files_pending:true` without `timings_ms` or `counts`. A phase that runs out answers with what it has: lowering returns the symbols joined so far with `lowering_truncated:true` and `unjoined_files` (at most 32), and an empty prefix reports `risk:UNKNOWN`, never `NONE`; impact returns a truncated lower bound; memberships return `enrichment:unavailable`. Each of these sets `complete:false`. A git diff that runs out stays a tool error, and so does a caller's cancel. `diff_context` and `pr_review_context` share one impact budget across their per-file risk tiers: files it does not reach score `UNKNOWN`, and incomplete impact is reported with `complete:false`. In PR context, an incomplete impact result cannot pass its gate.

#### Waiting for an edit

`require_fresh` asks about the current working tree. To wait for a particular edit, pass `after_receipt` (the edit’s `mutation_receipt` or `reindex_receipt`) or `after_transaction` (the batch’s `transaction_id`), not both. See the [facade example](mcp-facade-v1.md#85-representative-calls). A committed batch can return before its tickets exist. Waiting for the transaction also covers that interval. Both waits share one absolute RFC3339 `wait_deadline` (default five seconds), capped by the tool-call limit. Set `answer_deadline` later to leave time for analysis.

`publication_wait_ms` measures the wait. Read `publication_status` separately from graph freshness and `complete`:

- `fresh`: publication covered the edit. A later successful generation of the same watched path can cover an earlier one. Detection reads the current diff, not a snapshot of the edit. If other edits are still pending, use `require_fresh:true` to wait for the current tree rather than repeating the receipt wait.
- `pending`: retry with the same selector and a later deadline.
- `superseded`: the checkout or committed version was replaced. Use the newer receipt or detect the current tree.
- `failed`: inspect `change.receipt`. If the checkout refused batch admission and the response recommends replay, resend the identical batch with the same `transaction_id` to retry publication without repeating the writes. Otherwise correct the publication error. Waiting longer does not repair it. A repair can clear the publication barrier without rewriting the original failure in `graph_status`.

Unpublished answers are incomplete and have no symbols or impact seeds. The daemon keeps individual receipts in memory. A terminal batch journal can survive a restart, but missing or expired evidence cannot be waited on. Verify the selected checkout and run detection without either selector; do not submit a committed edit as a new transaction.

Identical concurrent `detect_changes` calls on a repository's primary checkout share one computation of the symbol join and impact walk while the graph stays the same, so a client that retries after a timeout does not start a second one. A call that starts after a change was indexed computes its own answer. Each call still runs its own git diff and freshness wait and shapes its own response. A call that joined another's computation carries `coalesced:true` and `coalesced_age_ms`; if its deadline comes first it answers with the changed files, no symbols, `lowering_truncated:true` and `complete:false`. The computation stops when the last waiting call leaves, and nothing is cached once it ends.

## Proactive safety

`verify_change` checks functions and methods. For a Rust struct or enum, pass the proposed declaration in `new_signature` to check the shape against indexed uses. Other unsupported symbols are reported in `errors`.

To move a Rust inherent method into a trait implementation, use the existing method’s `symbol_id` and pass a single-method block such as `impl Gate for Book { fn ready(&self) -> bool { true } }` in `new_signature`. A matching parameter list alone does not establish that the method satisfies the trait or that the trait is in scope at each caller.

| Tool | Description |
|------|-------------|
| `verify_change` | Check proposed signature changes against callers and interface implementors. In every language, `clean` is false if there are violations or verification errors (for example, an unknown symbol ID). Rust, Python and TypeScript count explicit arguments, excluding `self`, `cls` and `this`. In TypeScript, JavaScript, Python, Ruby, Elixir and OCaml a parameter without a type is only counted, so renaming it is not a violation. `errors` identifies signatures whose arity is unknown, which in every language includes a missing one, and no violation is derived from them. To verify a brand-new Rust function or method, pass its intended id (`<file>.rs::<name>` or `<file>.rs::<Owner>.<name>`) with the full proposed declaration in `new_signature`: the file must be indexed, a method's owner must be a type declared in that file, and the signature must parse and name the same symbol with no indexed collision. Multi-change batches and proposals also carry per-input `items` in input order with `status` (`checked`, `violation`, `unverified`, or `not_found`), its own caller/implementor counts, violations and errors, and an `evidence` note; the top-level totals keep their established deduplicated meaning. A proposal whose context cannot be validated is `unverified`, never clean. Repeated changes to one symbol produce a single `return_usage` summary. |
| `check_guards` | Evaluate project guard rules (`.gortex.yaml`) against changed symbols |
| `audit_agent_config` | Scan CLAUDE.md / AGENTS.md / `.cursor/rules` / `.github/copilot-instructions.md` / `.windsurf/rules` / `.antigravity/rules` for stale symbol references, dead file paths, and bloat — validated against the live graph. Only files inside the indexed repositories are read; cited paths outside them are listed under `unchecked_paths` instead of being checked for existence |

Every Rust argument count change sets `callers_lower_bound: true`, including when `checked_callers` is nonzero. The count includes only callers the graph resolved. If no caller was checked, the result is not clean: review receiver dispatch and Cargo test targets before applying the change.

For Rust, `checked_impls` counts implementing methods tied to the same trait declaration, not types that happen to have a method with the same name. An unresolved trait override is a verification error only when the proposed parameters change. An unambiguous indexed `use` can match a short parameter type to its full path within a file. Across files, a relative import alone proves neither equality nor a mismatch. Identical type tokens conflict only when both files bind the same name to different absolute paths.

## Code quality

| Tool | Description |
|------|-------------|
| `analyze` | Unified graph analysis dispatcher. `kind` ∈ `dead_code`, `hotspots`, `cycles`, `would_create_cycle`, `connectivity_health`, `todos`, `blame`, `coverage`, `coverage_gaps`, `coverage_summary`, `stale_code`, `stale_flags`, `ownership`, `releases`, `cgo_users`, `wasm_users`, `orphan_tables`, `unreferenced_tables`, `channel_ops`, `goroutine_spawns`, `field_writers`, `race_writes`, `unclosed_channels`, `unsafe_patterns`, `health_score`, `impact`, `annotation_users`, `config_readers`, `env_var_users`, `sql_call_sites`, `fixes_history`, `edge_audit`, `domain`, `named`, `tests_as_edges`, `clusters`, `event_emitters`, `pubsub`, `string_emitters`, `error_surface`, `log_events`, `sql_rebuild`, `external_calls`, `routes`, `models`, `components`, `k8s_resources`, `images`, `kustomize`, `cross_repo`, `dbt_models`, `synthesizers`, `resolution_outcomes`. `clusters` takes an `algorithm` arg (`leiden` / `louvain` / `spectral`). `impact` takes an optional `target` (`{symbol}` or `{file}`): with one it ranks that target's blast radius — the target row first, then its transitive dependents with their `depth` — and reports the closure width plus whether it is exact; without one it ranks the whole repo. An unresolvable target is a structured error, never a silent fall-back to the repo-wide ranking. `synthesizers` rolls up every framework-dispatch-synthesized edge by the pass that produced it; `resolution_outcomes` classifies unresolved call/reference edges by why the resolver gave up (`ambiguous_multi_match` / `candidate_out_of_scope` / `cross_language_only` / `stub_only` / `no_definition`) |
| `find_clones` | Near-duplicate function/method clusters from the MinHash + LSH `similar_to` layer; `dead_only: true` finds dead duplicates of live code |
| `index_health` | Health score, parse failures, stale files, language coverage, tracked-repo path liveness (`tracked_repo_paths_ok` + `missing_repo_paths` — a repo whose directory was deleted still holds its registration and silently drops out of workspace-wide answers), per-(repo, provider) semantic-enrichment lifecycle (`semantic_enrichment`: running / completed / partial / abandoned / failed with edge counts, plus a `semantic_enrichment_ok` rollup) — a green file count with a `partial` enrichment state means LSP-tier edges are incomplete. `work_outstanding` lists durable records of unfinished work: a configured repository, loaded or not, whose re-index or first index was cut short, or whose deferred passes (`resolve`, `contracts`, `enrich`) have not run, plus the workspace passes a startup still owes (empty `prefix`). Each entry carries `kind`, `phase`, `passes`, `attempts`, `recovery_stopped` and a one-line `summary`. While an entry is present, that repository's graph is not what its freshness row claims. The field is read on every call outside the 30 s cache and omitted when nothing is outstanding. `path_liveness` asks the same question one level down, per file: it stats the paths the graph itself claims and reports how many indexed files no longer exist on disk (`orphan_files` / `orphan_rate` / `orphans_by_repo`, sampled with `truncated: true` past 20k files). `stale_files` only covers files the daemon still tracks, so a deletion it never witnessed shows up here and nowhere else; a non-zero `orphan_files` caps `health_score`. On a SQLite-backed daemon a `planner_stats` object reports the query planner's own view of the store: `nodes` / `edges` carry `believed` (the leading token of the index's `sqlite_stat1` row) against `actual_from_counters` (the `repo_index_state` counter sum across ALL view generations, flagged by `counters_known`; no counter row describes the external-call bucket or nodes carrying no repo prefix, and a leftover empty-prefix row on a store that later became multi-repo is summed on top of the per-repo rows, so the pair is an approximation of index cardinality and a difference between the two is not a measured discrepancy), `receivers` carries a `bounded: true` LIMIT-capped probe of the Go receiver index plus `complete` (false means the probe stopped at its cap, so `actual` is a lower bound and must not be compared with `believed`) and is omitted entirely when the receiver index is not in the schema — a bulk load has dropped it, or this store never had it, and a `believed: 0` there would read as the poisoned near-zero row rather than as an absent index. `stale` says whether the graph has outgrown what the planner believes — which can invert join order on receiver/edge queries — while `reason` names every verdict, staleness or not: `bulk_window_active` is why a cold load in progress reports zeros, and `dense_indexes_missing` means a cold load closed without rebuilding some of its dense indexes (typically because the volume filled up during the final index rebuild): `dense_indexes_missing` in the same object names them, lookups that use them scan until they are back, and the store rebuilds them in the background once its volume has free space at least the size of the store (a daemon restart also rebuilds them). `last_refresh_at` / `last_refresh_reason` appear once this process has rebuilt them. The field is read-only: statistics refresh at the next repository index, commit/HEAD move, whole-graph resolve or generation build, never from reading this payload — and that refresh is cooperative, so a busy writer, a spent per-pass budget or a per-index timeout defers the rest of the work to the following boundary (which resumes where the last one stopped) rather than stalling the pipeline that noticed |
| `get_symbol_history` | Symbols modified this session with counts; flags churning (3+ edits) |
The `analyze` dispatcher also accepts a set of **facade-aliased kinds** that route to the captured legacy handler instead of the dispatcher switch: `processes` → `get_processes`, `communities` → `get_communities`, `contracts` → `contracts`, `architecture` → `get_architecture`, `clones` → `find_clones`, `health` → `audit_health`, `inspections` → `run_inspections`, `recent_changes` → `get_recent_changes`, and the other entries of the facade analyze migration table (see `mcp-facade-v1.md`). These aliases are **surface-independent**: they work for client (facade-v1), explicitly legacy-preset, and session-less HTTP callers alike, with no `tools_search` promotion — the HTTP dashboard endpoints depend on this under the `core`/`defer` default.


When a WAL checkpoint needs readers to finish, Gortex interrupts the ownership audit and omits `repo_ownership` from that `index_health` response. A later health request can run the audit again.

The in-graph coverage tools above (`analyze kind=coverage*`, `index_health` language coverage) have an offline, whole-corpus counterpart for regression testing: the `gortex eval parity` CLI benchmarks per-language *resolved cross-file-dependent* coverage against a frozen baseline and is CI-fenced three ways — a per-language coverage floor, a frozen at-or-beyond-parity language count, and per-feature extraction goldens. See [features.md](features.md#coverage-churn-ownership).

## Code generation

| Tool | Description |
|------|-------------|
| `scaffold` | Generate code, registration wiring, and test stubs from an example symbol |
| `batch_edit` | Atomically apply `edit_symbol`, `edit_file`, `move_file`, and `delete_file` operations with durable rollback receipts |
| `diff_context` | Git diff enriched with callers, callees, community, processes, per-file risk. Implementation files come first. `generated_summary` counts generated files and symbols (including SQLx `.sqlx/query-*.json`) and reports `max_risk` across them. Unscored files rank above `LOW` but below `MEDIUM`. Follow `next_cursor` for generated details on separate pages. Totals include both groups. A generated-only diff shows details immediately. |
| `prefetch_context` | Predict needed symbols from task description and recent activity. Accepts `max_bytes` / `max_tokens` budget caps |

`review(operation:"diff_context")` shows unstaged changes by default. Supply `options.base_ref` to review `base_ref...HEAD` without working-tree changes. You can omit `source.scope` or set it to `compare`; combining a base ref with `unstaged`, `staged`, or `all` is an error. Explicit `compare` without a base ref uses `main`. Surrounding whitespace is trimmed; a blank ref is treated as omitted. Other scope values, including saved scope names, are rejected.

`change(operation:"detect")` and the `review` operations that read a Git diff choose the diff the same way. In `review`, `options.base` takes precedence over both settings, and a pasted `diff` needs neither.

`batch_edit` selects each item by `op`: `edit_symbol` {id, old_source, new_source}, `edit_file` {path, old_string, new_string, replace_all?}, `move_file` {source, destination, expected_sha256?}, and `delete_file` {path, expected_sha256?}. The last two are the **whole-file** lifecycle operations — path-selected, language-agnostic, and rewriting no callers, unlike the symbol-selected `move_symbol` / `safe_delete_symbol` (see [Symbol refactors versus whole-file lifecycle](#symbol-refactors-versus-whole-file-lifecycle)). Compact-surface clients reach the same set through `edit(operation:"batch")` with the items under `changes`; `capabilities(domain:"edit", operation:"batch", detail:"schema")` returns one example per `op`.

## PR review

The `pr` tools read PR data using the daemon's `GH_TOKEN`, then `GITHUB_TOKEN`, then (only with `GORTEX_USE_GH_AUTH=1`) its GitHub CLI login. Run `gh auth login` and start or restart the daemon under the same OS account with `gh` on `PATH` or a trusted absolute `GORTEX_GH_PATH`. These are operator settings, not tool arguments. Authorized clients can also use those credentials to post comments through an explicit `publish_review` call (legacy `post_review`). Supply PRs and changed files to avoid GitHub and `gh` lookups; see [authentication and offline inputs](actions/README.md#providing-a-github-token-to-the-daemon).

The review gate is AST-grounded — the deterministic correctness rulepack runs over the changeset and a graph-grounding pass drops false positives, with an opt-in LLM fold-in. The CLI exposes the same surface as `gortex prs` / `gortex review` ([cli.md](cli.md#pull-request-review)).

| Tool | Description |
|------|-------------|
| `list_prs` | List a repo's PRs with a one-shot review-state classification — a state label (DRAFT / BASE_MISMATCH / CHANGES_REQUESTED / APPROVED / STALE / READY), a normalized CI rollup (NONE / FAILURE / PENDING / SUCCESS), and merge blockers. Pass `prs` to classify an already-fetched set with no network call |
| `get_pr_impact` | Maps PR files to changed symbols and groups affected callers and tests. Locals and parameters remain in the change inventory but do not increase blast radius, caller fan-in, coverage debt or community span. Security checks still consider all changed names and paths. `receipt: true` emits a privacy-safe review receipt; `review-impact` means the impact assessment is incomplete. |
| `triage_prs` | Rank a repo's open PRs by graph-derived review priority — `get_pr_impact` per PR ordered by composite risk (deterministic; `use_llm` re-ranks with one compact LLM pass + per-PR rationale). Decides which PR to review first |
| `pr_risk` | PR-level composite risk score for a set of changed symbols — five 0-100 axes into one score + a LOW/MEDIUM/HIGH/CRITICAL level and an ordered `review_priorities` list. Pass `ids` (mapped symbol IDs) or `base` (a git ref — changed set from the diff) |
| `conflicts_prs` | Surface merge-order conflict risk — maps each open PR to the graph communities it touches and reports the communities touched by more than one PR, with colliding PR numbers, a suggested safe merge order, and a conflict-risk score. Plan a merge train that minimises rebases |
| `suggest_reviewers` | Rank the people / teams best placed to review a changeset — blends CODEOWNERS matches, recent authorship of the changed symbols, and co-change experts into one ranked list with per-reviewer reasons. Pass `ids`, `base`, or `number` |
| `suggested_review_questions` | Prioritised, symbol-anchored review questions mapping the changeset to graph anomalies — bridge / hub_risk / surprising / thin_community / untested_hotspot — each tied to a symbol id + file + line with a HIGH/MEDIUM/LOW severity |
| `pr_review_context` | Deterministic, LLM-free PR-review rollup in one call — composes `diff_context`, `verify_change`, `simulate_chain` (gated on an explicit overlay session), and `audit_agent_config` into a composite PASS / WARN / BLOCK verdict. The cheap counterpart to `review_pack` |
| `sibling_diff_context` | Raw unified diff of the OTHER changed files in a changeset — the sibling changes a per-symbol / per-file review view filters out, ranked by relatedness to the focus (shared community/process → co-change → directory proximity) |
| `review` | Review a changeset → line-anchored inline comments + a BLOCK/REVIEW/APPROVE verdict. Runs the deterministic correctness rulepack (graph-grounded to drop false positives) over the changeset (`base` / `scope`, or a pasted `diff`); `use_llm` folds in LLM findings relocated to exact lines |
| `review_patch` | Read exact unified-diff hunks from Git or a pasted diff without running review gates. Filter with `paths` and `exclude_paths`; pass `next_cursor` back as `cursor` while present. |
| `review_pack` | The single AST-grounded PR-review entrypoint — folds the graph-grounded review, per-symbol semantic classification, per-file risk, contract-impact + guard/architecture checks, and impacted test targets into one envelope, with a derived `verification_command` and a privacy-safe receipt |
| `critique_review` | Second, adversarial self-critique pass over a prior review's findings — asks the LLM (grounded in the diff) which findings are genuine vs false positives, returns the kept set, the dropped set each with a reason, and a revised verdict. Conservative: a disabled LLM keeps everything |
| `post_review` | Post review findings as inline comments on a GitHub PR / GitLab MR — each anchored to its file + line, batched into one review. Every body is secret-redacted before any payload is built; public / fork PRs require `confirm_public: true`; `dry_run: true` returns the would-post payloads with no network call |
| `suppress_finding` | Durably silence a review finding as a false positive (or `list` / `remove`) for the current repo — keyed over rule / category / symbol / file / source text so it survives the finding shifting lines. A permanent per-repo never-flag-again list (sidecar-backed) |

`analyze` also takes `kind: "review"` — the idiomatic/correctness rulepack (NPE / thread-safety check-then-act / N+1 / logic-error, Go + Python) with the same graph-grounded false-positive-reduction post-pass that backs the `review` tool.

On the compact surface, call `review(operation:"patch")` with `options.paths`,
`options.exclude_paths` and `options.cursor`. Classic clients call `review_patch`
with those fields at the top level. Patterns match as in `find_files`: `*.go`
matches basenames at any depth, and `src` or `src/*` selects the subtree.
Either side of a rename can match; exclusions win. Pasted input starts at
`diff --git` or `---`, without a commit message or mail headers.

Follow `next_cursor` until absent. `patch.returned_files` counts files on
**this page**, so a continued file can appear on multiple pages. Use
`patch.total_files` for the selection. A conflict, malformed entry or
non-UTF-8 diff is listed without hunks and with an `unavailable_reason`.
If `patch.unavailable_files` is nonzero, `patch.complete` stays false even
on the last page. Resolve or exclude those files to read a complete selection.

Git patch headers include full blob IDs. To navigate from a hunk to the
symbols its edits touch, add `options.include_symbols:true`:

```json
{"operation":"patch","source":{"base":"main"},"options":{"paths":["src/**"],"include_symbols":true}}
```

Each hunk's `symbols` is a sorted list of exact IDs, not names. GCX shows
`symbol_count` and links `review_patch.symbols` rows by `hunk_id`. Context
lines do not count. One edit can touch several symbols, and a symbol can
occur in several hunks. For the reverse direction, copy IDs from a hunk,
`pack.changed[].id` or `diff_context` into `source.symbols`:

```json
{"operation":"patch","source":{"base":"main","symbols":["src/cart.go::Total","src/cart.go::Discount"]},"options":{"paths":["src/**"]}}
```

Supply up to 64 IDs. This selects the union of matching hunks, intersected
with `paths`, `exclude_paths` and `hunk_ids`. Only file sides that can match
those IDs need graph evidence. An unrelated unindexed or deleted file does
not block the selection. Resume with the same selectors. A change to
which requested IDs match which hunks requires restarting without a cursor;
annotations alone do not change hunk IDs or invalidate a cursor. Classic
clients pass `symbols` and `include_symbols` at the top level.

Check `graph.complete` and `graph.reasons` (`graph_complete` and
`graph_reasons` in GCX) separately from `patch.complete`. Git additions
and replacements require an indexed post-image matching the selected
checkout and Git blob. A deletion-only edit needs the old file's indexed
content, never the nearby current lines. Old sides and pasted diffs can be
verified only when the patch supplies the entire relevant image. Missing,
pending or stale graph data can leave out IDs. Pages prefer whole hunks
with their IDs. If even one won't fit, `annotations_omitted` means the page
prioritized text over the IDs. An uncertain symbol filter
returns an error with `data.path_only_request`; retry it in the same view.

To investigate a declaration, use its ID as `target.symbol` with
`relations(operation:"callers")`, `change(operation:"tests")` or
`change(operation:"impact")` for risk. These are separate requests;
reading a patch does not run them.

When graph impact sets a HIGH or CRITICAL file tier, `risk_driver` in
`file_risk` identifies the changed symbol that accounts for the tier and shows
its direct and second-hop reach. The row's `affected` value is the widest total
reach in the file and can come from a different symbol. A `lower_bound` or
`truncated` driver describes incomplete reach. For these tiers,
`uncovered_by_kind` partitions the existing `uncovered` count, including
non-callable graph nodes. It is omitted if there is no uncovered evidence.

GCX appends optional `<tool>.risk_driver` and `<tool>.uncovered_by_kind` sections
keyed by file. The kind section has one row per kind. A response budget can omit
these sections to keep room for the review tables.

```bash
gortex review --base main --format json |
  jq '.file_risk[] | select(.risk_driver != null) |
      {file, risk, affected, risk_driver, uncovered_by_kind}'
```

## Multi-repo management

| Tool | Description |
|------|-------------|
| `track_repository` | Add a repo at runtime — indexes immediately, persists to global config |
| `untrack_repository` | Remove a repo — evicts nodes/edges, persists to global config |
| `set_active_project` | Switch active project scope for all subsequent queries |
| `get_active_project` | Return current project name and its member repositories |
| `list_repos` | List every project/repo in the active workspace |
| `workspace_info` | Workspace identity — bind mode, root directory, marker contents, discovered member set |
| `query_project` | Search symbols in another project or repo without a `set_active_project` switch — read-only cross-project lookup |
| `save_scope` | Save a named, reusable set of repository prefixes — accepted by `search_symbols` / `smart_context` via `scope` |
| `list_scopes` | List every saved repository scope |
| `delete_scope` | Delete a saved repository scope by name |

## Worktree views and checkouts

A **view** is what one request reads through. The session CWD automatically selects its checkout: an ordinary linked worktree is discovered and represented as an overlay over the family's designated primary, without an explicit `track_repository` call. Explicit tracking is reserved for a user-requested dedicated logical graph. Any request may name a different view explicitly. See [multi-repo.md](multi-repo.md#checkout-families-and-worktree-views) for the storage and lifecycle model.

### The `view` selector

`view` is request context, not a tool parameter: the server reads it off the arguments and strips it before parameter reconciliation and before any handler runs, so every tool honours it and no tool schema declares it.

```jsonc
// Search the index as it stands on another branch.
{"name":"search_symbols","arguments":{"query":"Login","view":{"kind":"git_ref","value":"refs/heads/release-2","graph_id":"graph-1f0c…"}}}

// Read a file through one registered worktree.
{"name":"read_file","arguments":{"path":"internal/auth/login.go","view":{"kind":"worktree","checkout_id":"018f…"}}}
```

Graph and checkout ids are opaque; `list_checkouts` (CLI: `gortex repos families`) lists them per family alongside the repo prefix each graph serves.

| `kind` | Required field | Selects |
|---|---|---|
| `auto` (default when `view` is omitted) | — | the session's own view: its cwd's checkout when that checkout is served automatically, else the base corpus |
| `base` | `graph_id` | one persisted base graph by id |
| `worktree` | `checkout_id` or absolute root `path` | one registered checkout's automatic route, including its working-tree edits |
| `git_ref` | `value` | the commit a **full** ref points at — under `refs/heads/`, `refs/tags/`, or `refs/remotes/` |
| `commit` | `value` | one commit by object id — lowercase hex, full (40 characters for SHA-1, 64 for SHA-256) or a prefix of at least 7 that names one commit. `git_commit` is accepted as another spelling of this kind |

`git_ref` and `commit` also take an optional `graph_id`. `kind`, `graph_id`, `checkout_id`, `path` and `value` are the only selector fields, and each must be a string. `require_exact`, `require_fresh`, `wait_deadline` and `freshness_scope` are also accepted inside `view`; they mean the same there as at the top level, and a value that disagrees with one sent elsewhere is refused with `selector_conflict`. A `worktree` selector accepts exactly one of `checkout_id` and `path`.

Rules worth knowing before a client builds selectors:

- **Full names only.** Short refs (`main`), `HEAD`, revision expressions (`main~1`, `a..b`, `x@{1}`) are rejected — they resolve against ambient state, and a pinned view may not. Values are never trimmed: surrounding whitespace is a malformed value, not a typo.
- **Abbreviated commits.** A commit prefix is matched against object ids only, never against a branch or tag of the same name. A prefix that several commits share is refused with `invalid_view_selector`, listing them. The rider's `resolved_commit` is always the full id; send that to pin later calls.
- **Multi-repo disambiguation.** A `git_ref` / `commit` selector with no `graph_id` resolves only when the session reaches exactly one repository; reaching several fails with `invalid_view_selector` naming them, so name one with `graph_id`. `workspace` operation `checkouts` with `arguments: {"family": "<repo>"}` lists it (that operation takes `family`, not `repo`).
- **Scope still applies.** A `base` or `worktree` selector naming a graph or checkout outside the session's workspace is refused with `selector_out_of_scope`, and the scope check runs before the readiness check so a session cannot probe a sibling workspace's build state.
- **Substitution is always labelled.** `exact: false` means the requested view was not served. Every fallback is read-only. Set `require_exact: true` when substitution is unacceptable.
- **Exact worktree edits are supported through the coordinator-backed write path.** Fallback, inactive ref, and commit views remain read-only and return `view_read_only` for mutation.
- A view of a committed tree has no working copy, so its files are served out of the object store and a file location is reported as a `gortex-view://<view-fingerprint>/<repo-prefix>/<path>` identity instead of an on-disk path.

The view is resolved before the session's overlay is prepared, so pushed editor buffers layer on top of whatever answers.

### Freshness rider

Every view-aware response says which view answered, in the same `freshness` block file-drift provenance already uses. It always rides on the response envelope's `_meta`, and is additionally merged into the payload where the wire format has a home for it — into a JSON object's own `freshness`, into a GCX header's meta channel, or as a leading `view:` header line on line-addressable `text` `read_file`/`search_text` responses (preceded by `declarations: pending (N files)` when a worktree route is behind) — so a client that reads only the payload still sees it. Shapes with no structural home (TOON, other plain-text responses, diagrams) carry it on the envelope alone. An empty field is omitted.

| Field | Meaning |
|---|---|
| `requested_view` | the selector the caller sent, rendered as `kind` plus its payload — `auto`, `base:<graph-id>`, `worktree:<checkout-id>`, `git_ref:<ref>` or `git_ref:<graph-id>:<ref>` |
| `actual_view` | what served the request — a selector string, or the view fingerprint when the server pinned one |
| `exact` | whether `actual_view` is the view that was requested |
| `fallback_reason` | why it is not; set exactly when `exact` is false. `source_body_pending` means the selected view returned an incomplete source reply without source bytes. The view identity can stay the same. |
| `view_fingerprint` | identity of the content that answered — the authority half of every `gortex-view://` URI in the same response |
| `requested_ref` / `resolved_ref` / `resolved_commit` / `resolved_tree` | the ref or object id the selector named, and what it resolved to when the request was served (`resolved_ref` is empty for a `commit` selector) |
| `build_token` | an in-progress build the caller can poll |
| `build_phase` | what the build of a ref view does: `warmup` (it waits until the daemon has warmed up), `queued` (it waits for the builds before it) or `running` |
| `build_place` | its place in line while `queued`, counting the build that runs now; `1` is next. A checkout with newer demand can still go first |
| `build_since` | when it got its turn, or, while it waits, when it began to wait (RFC 3339, UTC) |
| `retry_after` | poll hint, in whole seconds |
| `degraded_capabilities` | capabilities this view does not serve completely that the request did not require — each with the state it was found in |
| `base_scoped` | capabilities a base-scoped engine answered while a routed view served the request |

### Capability arguments

A view is rarely complete all at once: source bytes are readable long before the syntax graph is resolved, and vector search may never be enabled at all. Three request-level arguments — read and stripped on the same seam as `view` — let a caller state what it needs instead of accepting a silently thin answer.

| Argument | Type | Effect |
|---|---|---|
| `require_complete` | bool (a `"true"` / `"false"` string is accepted) | promotes the calling operation's own default capabilities to required |
| `required_capabilities` | array of names, or one comma-separated string | adds to whatever `require_complete` produced; the request fails if the view cannot serve them |
| `optional_capabilities` | same shapes | annotates only — never fails a request |

`capabilities(detail:"schema")` lists the supported consistency controls, `view` fields, and selector kinds in each operation schema without repeating the rules for each kind. For those rules, use `capabilities(domain:"read", operation:"file", detail:"full_schema")` with the desired domain and operation.

Four consistency controls are accepted at the top level, inside `options`/`arguments`, and inside `view`: `require_exact` rejects substitution, `require_fresh` waits until the selected worktree reflects current filesystem state, `freshness_scope` selects the tier (`file`, `relations`, or `derived`), and `wait_deadline` is the absolute RFC3339 deadline bounding that wait. A malformed or past deadline is refused; a future deadline alone does not start a `require_fresh` wait — it bounds a wait the operation already performs where it reads one, and otherwise sits unused until `require_fresh` is also sent. The compact `tools/list` schemas omit these controls to stay bounded; they are accepted on every call except `session(operation:"change")`. `gortex guide views` prints this section from the CLI.

Selector and freshness behavior depends on whether the request needs source bytes or graph relationships:

| Selection / read | Freshness controls | Result |
|---|---|---|
| Dedicated checkout CWD (`auto`), or `base` with its `graph_id`; indexed graph read | No `require_fresh`, with or without `require_exact` | Reads the indexed corpus. Exact selection alone does not require a current working-copy graph. |
| Same dedicated/base graph read | `require_fresh:true`, without `require_exact` | Ordinary scoped wait: on a watched checkout, callers, usages, impact and symbol search wait only for pending edits in their scope, up to `wait_deadline` (a normal bounded wait when no deadline is sent). Once those are published they answer, with `fresh:true` when the graph stayed current during the read; at the deadline they refuse and name the pending files. Reads without such a wait answer with `fresh:false` and `fresh_reason:committed_base_advance_unimplemented`. |
| Watched dedicated checkout CWD (`auto`) or its `base` graph; `change.impact`, `relations.callers`, `relations.usages`, `relations.references`, `relations.dependencies`, `relations.dependents`, `relations.implementations`, `trace.call_chain`, `trace.walk` | Both `require_fresh:true` and `require_exact:true`; `freshness_scope:relations` (or omitted) | Strict whole-reader proof: reconciles saved changes across every repository the reader can consult, waits for relation publication and checks the graph and sources before answering. A successful answer carries `exact:true` and `fresh:true`. If the wait expires or the graph changes under the read, no stale result is served. |
| Other dedicated/base graph reads without a working-copy proof | Both `require_fresh:true` and `require_exact:true` | Refuses with `capability_unavailable` and `committed_base_advance_unimplemented`. On a watched checkout keep `require_fresh` and `wait_deadline` and drop `require_exact` instead. A later deadline cannot provide a missing capability. |
| Dedicated checkout selected as `worktree`, by checkout ID or absolute root path, without a ready automatic route; graph read | With or without strict freshness | Refuses with `capability_unavailable`. For a supported strict read retry from the checkout CWD (omit `view`) or with `view:{kind:"base",graph_id:"<dedicated-graph-id>"}`, keeping both flags, `freshness_scope:"relations"` and `wait_deadline`; for another read keep `require_fresh`/`wait_deadline` without `require_exact`. Reading the indexed graph as-is is optional: select `base` and remove `require_fresh` and `wait_deadline`. No build token is advertised. |
| Automatic checkout selected as `worktree`; graph read | Strict selection while the route is pending | Activates its coordinator and returns `view_building`. A missing route or `coordinator_live:false` alone does not establish an unsupported capability. |
| Automatic checkout; graph read | `require_fresh:true` | Waits for publication up to `wait_deadline`; a successful exact answer reads the published route. Without `require_exact`, an unfresh answer remains labelled; with it, transient failures retain their specific refusal codes and reasons. |
| Supported source-only file read, including `read` operation `file` through an explicit dedicated worktree selector | With or without strict freshness | Proves the bytes it serves independently of graph publication. `freshness_scope:file` and `fresh:true` certify only those bytes; inspect `graph_freshness` before relying on relationships. |
| File read with a nonempty `context.keep`, or explicit graph capability requirements | With strict freshness | Uses graph selection and freshness rules above; a dedicated checkout's unsupported graph request remains `capability_unavailable`. |

For a strict impact check after saving a file or switching branches, pass an indexed symbol and both flags with a future RFC3339 `wait_deadline`. This checks saved working-tree files, not unsaved buffers or another checkout's commit: unpublished editor-buffer overlays or projections refuse with `capability_unavailable`, because strict reads certify saved bytes only. The first check covers all repositories the reader can consult (whole reader, unlike the ordinary scoped wait above). To restrict it to one repository, select its `base` graph by ID. Post-edit, send `change.detect` IDs with `require_fresh:true`, `freshness_scope:"relations"` and a future deadline on the first call, then confirm `graph_freshness:"fresh"`.

On macOS, linked worktrees with a `.git` file, pollers and degraded watches, **every strict read requires a full reconciliation walk and a content hash check of every indexed source file**. Concurrent requests can share a pass if they join before it starts. This does not reparse every unchanged file. A missed deadline or unverifiable answer results in refusal.

On live native Linux and Windows watches, a strict read can reuse an earlier check. It creates and removes temporary handshake files in `.git` to confirm delivery of watcher events; editors watching that directory may see them. Readers can share a marker. Ordinary saves retain their normal debounce. Both platforms check file and directory identities and fall back to full verification for ambiguous timestamps, multiple hard links or missing evidence. Windows also rejects reparse points for reuse. After a branch change or a missed marker, expect a full check or refusal. On Linux, a new directory or queue overflow can make full checks necessary until the watcher restarts. Watch status reports the reason as `strict_relation_fallback_reason` in both normal text and JSON output. Authority loss is different from a missing fast path: a degraded watcher (`TierAuthority` false in the daemon) rejects strict reads outright, while a healthy watcher without the fast path falls back to full checks as above.

For dedicated/base graph reads, remove `require_fresh` (and its `wait_deadline`) to read the indexed graph as it is, without waiting for pending edits. Selecting `base` alone does not make that graph working-copy fresh. The same consistency controls are accepted inside a facade request's `options` or `arguments` object and inside `view`. Scope, checkout accessibility, catalog failures, and primary readiness are checked before disclosing an unsupported worktree capability.

For live source searches (`search.text` and lexical `search.symbols`), read `source_evidence.coverage` before treating zero matches as evidence of absence. `complete` means both admission walks agreed over a nonempty eligible scope and every searched file was independently verified (`corpus_complete:true`). `no_eligible_files` means nothing was searched; `excluded_by_policy` means the requested path spelling is excluded, **not** that the file exists. `limit_reached` is a verified checkout page cut by the result limit, with the limit fields and `count_is_exact:false`; it is not complete coverage. `partial` means the checkout scan or proof was interrupted (`partial_reason:"deadline_exceeded"`) or oversized text was skipped (`partial_reason:"oversized_file"`). A partial result sets `count_is_exact:false`, returns only a verified prefix of matches when there are hits, and **a partial zero never establishes absence**; `corpus_complete` is false in every partial case. `verified` means at least one checkout file was independently verified (not merely opened or read provisionally); `files_scanned` counts checkout text files actually searched, including empty text files but excluding binaries, oversized skips, interrupted files and verification-only reads. Separately granted files have their own `grant_evidence`: their rows are per-file verified, `files_scanned` is separate from the checkout count, and a deadline that stops grant work marks `grant_evidence.coverage:"partial"` with `partial_reason:"deadline_exceeded"` and `count_is_exact:false` instead of claiming unprocessed grants were verified or absent. `verified_per_file` covers the returned grant evidence, not unprocessed grants. If grant discovery is interrupted before eligibility is known, `partial_note` and `count_is_exact:false` report incomplete coverage without a `grant_evidence` claim.

When a live source search exceeds its file or byte resource budget and falls back to indexed search, the fallback freshness wait uses the remaining original deadline, including the default deadline when none was explicitly supplied. It does not receive a new wait budget. A late fallback may therefore have little or no time left to wait for publication.

Lexical `search.symbols` reads every file in scope and parses the ones that may hold the name. Its default deadline covers the reading; parsing can take longer in a large repository. A deadline the caller asked for ends both. When the deadline passes, or the checkout exceeds the resource budget and has no index of its own yet, the search reads only the files in which the index knows the name and those with pending edits. This step has up to 5 seconds of its own, also after a `wait_deadline`. Its rows are current declarations of the checkout, but the answer is `partial`, with `partial_reason:"deadline_exceeded"` or `"resource_budget"`. For the next 30 seconds, searches of that checkout under the default deadline go straight to this step; a narrower `path` or a later `wait_deadline` still searches every file. A call that sets both `require_fresh` and `require_exact` gets an error instead of a partial answer.

`search.files` searches indexed names and authorized file grants, not the filesystem. On a miss, `coverage:no_indexed_files` means no file names were available in scope. `query_path_excluded_by_policy:true` qualifies the literal repository-relative spelling of a name query, not all possible substring matches. Neither field proves a file exists or is missing on disk.

Defaults that were not required are still evaluated and reported under `degraded_capabilities`. A request the base corpus serves is exempt: the base is a plain whole index with no producer rows to read.

The capability vocabulary is closed — an unknown name is refused with `invalid_view_selector` rather than silently requiring nothing:

| Group | Ids |
|---|---|
| source | `source.snapshot`, `source.config` |
| graph | `graph.syntax`, `graph.resolution.local`, `graph.resolution.cross_repo`, `graph.incoming_edges`, `graph.similarity` |
| search | `search.symbols`, `search.content`, `search.vector`, `search.text` |
| lsp | `lsp.references`, `lsp.diagnostics`, `lsp.hover`, `lsp.rename`, `lsp.code_actions` |

Each is in one of five states for a given view: `complete`, `incomplete`, `building`, `unavailable`, `disabled_by_config`. A required capability in a terminal state (`unavailable`, `disabled_by_config`, or undeclared by the view) refuses the request with `capability_unavailable` — waiting cannot clear it. One that is merely `building` or `incomplete` refuses with `required_capability_incomplete`, which a retry can clear.

### Typed errors

Every refusal on the view path carries a stable code as the first token of the message. The codes are a wire contract — a client may switch on them, and none is ever reworded.

| Code | Meaning |
|---|---|
| `invalid_view_selector` | malformed selector — unknown kind or field, a non-string value, a missing required field, a ref name git itself would reject, a commit prefix that is shorter than 7 digits or ambiguous, or an unresolvable repository for a bare ref |
| `selector_conflict` | the selector carries a field its kind does not use, a freshness value inside `view` disagrees with one sent elsewhere in the request, or an absolute `path` filter is in a checkout the request does not search: a linked worktree, or the primary checkout when the request searches a worktree |
| `selector_out_of_scope` | the selector names a repository or checkout outside the caller's workspace |
| `ref_not_commit` | the selector resolved to an object that is not a commit |
| `ref_not_available_locally` | the ref or object is well-formed but the local object store does not have it |
| `view_building` | the view exists but is still being built; the response carries `build_token` and `retry_after` (2 s for a ref view) |
| `view_read_only` | the request would mutate a view that only serves reads |
| `capability_unavailable` | a required capability cannot be served by this view at all |
| `required_capability_incomplete` | a required capability exists but is still building or only partly populated |
| `checkout_inaccessible` | the checkout backing the view cannot be read — not registered, not ready, unmounted, or permission denied |
| `no_primary` | the family has no primary base graph to compose a view over |
| `source_object_missing` | the source bytes a result points at are gone from the object store |

A ref view that is rebuilding while already serving an older generation answers with that generation rather than refusing, marked `exact: false` with the `view_building` reason and the build token to poll — so the answer is never mistaken for the requested tree.

If there is no older generation, the refusal says the same in its message, for example `ref view refview-… is building as build <id> (number 3 in the build queue, waiting since 2026-01-01T00:00:00Z); retry after 2s`. The id is the `build_token` in the daemon log: `ref view manager: build waits for the daemon to warm up`, `build started` and `build ended`, each with the ref and the commit, the last one also with `outcome`, `duration` and the error, if any. A build does not survive its process. The next start logs the ones it found unfinished, and the next request for the view starts a new build with a new id.

### Tools

Checkout administration is one surface with two front doors; the CLI verbs under `gortex repos` call exactly these tools ([cli.md](cli.md#worktrees-and-checkouts)). Every destructive tool previews by default: a call without `confirm` reads the catalog, returns what would happen, and writes nothing.

Three of these verbs — `untrack_repository`, `forget_checkout` and `explain_view` — name their target explicitly, answer from catalog rows and read no graph, so they run **without binding the calling session's working directory to a checkout view**. Every other tool binds it first and refuses with `view_building` or `checkout_inaccessible` when that binding cannot be made.

These three must not carry that gate, because a broken binding is the state they exist for. `gortex untrack <path>` relays through an MCP session whose cwd IS the checkout being removed, so requiring discovery of that checkout to succeed first makes the verb unavailable exactly when the working copy is one git is slow to answer for — or no longer answers for at all — and retrying the removal does not make it any easier to discover. `explain_view` is the tool you reach for to find out why, so refusing it for the reason it was called to report leaves nothing to diagnose with.

A read that answers off the graph never joins them, however convenient it would be: serving it through an unbound cwd would answer from the wrong corpus.

| Tool | Description |
|------|-------------|
| `list_checkouts` | List the checkout families this daemon tracks — per family the primary corpus and epoch, its dedicated graphs, every registered working copy (mode, state, both reconciler clocks with their deadlines, path evidence, route, whether a build coordinator is live) and the views rooted in its graphs. `family` narrows by family id / graph id / repo prefix / a path inside a tracked repo; `checkout_id` or `path` narrows to one checkout with its route and newest view build. Reads the catalog only |
| `set_primary_checkout` | Make one corpus (`graph`: a graph id, repo prefix, or path) the base every automatic checkout of its family composes over. Previews the incumbent, the epoch, whether the move is accepted, and every checkout that must rebuild its layers; `confirm: true` runs it |
| `forget_checkout` | Remove one checkout (`path`: a path or repo prefix), its corpus and everything rooted in it. Unlike `untrack_repository` it never demotes the checkout into the family's automatic lane. Previews the closure; `confirm: true` runs it |
| `reconcile_checkouts` | Reconcile families against git and the filesystem now instead of waiting for the janitor — identities confirmed or allocated, the availability and removal clocks moved, build coordinators brought in line. `family` scopes it; omit for every family |
| `explain_view` | Explain which graph answers for one filesystem `path`: the checkout it binds to, how that checkout is served, its route and the generations behind it — or the step in the chain that could not be taken and left the base corpus to answer |

All five take `format` (`json` default, `gcx`, `toon`) and `max_bytes`.

## Live editor buffers (overlay sessions)

Editor extensions push in-flight (unsaved) buffers as **overlays**. Gortex composes a per-request **shadow view** on top of the immutable base graph and threads it through the tool dispatch context — every subsequent `tools/call` from the same MCP session reads through the shadow. Graph-walking tools (`find_usages`, `get_call_chain`, `analyze`, …) and source-reading tools (`get_symbol_source`, `get_editing_context`, …) all see the editor-buffer state without per-tool changes.

**Base is never mutated by overlay flow.** Concurrent sessions each see their own view; the file watcher's reindex passes don't race with overlay queries; cross-file edges from non-overlaid files into overlaid symbols are preserved.

| Tool | Description |
|------|-------------|
| `overlay_register` | Bind an overlay session to the current MCP session ID (idempotent) |
| `overlay_push` | Push (or update) a single file overlay; `base_sha` enables drift detection, `deleted: true` previews a delete |
| `overlay_list` | List every overlay attached to the session — path / size / deleted / base_sha |
| `overlay_delete` | Remove one overlay from the session |
| `overlay_drop` | Tear down the session and discard every overlay |
| `overlay_keepalive` | Refresh the session's idle timer without re-pushing buffer content; cheap option for debugger / wizard pauses |
| `compare_with_overlay` | Run `find_usages` / `get_callers` / `get_call_chain` / `get_dependencies` / `get_dependents` against base AND overlay; returns added / removed / common ID sets |

**Branching — N parallel speculative sessions off one baseline.** Each overlay session carries an active-branch pointer plus a branches map; every legacy overlay tool operates on the active branch, so callers that never touch branches see exactly one implicit `main` branch and behave unchanged. With branches, an agent can hold strategy A and strategy B simultaneously off the same baseline, evaluate each, and merge the winner.

| Tool | Description |
|------|-------------|
| `overlay_fork` | Clone the active (or named) branch into a new branch; optional `activate: true` flips the session pointer |
| `overlay_branches` | List every branch with active flag, file count, `base_sha` anchor count, parent, and `created_at` |
| `overlay_switch` | Flip the session's active branch |
| `overlay_merge` | Fold one branch into another (default target: `main`) or write the branch to disk through the same atomic-write + `base_sha` drift guard as `edit_file`. Same-path divergent content is refused without `force: true`; `force` resolves last-writer-wins |
| `overlay_drop_branch` | Delete a named branch — refuses to drop the active branch or the implicit `main` |
| `compare_branches` | Run `find_usages` / `get_callers` / `get_call_chain` / `get_dependencies` / `get_dependents` against two branches and report each side plus the delta |

HTTP transport mirrors the surface at `/v1/overlay/sessions/*`. The `/v1/tools/<name>` entry point resolves the caller's real session identity from `Mcp-Session-Id` (preferred) or `?session_id=` — this identity drives every per-session subsystem: tool-policy gating, token-stats accounting, notes/memory scoping, and so on. `X-Gortex-Overlay-Session`, when present, names an overlay cohort *within* the caller's own session (e.g. a CI harness orchestrating several overlay scopes from one connection) and scopes *only* overlay state — it never substitutes for the real session identity anywhere else. The session id is the capability and the cohort is a name under it: cohort state is stored under `<session-id>/<cohort>`, so naming the same cohort from another session reaches a different, empty overlay, never the first session's. The header is refused unless the request also carries a session id the daemon minted and still holds: with no session id the response is HTTP 400 `overlay_cohort_requires_session`, and with an unknown, expired, or ended one it is HTTP 404 `overlay_cohort_session_unknown`; a refused request creates no session and no overlay state. A cohort name is 1–64 letters, digits, `.`, `_` or `-`, starting with a letter or digit; any other name, in particular one containing `/`, gets HTTP 400 `overlay_cohort_invalid`. (The `gortex mcp --server` surface mints no MCP sessions, so it refuses every cohort.) Without the header, overlay state binds to the bare session id exactly as before. When the MCP session ends, `ReleaseSession` drops its own overlay and every `<session-id>/*` cohort it owns. One caveat: a request that passed the session check just before the session ended can still recreate its overlay or cohort after the drop; that state then lives until the idle TTL. A session's `/v1` calls do not refresh the MCP session's own idle timeout, so a harness that drives only `/v1` sees its session (and with it its cohorts) expire after the MCP idle window and then gets HTTP 404 `overlay_cohort_session_unknown`; keep the `/mcp` session alive or open a new one. The `/v1/overlay/sessions/*` routes stay bound to a session id and take no cohort: an id containing `/` (including an escaped `%2F`) is refused with HTTP 400, as is `POST /v1/overlay/sessions` with such a `session_id`. The same holds for `pr_review_context`'s explicit `session_id`; to simulate on a cohort, name it with the header instead. Idle TTL is a fail-safe (default 30 m, configurable via `GORTEX_OVERLAY_IDLE_TTL`); every tool call against a live overlay refreshes it.

## Speculative execution

Built on the same shadow-graph substrate, `preview_edit` and `simulate_chain` answer **"what would change if I applied this WorkspaceEdit?"** without ever touching disk or mutating the base graph. The input is a standard LSP `WorkspaceEdit` (`changes` / `documentChanges`), so any agent that already produces WorkspaceEdits for code actions can speculate on them directly. Per-step impact: touched files, added / removed / renamed symbols (non-trivial-signature rename heuristic), broken callers, broken interface implementors, blast-radius rollup, suggested test targets, and (when an LSP is configured) round-trip diagnostics restored to the on-disk state at simulation end.

| Tool | Description |
|------|-------------|
| `preview_edit` | Single-shot WorkspaceEdit → impact report. Optional `diagnostics: false` skips the LSP round-trip. `inherit_overlay: true` layers on top of the caller's current overlay |
| `simulate_chain` | Ordered sequence of WorkspaceEdits with per-step impact, cumulative rollup and per-step diagnostics delta. `stop_on_error: true` (default) stops on the first new ERROR-severity diagnostic. `keep: true` promotes the last reported step into a real overlay session bound to the caller |

For a valid edit, incomplete analysis does not discard observed breakage, diagnostics or the simulated overlay. Check `complete` and `incomplete_reasons` before treating empty results as safe. A partial impact reports `lower_bound: true`; `assessed: false` means no impact count was established. Invalid edits, unsafe paths, inconsistent overlay construction and request cancellation still stop the simulation.

## MCP resources (18)

Read-only, URI-addressable, no args. Clients that speak resources can `resources/subscribe` once and receive `notifications/resources/updated` after each graph re-warm — no polling.

| Resource | Description |
|----------|-------------|
| `gortex://session` | Current session state and activity |
| `gortex://stats` | Graph statistics (node/edge counts) |
| `gortex://schema` | Graph schema reference |
| `gortex://guide` | On-demand reference: LLM-provider matrix, capabilities, token-economy, analyze/search_ast catalogs, workflow |
| `gortex://guide/{topic}` | One guide section by topic (providers, capabilities, tokens, analyze, search_ast, resources, workflow) |
| `gortex://index-health` | Health score, parse failures, stale files |
| `gortex://workspace` | Workspace identity and discovered member set |
| `gortex://repos` | Tracked repo / project list |
| `gortex://active-project` | Active project name and member repos |
| `gortex://communities` | Community list with cohesion scores |
| `gortex://community/{id}` | Single community detail |
| `gortex://processes` | Execution flow list |
| `gortex://process/{id}` | Single process trace |
| `gortex://report` | High-level orientation — graph size, top languages/kinds, hotspot / dead-code / todo counts |
| `gortex://god-nodes` | Top 20 hotspots |
| `gortex://surprises` | Cycles + dead code + cross-community call hubs |
| `gortex://audit` | `audit_agent_config` with discovery defaults |
| `gortex://questions` | TODO / FIXME / XXX / HACK / QUESTION rollup grouped by tag and assignee |

The hotspot resources, `get_architecture`, `get_repo_outline`, `gortex_wakeup`, and
`analyze kind=hotspots` start graph analysis on demand. A cold response includes
`status: analysis_pending`, a message, and `retry_after_seconds`. Composite
reports also list the `pending_fields` so the graph size, languages, and other
available sections can be used immediately. The report uses `null` for counts
that have not been computed. The Markdown wakeup digest puts the retry hint first, including for short token budgets.

## MCP prompts (3)

| Prompt | Description |
|--------|-------------|
| `pre_commit` | Review uncommitted changes — shows changed symbols, blast radius, risk level, affected tests |
| `orientation` | Orient in an unfamiliar codebase — graph stats, communities, execution flows, key symbols |
| `safe_to_change` | Analyze whether it's safe to change specific symbols — blast radius, edit plan, affected tests |

`index_health` includes `last_first_index_drain` after a full shadow index has
persisted, keyed by repository prefix. Daemon status exposes the same snapshot
under `storage`, together with `dense_indexes_missing` when a failed seal owes
index repair. A drain records its actual window kind, node/edge counts, drain
and seal-call durations, completion time and any seal error. A coordinated
window seals at its outer boundary, so its per-repository seal call can be a
no-op. `wal_peak_scope=shared_store_drain_chunk_samples` identifies physical WAL
observations at the start, bounded graph/FTS chunks and seal boundaries. This
is a sampled peak on the shared store; concurrent repository work can contribute
and a peak between samples can be missed. Missing observations
are omitted, and these process-local snapshots reset when the store reopens.
