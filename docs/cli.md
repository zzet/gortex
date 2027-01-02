# CLI reference

```
gortex install               One-time machine-wide setup (user-level MCP, skills, hooks, daemon wiring)
gortex init [path]           Per-repo setup (.mcp.json, hooks, community routing, per-community SKILL.md)
gortex init --dry-run-intake Emit a privacy-safe intake manifest and exit before parsing/writes
gortex doctor                Zero-op state report: adapter drift, hook activity, adoption, savings (human or --json)
gortex mcp [flags]           Start the MCP stdio proxy (connects to or auto-starts the daemon; embedded fallback requires config opt-in; --server adds HTTP API)
gortex daemon start [flags]  Start the daemon; --http-addr <addr> (or daemon.http_addr in config) serves the HTTP/JSON API under /v1/* plus the MCP /mcp transport (--http-auth-token, --cors-origin)
gortex daemon <sub>          start / stop / restart / reload / status / logs / install-service / service-status / uninstall-service / server (multi-server roster)
gortex eval <sub>            Retrieval + coverage benchmarks — recall / embedders / pack / swebench / stdbench / tokens / baselines / parity (substrate; prefer `gortex bench` for the user-facing surface). `parity` measures per-language cross-file coverage against the committed baseline
gortex eval-server [flags]   HTTP server used by the swebench harness
gortex bench <sub>           User-facing benchmark suite — recall / tokens / tokens-efficiency / embedders / perf / daemon-latency / swebench / all
gortex audit [flags]         A-F repo health grade derived from per-symbol complexity-axis health score
gortex gain [flags]          Forward-looking per-call USD savings projection from the latest bench tokens output
gortex context [flags]       Generate portable context briefing for a task
gortex savings [flags]       Token-savings dashboard (Today / Last 7 days / All time + USD avoided)
gortex status [flags]        Show index status (per-repo and per-project in multi-repo mode)
gortex repos [--json]        List every tracked repo with git head-commit SHA, last-indexed time, and a freshness flag (MISSING when the path is gone; recovering, passes pending or recovery stopped while interrupted work is outstanding, listed under work_outstanding in --json; restamping / restamp failed during a workspace/project re-stamp)
gortex repos <sub>           families / explain-view / forget / reconcile / set-primary — worktree and checkout administration (see worktrees.md)
gortex track <path>          Add a repository to the tracked workspace
gortex untrack <path>        Remove a repository from the tracked workspace
gortex workspace <sub>       list [--json] / set / set-all — manage workspace + project slugs across tracked repos
gortex workspace deps <sub>  list / add / mode / remove — edit a repo's `cross_workspace_deps` on its entry in `~/.gortex/config.yaml` (operator-only; a block in the repo's own `.gortex.yaml` is ignored). Offline: it edits the file, then `gortex daemon reload`
gortex config exclude ...    add / list / remove entries in the effective ignore list
gortex config lsp-build-trust [off|project|global|status] [path]   turn language servers that run project build code on or off (user config only)
gortex query <sub>           Query the knowledge graph from the CLI
gortex prs [number]          List open PRs with a one-shot review-state classification, or deep-dive one PR's blast radius (gortex prs bundle <n> writes a reviewer graph bundle)
gortex review [path]         Review a changeset and print line-anchored inline comments + a BLOCK/REVIEW/APPROVE verdict (--diff, --base, --audience, --post)
gortex wiki [path]           Generate a multi-page markdown wiki (per-community + processes + analysis)
gortex docs [path]           Generate a "living docs" bundle (recent changes + ownership + stale + blame)
gortex export [path]         Export the graph to Cypher, GraphML, or Mermaid (--format mermaid --scope all)
gortex enrich <sub> [path]   churn / blame / coverage / releases / cochange / all — add Git history and test coverage data to the graph (needs a running daemon)
gortex githook <sub>         install / uninstall / status — manage post-commit, post-merge, and post-checkout hooks
gortex clean                 Remove Gortex files from a project
gortex telemetry <sub>       on / off / status — control anonymous, opt-in usage telemetry (off by default; honours DO_NOT_TRACK). ONNX Runtime is separate: GORTEX_ONNX_TELEMETRY=1 in the daemon environment permits it; DO_NOT_TRACK still forces it off
gortex guide [topic]         Print the reference guide (providers, capabilities, tokens, views, analyze, search_ast, resources, workflow) — same content as the gortex://guide resource
gortex version               Print version
```

## One-time machine setup

```bash
gortex install                      # interactive-free: MCP + skills + slash commands + sub-agents at ~/.claude/
gortex install --start --track      # also spawn the daemon and track the current directory
gortex install --no-hooks           # skip user-level hook installation
gortex install --hook-mode enrich   # hook posture: deny (default) | enrich | consult-unlock | nudge
export GORTEX_HOOK_MODE=enrich      # posture for the Claude Code plugin's hooks (set it where Claude Code starts)

# Daemon lifecycle (also spawned by `gortex install --start`):
gortex daemon start --detach        # spawn in background
gortex daemon start --detach --http-addr 127.0.0.1:7411 --log-level debug
                                    # HTTP requests need the token in ~/.gortex/http-token, or the one you configure.
                                    # --detach forwards every other flag to the background process,
                                    # so a detached start behaves like the same command without it
gortex daemon status                # PID, uptime, memory, tracked repos, sessions, server roster, search backend, warmup + enrichment progress
                                    # Answers while a track / reload / enrichment holds the daemon, with live
                                    # per-repo counts: the repo table is built without the controller lock.
                                    # The storage section lists, per repository, every full copy the store
                                    # holds and why: active, retention window, held by a named worktree or
                                    # ref view, or retired and waiting for cleanup (storage.stored_copies in
                                    # JSON). Sizes are estimated from maintained row counts, not measured.
                                    # When strict reads need full checks instead of the fast path, the reason
                                    # appears as strict_relation_fallback_reason in both the normal text
                                    # output and the JSON status.
gortex daemon status --exact        # recount nodes/edges from the store instead of reading the counters the
                                    # indexer maintains, and repair any that have drifted. Proportional to the
                                    # whole corpus — tens of seconds on a large store — so it waits without a
                                    # timeout, and waits for the busy daemon rather than serving a cached
                                    # answer. Routine status never scans.
gortex daemon stop                  # graceful shutdown; the graph store is already on disk
gortex daemon restart               # stop + start
gortex daemon reload                # re-read the global config AND every tracked repo's .gortex.yaml, pick up new/removed repos
gortex daemon logs -n 50            # tail daemon.log (background/service daemon: rotated; crash and raw stderr in daemon.stderr.log)

# Multi-server roster — let the daemon route to additional Gortex servers (local sockets or remote HTTPS):
gortex daemon server list                                                  # show ~/.gortex/servers.toml
gortex daemon server add work --url https://gortex.work.example --auth-token-env WORK_TOK
gortex daemon server remove work

# Auto-start at login (launchd on macOS, systemd --user on Linux):
gortex daemon install-service
gortex daemon service-status
gortex daemon uninstall-service

# Track / untrack repos (daemon-first dispatch; falls back to config-only when no daemon):
gortex track ~/projects/backend
gortex track --force /srv/all-projects   # a root the safety guard refuses (see multi-repo.md); records allow_broad_root: true
gortex untrack backend

# Per-repo status + daemon-wide status share the same command — it picks:
gortex status
```

`gortex daemon reload` prints `reloaded` on stderr for a complete reload or a
legacy acknowledgement. If the daemon reports pending changes or repository
errors, the command prints `reload applied but needs attention`, the counts
and each error on stderr. An accepted reload still exits successfully.
A pending removal can leave a repository accessible, so check `gortex status`
before relying on the removal. A rejected reload or an invalid reply returns
an error.

Untracking a linked checkout that is already automatic reports that no index
rows were removed. It does not restart cleanup of a former dedicated graph.

The index of a git repository is removed in the background after `untrack` has
answered. `gortex daemon status` shows the repository as `removing` until the
last row is gone.

Offline `untrack` requires a repository path; a bare prefix is resolved by the
running daemon. To recover from an unwanted warmup, stop first, then run
`gortex untrack /absolute/path/to/unwanted-repository`, and start the daemon
again. See [Recovering from a runaway warmup](onboarding.md#recovering-from-a-runaway-warmup).

When neither the config nor the daemon tracks the target any more, `untrack`
prints that it is not tracked, changes nothing and exits with code 0. The same
holds for a folder inside a tracked repository: `untrack` does not remove the
repository around it. Unless the folder has a `.git` of its own, it also prints
that repository's path and the command that removes it.

## Repository prefix collisions

A repository prefix identifies one indexed root. By default, it is the directory
basename. Tracking a different root with a prefix taken by another top-level
entry fails, even without a daemon. Tracking the same top-level root again is a no-op.

Linked worktrees of a registered or configured Git family are served
automatically. `gortex track <linked-worktree>` warns and returns without a
config change or track request. If a daemon is running, the warning also shows
the available `explain-view` state. To intentionally build a separate graph:

```bash
gortex track --as-worktree ~/projects/feature-checkout
```

When no checkout of the family is known yet, tracking a linked checkout keeps
that choice and identifies it as the family's tracked primary; prefer tracking
the default-branch checkout instead. While automatic checkout discovery is
pending, retry graph calls on the same session; no reconnect is needed. Inspect
`gortex repos explain-view <path>` rather than bootstrap-tracking the current
checkout. An uncovered session can still track an unrelated repository.

For an explicitly requested independent graph, the daemon names the new
corpus `<family-base>@<admin-name>`. The admin name comes from Git's
worktree metadata, not its current branch. The CLI uses the same rule offline,
including families tracked through a linked checkout or a bare repository.
An explicit `--name` takes precedence.

Give same-named directories distinct prefixes:

```bash
gortex track ~/projects/one/src
gortex track --name other-src ~/projects/two/src
```

The CLI checks top-level configured prefixes before saving a new entry.
Project-scoped entries are not checked before this save. The daemon checks the
live registry, which remains authoritative. A live rejection removes
only the entry the CLI just added. Other daemon failures can leave a config-only
entry for a later restart.

Older configs can already contain collisions. At startup, Gortex keeps the
live owner, or a configured catalog owner guarded by a base publication.
Otherwise config order decides. A legacy catalog row that points at the other
configured root is repaired without deleting corpus or generation payloads.
Gortex warns and skips the other entry without replacing the owner's config or corpus.
Give the skipped entry a unique `name` in the global config, then run
`gortex daemon reload`. `track --name` refuses a different name for an entry
already in config; it does not report a temporary rename as a saved change.
Untracking a configured but unloaded path removes only that config entry and
reloads the daemon. If it cannot verify which roots are loaded, it refuses
without changing config. Do not untrack the live owner just to resolve a
duplicate name. If the owner's path no longer exists, inspect the untrack
preview before confirming removal of its corpus.

Live collisions return `prefix_collision` and a non-zero exit with or without
`--wait`, including while another track holds the controller lock. The error
names the owner. A warmup loser does not change the owner's corpus, workspace
configuration, watcher or pending base publication. Probes report the collision
instead of presenting that root as loading or already tracked.

An unresolved configured alias is not proof of a new root. If startup has not
finished resolving those identities, retry after that resolution completes;
Gortex leaves the tracking configuration unchanged rather than adding a second
entry for the same physical directory.

## Per-repo setup

```bash
cd ~/projects/myapp
gortex init                             # writes .mcp.json, .claude/settings.*, CLAUDE.md with community routing
gortex init --analyze                   # also index first for a richer CLAUDE.md overview
gortex init --no-skills                 # skip community-routing generation
gortex init --skills-min-size 5 --skills-max 10   # tune the generator
gortex init --hooks-only                # (re)install repo-local hooks only, skip everything else
gortex init --no-hooks                  # full init but skip hook installation
gortex init --team                      # enable the Claude Code plugin for the whole team: marketplace and plugin
                                        # in the committed .claude/settings.json (see installation.md)
gortex init --dry-run-intake --json     # inspect admitted/skipped corpus buckets; no parsing/storage/writes,
                                        # no raw paths or file contents in the report
gortex init --lsp-build-trust project   # turn build-running language servers on for this repository
                                        # (off | project | global; unset leaves your setting unchanged)

# Standalone mode requires `mcp.allow_embedded: true` in the user-level config.
# `--no-daemon` is deprecated and does not bypass the opt-in.
gortex mcp --index /path/to/repo --watch
# Keep the embedded notebook in the user cache outside this checkout.
gortex mcp --index /path/to/repo --private-notebook

# Never use the embedded server, even when it is globally allowed; answer the
# host until a daemon connects.
gortex mcp --proxy
```

A bare repository's directory is not a working copy. In the common layout
`git clone --bare <url> repo/.git` with worktrees `repo/main`, `repo/<branch>`,
running `gortex init`, `gortex track` or `gortex mcp --index` in `repo/` acts on
the worktree that has the repository's HEAD branch checked out (or on its only
worktree), exactly as `cd repo/main && gortex init` would: that checkout's
`.gortex.yaml`, `.gitignore`, files, agent config and global-config entry. The
command refuses, with a `cd <worktree>` hint, when the repository has no
worktree at all, or several and none on the HEAD branch. The MCP
`track_repository` tool maps the same way, after the agent-root checks.

A bare root already in the global config (registered by an older release) is
mapped by the daemon at every load — warmup, reconcile, `gortex daemon reload`
and track — without rewriting the config: the HEAD worktree is indexed under
the entry's own prefix (its `name:`, or the bare directory's name), so symbol
IDs, notes and scoping keep that prefix. The first load re-indexes the prefix in
place, replacing what the older release indexed there (every worktree). When no
single worktree can stand in — for example after a `git checkout <sha>` in
`main/` with a second worktree present — the daemon logs the worktrees, keeps
the prefix's existing index and retries on its next pass. A bare entry whose
HEAD worktree is also configured on its own is skipped in favour of that entry.

If the bare root already owns a published graph, startup or reload verifies the
Git family and the checkout on its HEAD branch before moving publication
authority. The graph keeps its ID and prefix. Requests for that graph stay
pending while Gortex rebuilds the working index and publishes a new committed
base. A feature checkout must also publish its own current relationship view.
An independent owner, a detached checkout or an ambiguous mapping cannot
authorize this transfer. If the recorded mapping changes during recovery,
restore the original checkout and configuration before retrying.

Every index walk skips worktrees of the same repository nested under the root
it indexes; checkouts of other repositories and submodules are walked as before.

Language servers that run the project's own build code (sourcekit-lsp, the C#
servers, kotlin-language-server, ruby-lsp / solargraph, zls, ocamllsp,
lua-language-server, haskell-language-server, elixir-ls, pyrefly) are off by
default: any agent with access to Gortex could make them run code as you. When
any is installed, the `gortex init` wizard has a screen that lists them and
asks whether to keep them off (the default), turn them on for this project, or
turn them on for every project; `--lsp-build-trust off|project|global` does the
same without the wizard. The choice is written to your user config
(`~/.gortex/config.yaml`, `lsp.build_trust`), never to the repository. Change
it later with `gortex config lsp-build-trust off|project|global [path]`, or
check it with `gortex config lsp-build-trust status [path]`. `project` also
clears the global setting and `off` also removes a parent project entry that
covered the path, so the result is exactly the mode asked for; each change
prints the setting now in effect and warns about trust variables set in the
environment. Turning servers on needs no restart; after turning them off, a
server already running keeps running until `gortex daemon restart`. See
[lsp.md](lsp.md#servers-that-run-the-projects-build).

`gortex init` builds its index in a temporary store that it removes on exit,
including on the first Ctrl-C or SIGTERM while the store is in use (send it
again to exit at once). Stores left behind by a killed run on the same host are
removed by the next `gortex init`.

### Read selected files outside a repository

To make a particular file available to a repository, run
`gortex file-grant /absolute/path/to/notes.md`. The command prints a YAML list
item with the original path, resolved target, and physical file identity. Place
that item under `file_grants` on the owning repository in your **user-level**
Gortex configuration, then run `gortex daemon reload`. With named projects,
only grants on the active project’s repository entries participate. A repository checkout
cannot configure its own external grants.

The owning repository's scoped `search.files` catalog includes the original
filename. `search.text` searches current verified file content, including
literal and regular-expression queries, subject to the normal redaction and
size limits. When search verifies the checkout from disk, its file and byte limits
cover both the checkout and the grants. On an indexed search, unpublished
files and grants share those limits. If a grant exceeds either budget, the search returns an
error. Repeated grants for one path produce one result per matching line.
Files already in the selected repository use their usual editor overlays.
An external alias to one of those files also shows unsaved edits in the
current session. Search reports an error if it cannot verify an in-scope grant.
A search that verifies the checkout from disk reports that evidence in
`source_evidence` and reports grants separately in `grant_evidence`, because each
grant is verified on its own rather than in the checkout snapshot.
`read.file` accepts the exact original absolute path. These
entries are assembled at query time. Symbols, embeddings, and historical Git
views do not include them. An explicit worktree or base view also keeps its
own file set. The multi-repository daemon requires a workspace-bound session.

A grant adds no filesystem roots and confers no write access. An adjacent file
or another spelling of the same target needs its own grant. To revoke the
grant, remove the list item and reload the configuration. New reads and
searches use the reloaded configuration. Edits made in place remain visible.
After a rename, replacement (including an editor's atomic save), or symlink
retarget, inspect the file again and replace the YAML entry. Identity checks
require creation-time and file ID metadata on macOS, Linux, or Windows.
Filesystems without the required metadata cannot grant a file.

## Repository inventory (`gortex repos`)

`gortex repos` (and `gortex repos --json`) lists every repository registered in
`~/.gortex/config.yaml` with its current git `HEAD` commit, the base-corpus
`repo_index_state` row from the SQLite store, and any durable `work_outstanding`
records (`recovering`, `passes pending`, `recovery stopped`).

When a daemon is running, `gortex repos` also makes a best-effort daemon probe
(`ControlProbe`) to read each repository's live `tracked_repos[].restamp_state`.
If no daemon is reachable or the probe times out, the command falls back cleanly
to the store rows alone. A repository whose workspace or project slug changed
displays `restamping` while the background re-stamp/re-index is running or
retrying (ahead of the re-track work record the re-stamp itself creates), or
`restamp failed` once retries are exhausted (and emits `"restamp_state":
"restamping" | "failed"` under `gortex repos --json`). A `restamp failed` state
remains until the next `gortex daemon reload`, `gortex track`, `gortex untrack`,
or `gortex daemon restart`.

## Worktrees and checkouts

Checkout and worktree administration lives under **`gortex repos`** — there is no
`gortex checkouts` command. Each subcommand is a thin shell over one daemon tool,
so the CLI and an agent over MCP get the same answer from the same handler; see
[mcp.md](mcp.md#worktree-views-and-checkouts) for the tools and their payloads.

| Command | MCP tool | Argument |
|---|---|---|
| `repos families` | `list_checkouts` | none |
| `repos set-primary <graph\|prefix\|path>` | `set_primary_checkout` | the corpus to promote |
| `repos forget <path\|prefix>` | `forget_checkout` | the checkout to remove |
| `repos reconcile [family\|prefix\|path]` | `reconcile_checkouts` | one family; omit for every family |
| `repos explain-view <path>` | `explain_view` | a filesystem path |

All five accept `--index` / `--repo <path>` (default `.`) to name the repository
the daemon must track, and `--format text|json` (default `text`). `set-primary`
with an absolute path uses that path instead of the current directory, so it
works from anywhere. The `--json` flag on the bare `gortex repos` table is
unrelated and does not apply here.

```bash
gortex repos families                              # the families in this folder's workspace
gortex repos families --family backend --format json
gortex repos explain-view ../feature-worktree/internal/auth/login.go
gortex repos reconcile                             # reconcile every family now
gortex repos forget ../old-worktree                # preview
gortex repos forget ../old-worktree --confirm      # run it
```

**`families`** reads the catalog and stats nothing on disk. It lists the families
that have a graph in the workspace of the folder it runs in, or of the repository
`--index` names, and only that workspace's graphs, checkouts and views. A primary
corpus in another workspace prints as `primary: (in another workspace)`
(`primary_in_other_workspace` in the JSON), without its name or path; `(none)`
means the family has no primary. Per family it prints
the primary corpus and its epoch, every dedicated graph (`primary`, `served`,
active generation), every registered working copy (`<effective mode>/<state>`,
its HEAD — `detached@<short sha>` when there is no ref — graph, whether a build
coordinator is live, tracking intents, the route with its epoch and commit /
dirty generations, both reconciler clocks with their deadlines, and the last path
evidence), and the ref and commit views rooted in its graphs. `--family` narrows
to one family by family id, graph id, repo prefix, or a path inside a tracked
repository. Run `repos reconcile` first for a fresh look at the filesystem.

**`set-primary`** and **`forget`** preview by default and write nothing. Both
close the preview with the command that carries the same request through, so the
`--confirm` run is a copy-paste rather than a re-derivation.

- `set-primary` previews the incumbent, the family's epoch, whether the move
  would be accepted, and every automatic checkout that has to rebuild its layers
  over the new base. Confirmed, it reports how many rebuilt and which kept their
  old route because they could not finish in time.
- `forget` previews the plan, the closure it would remove, what it would keep,
  and any blockers — an intent another tracking source still holds blocks it.
  Confirmed, it reports the revoked intents and the removed node and edge counts.
  It is the deliberate removal: unlike `gortex untrack` it never demotes the
  checkout into its family's automatic lane. Like `untrack`, `forget` requires
  the checkout root or prefix directly: neither climbs from a subdirectory to
  the repository around it.

**`reconcile`** runs the pass the janitor runs on its own schedule: identities
are confirmed or allocated, the availability and removal clocks move, and the
build coordinators are brought in line with the verdicts. It prints one row per
checkout (`admin name`, action, path) and closes with a summary line — families
reconciled, checkouts removed, coordinators live, generations retired, view
generations retired.

**`explain-view`** walks one path's binding chain: the checkout the path binds
to, the graph that answers for it, the route and the generations behind it,
whether a composed view served it, and — when none did — the step in the chain
that could not be taken and left the base corpus to answer.

## Query subcommands

```
gortex query symbol <name>              Find symbols matching name
gortex query deps <id>                  Show dependencies
gortex query dependents <id>            Show blast radius
gortex query callers <func-id>          Show who calls a function
gortex query calls <func-id>            Show what a function calls
gortex query implementations <iface>    Show interface implementations
gortex query usages <id>                Show all usages
gortex query stats                      Show graph statistics
```

All query commands support `--format text|json|dot` (DOT output for Graphviz visualization).

## Pull-request review

GitHub credentials are checked in order: `GH_TOKEN`, `GITHUB_TOKEN`, then the
GitHub CLI login only if you set `GORTEX_USE_GH_AUTH=1`. After `gh auth login`,
use `export GORTEX_USE_GH_AUTH=1` in Bash or Zsh, or `$env:GORTEX_USE_GH_AUTH = '1'` in PowerShell.
`gortex prs` fetches the PR list from the CLI; `--triage` and `--conflicts` fetch in the daemon.
A deep-dive or bundle can fetch files locally or delegate to the daemon.
Start or restart the daemon with its own credentials under the same OS
account with `gh` on `PATH`. For trusted installations inside a Git checkout,
set `GORTEX_GH_PATH` to the absolute executable path before starting the daemon.
Live `review --post` uses the daemon's credentials
to write comments. See [GitHub authentication](actions/README.md#providing-a-github-token-to-the-daemon).

```bash
# Triage the review queue — open PRs with CI rollup, review decision, age, and a
# one-shot review-state label (DRAFT / BASE_MISMATCH / CHANGES_REQUESTED / APPROVED
# / STALE / READY).
gortex prs
gortex prs --triage                     # rank open PRs by risk (daemon)
gortex prs --conflicts                  # suggest a merge order (daemon)
gortex prs --worktrees                  # flag PRs whose head branch is checked out locally
gortex prs --base main --format json    # override the base branch; machine-readable output

# Deep-dive one PR: join its changed files against the graph for blast radius + risk.
gortex prs 1234                          # needs a running daemon that tracks the repo

# Write a reviewer graph bundle (impact + privacy-safe receipt + ranked reviewers).
gortex prs bundle 1234 -o pr-1234.json   # deterministic for an unchanged PR — diffable in CI

# Review a changeset → verdict (BLOCK / REVIEW / APPROVE) + line-anchored inline comments.
gortex review                            # unstaged changes (default scope)
gortex review --base main                # compare HEAD against a ref
gortex review --diff - < patch.diff      # review a pasted unified diff from stdin
gortex review --use-llm                  # fold in LLM-found findings (needs a configured provider)
gortex review --audience agent           # terse machine-first packet (vs the default human render)
gortex review --base main --post --pr 1234   # post the gated findings as inline PR comments (secrets redacted)
```

The deterministic correctness rulepack always runs (graph-grounded to drop false positives); `--use-llm` adds LLM findings relocated to exact lines. Posting to a public / fork PR is opt-in via `--confirm-public`; `--dry-run` prints the already-redacted payloads without any network call. The same surface is exposed to agents over MCP — see [mcp.md](mcp.md#pr-review).

## Full tool surface from the CLI

The verbs below give the `gortex` CLI parity with the daemon's MCP tool surface — the same handlers back both front doors. Each verb is a thin shell over one MCP tool on the daemon that owns the repo, so a skill (or a shell script) can drive the whole graph-query, edit-safety, and memory workflow with **no MCP transport mounted and no tool schemas loaded into the model's context**. Every group accepts `--index`/`--repo <path>` (default `.`) to name the repository the daemon must track, and `--format` to pick the wire format.

Because the daemon dispatches a tool call **by name** regardless of which tools are eagerly published, every MCP tool is reachable from the CLI even under the lean `core` preset — including tools that are otherwise [deferred behind `tools_search`](mcp.md#tool-discovery-lazy-mode). `gortex call <tool>` is the generic escape hatch; the dedicated verb groups are ergonomic front-ends over the most-used tools.

### Shared structured-input convention

The edit verbs that take a JSON-shaped parameter (an array of changes, a WorkspaceEdit, a steps/edits array, a ranges array) accept it three interchangeable ways — pick whichever suits the caller:

- **inline** — `--<name> '<json>'` (e.g. `--workspace-edit '{…}'`)
- **file** — `--<name>-file <path>` (e.g. `--edits-file ./edits.json`)
- **stdin** — `--<name> -` (a lone `-` reads the JSON from stdin)

The bytes are validated as well-formed JSON before the call. The same `inline / -file / -` triad covers `verify`'s `--changes`, `preview`/`contract`'s `--workspace-edit`, `simulate`'s `--steps`, `batch`'s `--edits`, and `contract`'s `--ranges`.

### `--arg` coercion (`call` and `analyze`)

`gortex call` and `gortex analyze` assemble their argument object from `--arg key=value` pairs (repeatable). Coercion is deterministic:

| Token | Lowered value |
|---|---|
| `key=true` / `key=false` | bool |
| `key=42` / `key=1.5` | number |
| `key=null` | null |
| `key=[…]` / `key={…}` | parsed JSON array / object (falls back to the literal string if it doesn't parse) |
| `key:=<raw>` | the right-hand side is parsed as raw JSON — `version:="1.0"` stays the **string** `"1.0"` |
| `key=` | the empty string |
| anything else | string |

The separator is chosen by the **key** position: `:=` opens a raw-JSON token only when it comes before the first `=`. A `:=` inside the value is ordinary text, so `--arg task=Dim x := 5` passes the snippet through verbatim.

Repeating a key replaces the earlier value. For `call`, a base object can also come from `--json '<obj>'`, `--json-file <path>`, or `--json -` (stdin); precedence is **file < `--json` < `--arg`** (last wins per key).

### `gortex call <tool>` — invoke any tool by name

The generic relay: invoke any tool the daemon's MCP surface registers, even one with no dedicated verb. Best-effort name validation runs against the live catalog (an unknown name lists the nearest matches and points at `gortex tools search`); calling a mutating tool prints a one-line stderr note unless `--quiet`.

| Flag | Meaning |
|---|---|
| `--arg key=value` | one argument, repeatable; coercion table above |
| `--json '<obj>'` / `--json -` | base object inline or from stdin |
| `--json-file <path>` | base object from a file |
| `--format json\|gcx\|toon\|text` | wire format forwarded to the tool (default `json`). `json` always prints parseable JSON: a tool that answers in prose — `explore` with `operation: "task"`, which renders a markdown page — is wrapped as `{"tool":…,"format":"text","text":…}`. Use `--format text` for the page itself. |
| `--dry` | print the lowered argument object + target tool **without** calling the daemon (works offline) |
| `--quiet` | suppress the mutating-tool stderr note |
| `--legacy` | use the historical handler contract for a name shared by the compact and legacy surfaces (`analyze`, `explore`, `review`, `ask`) |

### Compact-surface mirror for Bash-only harnesses

Use this path only when a coding harness exposes Bash but does not
expose Gortex MCP functions natively. An MCP-capable host MUST call the
compact MCP tools directly. A Bash-only harness MUST use `gortex call`,
which accepts the same compact tool names and argument objects without
translating them to legacy names.

The 21 public names select the compact contract by default. Existing scripts
that call a shared legacy name can retain its historical schema with
`gortex call --legacy analyze ...`; dedicated legacy names already select the
legacy-compatible connection automatically.

A strict dedicated read retries from the checkout CWD (omit `view`) or
passes the selector as `view` with its `graph_id`, keeping both flags and
the deadline — for `change.impact`, `relations.callers`, `relations.usages`,
`relations.references`, `relations.dependencies`, `relations.dependents`,
`relations.implementations`, `trace.call_chain` and `trace.walk` only:

```bash
gortex call relations \
  --arg operation=callers \
  --arg target='{"symbol":"internal/auth/login.go::Login"}' \
  --arg options='{"require_fresh":true,"require_exact":true,"freshness_scope":"relations","wait_deadline":"<RFC3339>"}' \
  --arg view='{"kind":"base","graph_id":"<dedicated-graph-id>"}'

# Post-edit symbol check: deadline on the first call.
gortex call change \
  --arg operation=detect \
  --arg source='{"scope":"all"}' \
  --arg require_fresh=true \
  --arg freshness_scope=relations \
  --arg wait_deadline='<RFC3339>'
```

The persistent `--require-fresh` flag sets `require_fresh` on the request
and adds the CLI exit-4 policy when the requested tier remains pending or
failed; a raw `--arg require_fresh=true` is dispatch only (the server
waits, with no exit-4 policy). `gortex guide views` prints the full
view/freshness rules, including ordinary scoped waits versus strict
whole-reader proof and watcher-authority loss.

```bash
# Read an uncompressed source file.
gortex call read \
  --arg target='{"file":"internal/mcp/server.go"}'

# Search for a symbol.
gortex call search \
  --arg operation=symbols \
  --arg query=Server.addTool

# Discover the exact schema for one operation.
gortex call capabilities \
  --arg domain=read \
  --arg operation=file \
  --arg detail=schema

# Preview an edit without writing the file.
gortex call edit \
  --arg target='{"file":"README.md"}' \
  --arg 'match=old text' \
  --arg 'replacement=new text' \
  --arg dry_run=true
```

Because `target` starts with `{`, normal `--arg` coercion parses it as
a JSON object. `--json` can supply the whole argument object instead.
The edit example's `--arg dry_run=true` calls the tool and asks the
tool to preview the mutation. CLI `--dry` is different: it only prints
the lowered request and never contacts the daemon.

Non-dry calls require a running daemon that tracks the repository. Use
the shared `--index`/`--repo <path>` selector when the target repository
is not the current directory. The direct mirror covers all 21 compact
names listed in [`mcp.md`](mcp.md#compact-mcp-surface) and negotiates
the compact surface for that daemon connection without changing global
configuration. Operations under `session` are connection-scoped; a
one-shot `gortex call` connection closes after the result, so use a
persistent native MCP session when later calls must observe that state
or receive subscriptions.

### Legacy and full-catalog examples

The same relay can call a legacy or deferred tool explicitly when a
compatibility workflow requires it:

```bash
gortex call smart_context --arg task="add rate limiting to the login handler"
gortex call find_usages --arg id="internal/auth/login.go::Login" --format gcx
gortex call overlay_push --json-file ./buffer.json          # reach a deferred tool by name
gortex call edit_file --arg path=README.md --arg old_string=foo --arg new_string=bar --arg dry_run=true
```

### `gortex tools …` — discover & describe the surface

| Verb | MCP tool | Key flags |
|---|---|---|
| `tools list` | `tool_profile` | `--category <c>`, `--mutating`, `--preset compact\|core\|edit\|nav\|readonly`, `--format text\|json` |
| `tools search <q>` | `tools_search` | `--limit <n>` (default 10) — ranks the deferred surface |
| `tools describe <name>` | `tools_search select:<name>` | prints the tool's full parameter schema |
| `tools receipt` | `tool_profile` | `--format yaml\|json` (default `yaml`) |

`tools list` prints a `NAME · CATEGORY · R/W · PRESETS · SUMMARY` table. `tools receipt` emits a **context-budget receipt** — transport, advertised vs deferred tool counts, and `registered_tool_schemas: 0` — the auditable record that driving Gortex through the CLI mounts no tool schemas into the model's context. Searches and describes are inspection-only: they never promote a tool into the live set.

### `gortex edit …` — edit-safety verbs

The daemon's safe-edit surface as CLI verbs. The read-only verbs (`context`, `verify`, `plan`, `preview`, `simulate`, `guards`, `tests`, `contract`, `rename`) never write; the mutating verbs (`apply`, `symbol`, `batch`, `safe-delete`) touch the working tree.

| Verb | MCP tool | Key flags |
|---|---|---|
| `edit context <file>` | `get_editing_context` | `--detail brief\|full`, `--compress` |
| `edit verify` | `verify_change` | `--change 'id=newsig'` (repeatable sugar) **or** `--changes` / `--changes-file` / `-`; `--compact` |
| `edit plan` | `get_edit_plan` | `--ids <csv>` (required), `--depth` (default 3) |
| `edit preview` | `preview_edit` | `--workspace-edit` / `--workspace-edit-file` / `-`; `--no-diagnostics`, `--inherit-overlay` |
| `edit simulate` | `simulate_chain` | `--steps` / `--steps-file` / `-`; `--keep`, `--no-stop-on-error`, `--inherit-overlay` |
| `edit batch` | `batch_edit` | `--edits` / `--edits-file` / `-`; `--dry-run`, `--compact`. Each edit selects one of five ops: `edit_symbol`, `edit_file`, `create_file` (whole file), `move_file` (whole file), `delete_file` (whole file) |
| `edit apply <file>` | `edit_file` | `--old`, `--new` (required), `--replace-all`, `--dry-run`, `--allow-parse-errors`, `--expected <n>` |
| `edit symbol <id>` | `edit_symbol` | `--old`, `--new` (required), `--dry-run` |
| `edit rename <id>` | `rename_symbol` | `--to <name>` (required), `--dry-run` |
| `edit guards` | `check_guards` | `--ids <csv>` (required), `--compact` |
| `edit tests` | `get_test_targets` | `--ids <csv>` (required), `--depth` (default 3) |
| `edit contract` | `change_contract` | `--source auto\|diff\|edit\|symbols\|ranges`, `--lens api`, `--risk-gate`, `--ack`, `--base <ref>`, `--workspace-edit*`, `--symbols <csv>`, `--ranges*` / `--path` + `--start-line` + `--end-line` |
| `edit safe-delete <id>` | `safe_delete_symbol` | **dry run unless `--apply`**; `--force`, `--cascade off\|preview\|apply`, `--cascade-into-tests`, `--propagate` |

```bash
gortex edit context internal/auth/login.go --compress
gortex edit verify --change 'internal/auth/login.go::Login=func(ctx context.Context) error'
gortex edit apply README.md --old "old text" --new "new text" --dry-run
gortex edit safe-delete 'internal/legacy/old.go::Unused' --propagate   # dry run; add --apply to commit
```

### `gortex memory …` — session & durable memory

Session notes are scoped to a session and survive context compactions; durable memories are workspace-wide and survive daemon restarts and team rotation.

| Verb | MCP tool | Key flags |
|---|---|---|
| `memory note` | `save_note` | `--body`, `--symbol`, `--file`, `--tags`, `--links`, `--pin`, `--id`, `--no-autolink` |
| `memory notes` | `query_notes` | `--symbol`, `--file`, `--tag`, `--text`, `--session`, `--since`, `--limit`, `--pinned` |
| `memory distill` | `distill_session` | `--session`, `--max-symbols`, `--max-files`, `--max-tags`, `--max-recent` |
| `memory store` | `store_memory` | `--body`, `--title`, `--symbols`, `--files`, `--tags`, `--kind`, `--source`, `--importance`, `--confidence`, `--pin`, `--supersedes`, `--scope`, `--id`, `--no-autolink` |
| `memory recall` | `query_memories` | `--symbol`, `--file`, `--tag`, `--kind`, `--source`, `--author`, `--text`, `--since`, `--min-importance`, `--pinned`, `--include-superseded`, `--limit`, `--scope` |
| `memory surface` | `surface_memories` | `--task`, `--symbols`, `--files`, `--limit`, `--min-score`, `--include-superseded`, `--scope` |

```bash
gortex memory surface --task "fix the auth bug" --symbols internal/auth/login.go::Login
gortex memory store --kind invariant --importance 5 --symbols pkg/foo.go::Bar \
  --body "Bar must hold the lock before mutating the cache"
gortex memory note --tags decision --body "chose token bucket over leaky bucket because of burst tolerance"
```

### `gortex instructions …` — instruction profiles

An **instruction profile** bundles four agent-facing surfaces, generated from one table so they cannot drift: the instructions body (`~/.gortex/instructions/<name>.md`, @-included into `~/.claude/CLAUDE.md` through an `active.md` byte copy), the MCP tool preset sessions default to, the installed skills subset, and the hook-verbosity tier. Three profiles ship: `core` (balanced default), `localization` (lean code-finding surface: ~2 KB body, ~10 read-only tools, 3 skills, lean hooks), `full` (maximum guidance: the ~34-tool dev-cycle preset eager).

| Verb | Effect |
|---|---|
| `instructions list` | profiles with the active marker, body bytes, preset, skills count, hook tier |
| `instructions show <name>` | print one profile's instructions body |
| `instructions switch <name>` | atomically repoint `active.md`, record the state, reconcile installed skills |
| `instructions regen` | re-derive the profile files from the running binary (selection unchanged) |

Switching applies to **new sessions only** — the @-include, `tools/list`, and skills all load at session start. A forwarded `GORTEX_TOOLS` or an operator-pinned `mcp.tools` config always beats the profile's preset (see [`mcp.md`](mcp.md#restricting-the-tool-surface-presets)); `GORTEX_INSTRUCTIONS_PROFILE=<name>` pins the profile per process tree (benchmarks, CI).

```bash
gortex instructions list
gortex instructions switch localization   # lean machine: diet body + 10-tool surface + lean hooks
gortex instructions switch core           # back to the balanced default
```


Generated instruction profiles record the binary version that produced them.
On daemon startup, an existing managed installation refreshes after an upgrade;
its saved active selection stays unchanged, even when the daemon process has a
`GORTEX_INSTRUCTIONS_PROFILE` override. The refresh applies to new sessions.
A second start leaves already-current files unchanged.

Automatic refresh accepts only recorded generated files or exact known legacy
profile bodies from v0.64.10 and v0.64.11. It preserves customized, unrecognized or symlinked files and
logs how to resolve the conflict; the daemon continues serving. Back up and move
conflicting generated files aside, then run `gortex instructions regen` to
restore them and record the current version. Keep personal guidance in your
agent's user-managed instructions rather than editing generated profile files.


### `gortex analyze` — unified analysis dispatcher

`gortex analyze --kind <k>` runs the daemon's `analyze` dispatcher. `gortex analyze kinds` lists the valid kinds (no daemon needed). Typed flags (`--limit`, `--compact`, `--path-prefix`, `--format json|gcx|toon|text`) are shortcuts for common parameters. `--limit` and `--path-prefix` apply only to the kinds that read them: `hotspots`, `dead_code` and `pagerank` take a limit, for example, while `todos` and `cycles` ignore it. Other parameters ride on `--arg key=value` (same coercion as `call`, and a `--arg` pair overrides the matching typed flag).

```bash
gortex analyze kinds
gortex analyze --kind hotspots --arg threshold:=0.8 --limit 5
gortex analyze --kind coverage_gaps --path-prefix internal/auth/ --arg max_pct:=80 --format gcx
gortex analyze --kind todos --arg tag=FIXME --arg has_assignee=true
```

### `gortex flow` / `taint` / `clones` / `feedback`

| Verb | MCP tool | Key flags |
|---|---|---|
| `flow` | `flow_between` | `--from` / `--to` (required), `--max-depth`, `--max-paths`, `--min-tier`, `--format` |
| `taint` | `taint_paths` | `--source` / `--sink` (required, pattern syntax), `--max-depth`, `--limit`, `--min-tier`, `--format` |
| `clones` | `find_clones` | `--dead-only`, `--min-similarity`, `--path-prefix`, `--repo-filter`, `--limit`, `--format` |
| `feedback record` | `feedback action=record` | `--task`, `--useful`, `--not-needed`, `--missing`, `--tool-source` |
| `feedback query` | `feedback action=query` | `--tool-source`, `--top-n`, `--compact` |

`taint`'s `--source` / `--sink` take a pattern (a bare token is a case-insensitive substring on the symbol name; `exact:Foo`, `path:dir/`, `kind:method`, combined with spaces).

```bash
gortex flow --from pkg/a.go::Input --to pkg/b.go::Sink --max-depth 6
gortex taint --source 'path:handlers/' --sink 'exact:Exec' --limit 30
gortex clones --dead-only --path-prefix internal/
gortex feedback record --task "fix the auth bug" --useful pkg/a.go::Foo,pkg/b.go::Bar
```

### `gortex enrich …` — Git history and test coverage

These commands add data to the graph that indexing does not collect, or refresh it. They need a running daemon. `[path]` is the root folder of a tracked repository, by default the current folder. A folder inside the repository is not accepted.

| Verb | What it adds | Options |
|---|---|---|
| `churn [path]` | how often and how recently each file, function and method changed, read from one branch | `--branch` (default: the repository's default branch) |
| `blame [path]` | who last changed each symbol, and when | – |
| `coverage <profile> [path]` | the test coverage of each symbol, from a Go cover profile | – |
| `releases [path]` | the first release tag that contains each file | `--branch` (default: the repository's default branch) |
| `cochange [path]` | links between files that change together | – |
| `all [path]` | everything above; coverage only with a profile | `--coverage <profile>`; `--churn=false`, `--blame=false`, `--releases=false` and `--cochange=false` leave one out |

```bash
gortex enrich all                                        # in the root folder of the repository
go test -coverprofile=cover.out ./... && gortex enrich coverage cover.out
gortex enrich churn --branch origin/main /path/to/repo
```

The `ownership`, `stale_code`, `coverage_gaps` and `releases` kinds of `gortex analyze` and the `get_churn_rate` tool read these results.

### Choosing a consumption path

The CLI verbs and the MCP install are two front doors to the **same** handlers. Pick by how much of the agent's context budget you want to spend on tool schemas versus what transport-level features you need:

| | MCP install (full / core) | skill + CLI |
|---|---|---|
| Baseline context | high (full surface) / ~34 schemas (core) | zero schemas |
| Push notifications | yes | no |
| Overlay sessions | yes | no (use `gortex call overlay_*`) |
| Edit-safety + memory workflow | yes | yes |
| Discovery | `tools_search` | `gortex tools search` |

The skill-driven CLI path trades the live transport features (server-pushed `notifications/*`, session-bound overlay shadow graphs) for a zero-schema baseline: nothing is loaded into the model's context until a verb is actually run. Overlay tools remain reachable by name through `gortex call overlay_*`, but without a persistent MCP session they don't compose into a per-session shadow graph the way the MCP transport does. The edit-safety and memory workflows are fully available on both paths.

## Other commands

```bash
gortex track . && gortex daemon start --http-addr 127.0.0.1:7411  # HTTP/JSON API on :7411 (/v1/* + /mcp); requests need the token in ~/.gortex/http-token. UI lives at github.com/gortexhq/web.
gortex savings [--verbose] [--json]      # Today / Last 7 days / All time bar-chart dashboard + $ avoided
gortex bench <sub>                       # user-facing benchmark suite (recall / tokens / tokens-efficiency / perf / daemon-latency / embedders / swebench / all)
gortex audit [--badge|--format svg|json|text]  # A-F repo health grade + README-ready SVG shield
gortex gain [--since 7d]                 # forward-looking per-call USD savings + optional history slice
gortex store cleanup-backup [--backend-path P]  # remove the store backups taken before schema upgrades (the daemon also prunes them after 14 days)
gortex version
```

## Generated wiki + living diagrams

Run `gortex wiki .` to produce a Markdown wiki under `wiki/<repo-slug>/`:

```
wiki/
  index.md                    # top-level (single repo today, multi-repo extension point)
  <repo>/
    index.md                  # community navigation
    architecture.md           # community-level system overview
    communities/<n>-<slug>.md # one page per detected community
    processes/<slug>.md       # one page per discovered execution flow (Mermaid sequenceDiagram)
    contracts/api-surface.md  # HTTP / gRPC / GraphQL contracts
    analysis/{hotspots,cycles,semantic}.md
    _assets/community-graph.mermaid
  _workspace/                 # reserved for multi-repo pages
```

Pair with `gortex githook install post-commit --regen-mermaid --regen-wiki` to keep diagrams and docs in sync after every commit; post-merge and post-checkout hooks are supported as well. The hook is idempotent and preserves any non-gortex content in the existing hook file.

`githook install` accepts `--hook-timeout SECONDS` (default 30): every hook-invoked gortex command is wrapped in a watchdog that kills it at the bound, with SIGKILL escalation, so a busy daemon cannot hang the git operation indefinitely. The bound applies per command — a hook with all five regen actions enabled can still spend actions × timeout in the worst case. `0` emits the previous unbounded lines unchanged, and negative values are rejected. New installs are bounded by default; existing hooks pick the bound up by re-running `gortex githook install <hook>`.

For CI, drop `examples/.github/workflows/gortex-architecture.yml` into your repo: it re-runs `gortex export --format mermaid --scope all` on every push and opens a PR when the diagrams drift.

`gortex wiki --enhance` enables LLM-augmented narrative summaries via the configured `llm.provider` (claudecli for MVP — uses your local Claude Code subscription). Results are cached by `(node, content_hash)` so re-runs on unchanged inputs produce byte-identical output without re-invoking the LLM.
