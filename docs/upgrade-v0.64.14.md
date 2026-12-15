# Upgrading to v0.64.14

## The store schema moves from version 44 to 50

The first start of this version upgrades the store in place through six schema
steps (45 to 50). Each step keeps the current analysis, so nothing is
re-indexed because of the schema. The upgrade is one-way: an older binary
refuses the upgraded store.

Back up the store if you might roll back. Stop the daemon and copy the store
with its matching configuration before you start the new version. To
downgrade, restore that backup before starting the older binary.

## The first start takes longer on large stores

Two of the steps rebuild an index, so the first start of a large store takes
longer and needs free disk space while it runs:

- Step 46 rebuilds the name index so workspace-scoped name reads stay on it
  (#2108). On a store with 919k nodes this took 12 s.
- Step 48 widens the repository histogram index (#2254). On a 31 GiB store it
  took 29.7–35.8 s and peaked at 1.33 GiB of memory, and the upgrade required
  6.32 GiB of free space.

Both figures come from the pull requests' own measurements, on a busy host for
step 46. Before it changes anything, the upgrade estimates the space it needs.
When the volume has less free space, the store refuses to open with `not enough
free disk space to upgrade the sqlite store schema` and names both byte
counts. Free space on that volume and start the daemon again.

## Files in 19 languages are re-extracted once

Extraction changed for Go, Rust, TypeScript, JavaScript, Python, PHP, C#, Java,
Kotlin, Swift, Dart, Scala, Ruby, Elixir, Thrift, Markdown, Org-mode, TOML and
dotenv files, so the first start re-extracts the files of those languages
once. Files of other languages keep their stored rows.

Go files are also restated: each one is re-derived from source without reusing
its earlier resolutions and is queued for semantic enrichment again, which
writes the current type-checked output. Nothing needs to be done.

## A bare-root graph moves to its HEAD worktree

A store whose graph was published under a configured bare repository root
moves that graph to the worktree on Git's symbolic HEAD branch at the first
startup or reload. See the [CLI reference](cli.md) for the checks the transfer
makes.

Take a consistent backup of the store and its matching configuration before
upgrading. The catalog records the transfer in a newer format, and older
binaries refuse it, including when rebuild is enabled. To downgrade, restore a
compatible backup before starting the older binary.

A transfer preserves the graph ID and primary role. Existing readers retain
their pinned data. New reads of the affected graph wait for recovery or report
the reason they cannot proceed. Startup and reload resume an interrupted
transfer after checking that the same checkout and configuration still exist.

Some development builds created the schema 45 transfer journal before it
recorded which tracking intent a transfer created. Opening such a store adds
the missing column even if a later upgrade already advanced the schema
version. Existing transfers retain their progress and take no ownership of
pre-existing tracking intents.

## Source edits acknowledge locally by default

The daemon's default `edit.ack` mode changes from `full` to `local`. An edit
now returns once it is committed to disk, the edited file's own view is exact
when available and the watcher has admitted the change, instead of waiting for
the whole admitted patch. A later edit can replace that view first, in which
case the response reports `readback_exact:false`. Edits that used to hit the
three-second publication budget, such as a change to a large, widely used file,
now return in a few hundred milliseconds. The response's `ack_mode` field
reports `local`.

Agents that read cross-file relations (callers, usages, impact, rename plans)
immediately after an edit may see them a few seconds stale. On large files under
heavy load the lag can be much longer: in our measurement, relations for an edit
to a large, widely used Go file took 4–16 s to catch up, and `full` mode did
not shorten that lag; it replied after its three-second cap with relations still
pending. Agents that need fresh
relations immediately should send `require_fresh:true`,
`freshness_scope:"relations"` and an absolute `wait_deadline` with the call; see
[Source mutation acknowledgement policy](mcp.md#source-mutation-acknowledgement-policy).
To restore the previous behaviour for every edit, set this in the daemon's
configuration and restart it:

```yaml
edit:
  ack: full
```

An explicit `edit.ack: local` or `edit.ack: full` keeps working as before, and
any other value is still rejected at startup.

## Symbol edits no longer report a pending symbol as missing

v0.64.13 fixed `edit_symbol` and `move_symbol` for a target that an earlier
edit of the same file had written but not yet published. The other tools that
take a symbol still answered `symbol not found`. Now `batch_edit`'s
`edit_symbol` op applies the edit, and `rename_symbol`, `safe_delete_symbol`
and `inline_symbol` return the retriable `symbol_edit_pending` error and write
nothing. A call that is cancelled while it waits for the file says so instead
of reporting the symbol as missing. See
[Symbol refactors versus whole-file lifecycle](mcp.md#symbol-refactors-versus-whole-file-lifecycle).

## Interrupted re-indexes recover on the next start

The store now records when a whole-repository re-index starts, and the
passes a startup defers until all repositories are loaded (resolve, the
contract pass and semantic enrichment). If the daemon is killed before that
work finishes, the next start sees the record and finishes the work before it
serves the repository as current. Previously, the change census could
take a repository that was half re-indexed, or that was missing passes, as
fresh. See [Warm restarts](architecture.md) for the recovery routes.

The schema step is one-way: an older binary refuses the upgraded store. To
downgrade, restore a backup taken before the upgrade.

The first start of this version gives a repository a full re-track if an
older binary was killed while re-indexing it through the path that deletes
the freshness row first. The new start reads the missing row as an
interrupted re-index. Nothing needs to be done. An older binary killed while
it re-indexed a repository on request (`index_repository`), which keeps the
freshness row until it finishes, leaves nothing this version can detect; run
`index_repository` on that repository again.

Automatic recovery is limited to three unfinished attempts per repository.
After that, the daemon stops retrying, logs `automatic recovery stopped`, and
reports the repository as `recovery stopped` in `gortex daemon status`,
`gortex repos` and `index_health`. Until then the repository is served as the
store holds it, so queries may be incomplete. Run `index_repository` on it once
the cause (for example, memory pressure) is dealt with.

## A source read of a symbol a pending edit removed returns a typed error

Between an edit's ACK and its graph publication, a source read
(`get_symbol_source`, or `read` with `operation:"source"`) of a declaration the
edit removed used to return recoverable guidance marked as an error, with
`condition`, `recoverable` and top-level `suggested_tools` keys and a message
that did not name the id. It now returns a typed error:
`error_code: symbol_not_found`, `message: symbol not found: <id>`, and `data`
with `id`, `reason: removed by pending edit`, `suggested_tools` and, when
there are candidates, `did_you_mean`. `isError` is unchanged. A client that
matched `condition` on this reply must read `error_code` instead, and a client
that reads only the first line of a not-found reply should first check whether
the text is a JSON object and read its `message`. After the edit is published,
the same read returns the plain `symbol not found: <id>` reply, as before.
`get_symbol` is unchanged. In the CLI, `gortex node` and `gortex call` start
the error message with the line `symbol not found: <id>` and put the JSON body
after it. See
[Reading a symbol that a pending edit removed](mcp.md#reading-a-symbol-that-a-pending-edit-removed).

## Idle linked worktrees park, and live ones are capped by memory

A linked worktree's build loop and file watcher now stop after 120 minutes with
no use and no uncommitted edit. Its route, reuse caches and language servers
stay, so reads keep being served from its published layers and the next use
resumes without a rebuild. The time of last use is kept in the store, so a
restart does not reset it; existing worktrees count as used at the upgrade.

The number of live worktree coordinators is also capped. By default the cap is
half the daemon's memory limit divided by 512 MiB per coordinator, between 2
and 16. Past it, the least recently used idle coordinator is parked. A worktree
that served a call in the last two minutes, one that is building and one whose
route is not ready are never parked. A `search_text` sent to a parked worktree
waits up to about 5 s for it to wake instead of answering unavailable.

The new settings, all under `views` in the daemon's configuration:

| Key | Default | Effect |
| --- | --- | --- |
| `views.coordinator_parking` | `on` | `off` keeps every coordinator and every worktree text index live, as before. |
| `views.idle_coordinator_minutes` | `120` | Minutes of no use before a build loop parks; `0` disables idle parking. |
| `views.max_live_coordinators` | `0` (derived) | Fixed cap on live coordinators, honoured as written. |
| `views.coordinator_memory_budget` | `0` (derived) | Memory in bytes the live coordinators may use together; the cap is this divided by 512 MiB. |
| `views.idle_checkout_days` | `7` | Days of no use before a worktree's layers are released; the next use rebuilds them. `0` disables the release. `GORTEX_IDLE_CHECKOUT_MINUTES` and `GORTEX_IDLE_CHECKOUT_DAYS` still override it. |

To keep the previous behaviour, set:

```yaml
views:
  coordinator_parking: "off"
  idle_coordinator_minutes: 0
```

## Language-server build trust has fewer sources

Build trust for language servers that run project code is now read only from:

- the environment of a daemon you start yourself (`gortex daemon start`, or the
  installed service). An embedded `gortex mcp` ignores
  `GORTEX_LSP_<SERVER>_TRUST_BUILD`, `GORTEX_LSP_TRUST_BUILD` and
  `GORTEX_ALLOW_LOCAL_BUILD_SERVERS`, and a daemon Gortex starts automatically
  is started without them. Each logs one warning naming the variables.
- your user config, when its resolved path is outside every served or tracked
  repository and outside the working directory. A user config inside a
  repository grants no trust and does not enable `mcp.allow_embedded`.
  `gortex config lsp-build-trust status` reports such a config as not used.

If you set a trust variable in an MCP client's configuration, move it to the
environment of the daemon you start, or use `gortex config lsp-build-trust`.
Deleting the user config now resets build trust: a running daemon writes its
tracked repositories back to the file, but not `lsp.build_trust`. Project roots
are compared as the same file, so a differently cased or linked spelling of a
trusted root matches. See
[Servers that run the project's build](lsp.md#servers-that-run-the-projects-build).

## Tool responses that clients may parse differently

- **A top-level `op` is refused on every facade** (#2089). A facade call that
  sent `op` instead of `operation` (`kind` for `analyze`) used to run the
  default or inferred operation. It now returns `invalid_argument` with
  `data.field: "op"` and `data.suggested_field`. `op` inside an `edit` batch
  item is unaffected.
- **Explicit JSON requests get JSON** (#2342). When a call asks for
  `format: "json"` or `output: {format: "json"}`, every tool now returns valid
  JSON. `explore` task answers come back as a JSON envelope instead of
  Markdown, and a handler that only produces text is wrapped as
  `{"tool":…,"format":"text","text":…}`. Repository exclusions and ignored
  options are merged into that JSON, and session notes move to
  `_meta.diagnostics` instead of extra plain-text content blocks. Calls that
  do not ask for JSON are unchanged.
- **`diff_context` pages its results** (#2353, #2372). The 50-symbol cap counts
  only declarations. Past it, and when a byte or token budget trims the page,
  the response carries `next_cursor` and `omitted_files` (files not yet
  returned, `0` on the last page) instead of collapsing to an empty `files`
  list. `total_files` is counted before truncation. New fields
  `source_omitted` and `_truncated_by_budget` say when bodies or rows were cut
  to fit. Untagged, malformed or stale cursors are refused.
- **REST tool calls from an untracked directory are refused** (#2373).
  `POST /v1/tools/{name}` now applies the same working-directory admission as
  MCP: an explicit cwd outside every tracked repository returns HTTP 400 with a
  `repo_not_tracked` structured error, and a configured repository that is
  still loading returns its typed, retriable HTTP 503 loading response. Calls
  that can track the directory still work. See [server.md](server.md).
