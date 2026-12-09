# Upgrading to v0.64.13

## Git runs with the repository's own configuration neutralised

Gortex starts every `git` process with the repository's configured programs
switched off: hooks, pagers, editors, fsmonitor, credential helpers, external
diff and textconv drivers, and network transports never run, and Gortex never
fetches. Filter and hook drivers that come from a repository's own config (and
from its populated submodules' config) are replaced with your global or system
value, or with an empty command. Your global and system config are still read,
so your identity and the `git lfs install` filters keep working. See
[SECURITY.md](../SECURITY.md#git-and-repository-configuration).

Visible effects:

- A repository-local filter that is not git-lfs (`git-crypt`, `nbstripout`,
  ...) is not run by Gortex's git calls, so a file whose stat data is stale may
  be reported as modified until your own git refreshes the index.
- When repository config defines git-lfs extensions, no git-lfs filter runs in
  that repository.
- In a partial clone, blame, churn and co-change cover only the objects
  present locally; Gortex logs this once per repository.
- Gortex refuses to run git in a repository whose submodules nest more than
  16 levels deep, or whose config names a filter or hook driver that cannot be
  expressed as a `-c` key.

## Bare repository roots and nested worktrees

For a store with a previously published graph at a bare root, take a consistent
backup of the store and its matching configuration before upgrading. The new
catalog format records a transfer to the worktree on Git's symbolic HEAD
branch. Older binaries refuse the newer format, including when rebuild is
enabled. To downgrade, restore a compatible backup before starting the older
binary.

A transfer preserves the graph ID and primary role. Existing readers retain
their pinned data. New reads of the affected graph wait for recovery or report
the reason they cannot proceed. Startup and reload resume an interrupted
transfer after checking that the same checkout and configuration still exist.

- **A bare-root entry now indexes its HEAD worktree, under the same prefix.** A
  `repos` entry naming a bare repository's directory (`repo/` of
  `git clone --bare <url> repo/.git`, as an older `gortex init` or
  `gortex track` registered it) is indexed as the worktree on the repository's
  HEAD branch. The prefix stays the entry's own (its `name:`, or the directory
  name), so symbol IDs, notes and memories keep working. The first start after
  the upgrade re-indexes that prefix once, replacing the old index of every
  worktree. The config file is not changed.
- **Same-repository worktrees nested under a tracked root drop out of its
  index.** A worktree of the tracked repository that sits inside its checkout
  (and is not gitignored) is another checkout of the same source; at the next
  warm start its files leave the parent's index. Worktrees of other
  repositories and submodules are unchanged.
- **`gortex init` sizes its in-memory index budget from available memory.** It
  takes a quarter of the smallest of physical RAM, the cgroup memory limit and
  `GOMEMLIMIT` (at least 1 GiB), so larger repositories stay off the slower
  direct-to-disk path. `GORTEX_SHADOW_BUDGET_BYTES` still overrides it.

## Agent sessions cannot write more configs that run commands

- **Agents can no longer write Claude Code commands, agents or skills, or
  `.gortex.yaml`.** Agent sessions are refused writes under `.claude/commands/`,
  `.claude/agents/` and `.claude/skills/` at a repository, checkout or package
  root, and to `.gortex.yaml` in any directory. When an agent needs one of
  these changed, it is told to ask you or to use your editor's own file tool,
  which asks you. The operator channel (the CLI) is unchanged.
- **Agent-generated skills are staged, not installed.** For an agent session,
  `generate_skill` now writes to `.gortex/generated-skills/<name>/` (not
  indexed, git-ignored) instead of `.claude/skills/<name>/`, and its result
  says the skill is not active and gives the exact command to move it into
  `.claude/skills/<name>/` once you have reviewed it. An explicit `output_dir`
  under `.claude/skills/` is refused for an agent. From the CLI, skills are
  still written to `.claude/skills/<name>/`. See
  [docs/skills.md](skills.md#bundling-a-directory-as-a-skill-generate_skill).
- **More editor and agent configs are refused for agents:**
  `.vscode/settings.json`, `.vscode/launch.json`, `*.code-workspace`,
  `.cursor/environment.json`, `.cursor/cli.json`, `.devcontainer.json` and
  `.devcontainer/[<name>/]devcontainer.json`, `.zed/tasks.json`,
  `.zed/settings.json`, `.kiro/settings/mcp.json`, `.kiro/hooks/`,
  `.vibe/config.toml`, `.vibe/hooks.toml`, `opencode.json(c)`, `.opencode/`,
  `.roo/mcp.json`, `.amazonq/mcp.json`, `.windsurf/hooks.json`,
  `.aider.conf.yml`, `.github/hooks/*.json`, `.idea/runConfigurations/`,
  on the same terms as the existing list; `.claude/commands|agents|skills/`
  at any depth outside fixture trees; and a bare `.gortex` or
  `.gortex.<ext>` anywhere. Language server build configuration is covered
  below. See
  [SECURITY.md](../SECURITY.md#file-system-access).
- **Only `.gortex.yaml` is read from the working directory.** The config loader
  used to accept `.gortex.json`, `.gortex.toml`, `.gortex.yml` and other
  extensions there (and prefer some of them over `.gortex.yaml`). Your own
  config directory is unchanged.
- **sourcekit-lsp does not start beside a build server config.** A Swift
  workspace with a `buildServer.json` or any file in `.bsp/` at its root gets no
  sourcekit-lsp (and its enrichment pass reports skipped), and a Swift file
  under a subdirectory with one is never opened, unless
  `GORTEX_ALLOW_LOCAL_BUILD_SERVERS=1` is set in the daemon's environment. See
  [docs/lsp.md](lsp.md).

## Sessions without the operator role are agent sessions

- **Only the `gortex` CLI is the operator channel.** Streamable HTTP `/mcp`
  and `/v1/tools` sessions (with or without an `X-Gortex-Cwd` header), the
  embedded stdio server and raw socket clients that declare no role are agent
  sessions: their paths stay confined to tracked repositories, Git metadata
  and agent / editor configuration are not writable, and `track_repository`
  refuses `force` and non-repository roots. Out-of-repository writes
  (`gortex export --out`, generated docs) and force-tracking a broad root need
  the CLI against a running daemon. See
  [SECURITY.md](../SECURITY.md#how-a-session-is-classified).
- **A repository's `.gortex.yaml` no longer sets the server-wide tool
  policy.** It may add `deny` entries or narrow the surface (a restrictive
  preset or `hide` mode) for the sessions working in that repository only; a
  widening `preset`, `mode` or `allow` is ignored with a startup warning. Move
  a widening to each client's MCP config, e.g. `"env": {"GORTEX_TOOLS": "full"}`
  on the `gortex mcp` server entry. An `mcp.tools` block in
  `~/.gortex/config.yaml` is operator config too. See
  [docs/mcp.md](mcp.md).
- **The operator's tool policy is a ceiling for every agent session.** Its
  `deny` entries apply in `defer` mode and on the compact surface as well, and
  a restrictive operator policy can only be narrowed by a forwarded
  `GORTEX_TOOLS` / `--tools` spec.
- **Per-session isolation on a shared daemon.** Memories and notes addressed
  by id answer not-found outside the session's workspace, and a `supersedes`
  naming an entry the session may not write is refused; the retrieval query
  log is owner-only and scoped to the caller's workspace; a reconnecting
  `gortex mcp` proxy resumes its session only when the socket peer matches;
  text and structural search never confirm a redacted value; file reads
  refuse FIFOs, sockets and devices. See
  [SECURITY.md](../SECURITY.md#session-isolation-on-a-shared-daemon).

## A repository's own workspace / project name

- **A repository can no longer join a workspace or project that another
  repository already uses.** Names a repository sets in its own `.gortex.yaml`
  (`workspace:`, `project:`) are honoured only while no other tracked repository
  holds them; otherwise the repository gets its default name and the daemon logs
  one warning. A repository's own default name outranks an earlier repo-local
  claim. Only your config (`workspace:` / `project:` on a `repos` entry in
  `~/.gortex/config.yaml`) can place two repositories in one workspace. Linked
  worktrees of one git repository share their canonical checkout's claim.
- **Existing setups are grandfathered once.** On the first start, repos that
  already share a repo-local name, and repos that declare `cross_workspace_deps`
  in their own `.gortex.yaml`, have those written into their entries in
  `~/.gortex/config.yaml`, with one info line listing what was pinned. The config
  is rewritten only when something was pinned; completion is recorded in a
  separate marker file next to the config (`.repo-slug-pinning.done`). If the config cannot be
  written the daemon logs a warning, keeps the pins for the run and tries again
  next start; no entry is dropped.
- **The migration runs at daemon start.** A one-shot run before the first daemon
  start may still see second claimants until then.
- **Remote-hosted workspace names are operator-owned.** A repo-local claim of a
  workspace that a configured remote server hosts is refused (one warning); the
  migration pins existing claims of those names so routing keeps working.
- **Routing to a remote server follows operator-assigned names only.** A session
  is routed to a configured remote when its repository's workspace was assigned
  in your config; a `workspace:` a repository writes in its own `.gortex.yaml`
  no longer selects a remote, and a name that only a remote's roster knows is
  not claimable. Names listed in `servers.toml` `workspaces` that repos already
  claimed are pinned for you on the first start. To route a repo to a remote
  workspace, assign it in your config:
  `gortex workspace set <repo> <workspace> --global`.
- **`cross_workspace_deps` are operator-only.** Declare them on the repo's
  entry in `~/.gortex/config.yaml`; a block in the repo's own `.gortex.yaml` is
  ignored with one warning. `gortex workspace deps` still edits the repo file, so
  its changes do not take effect until moved to your config.
- **Names are validated.** A repo-local name may use Unicode letters and digits,
  spaces, `.`, `_` and `-`, up to 64 characters; anything else is ignored with a
  warning.
- **Remote routing** follows the workspace the daemon granted the working
  directory's repository, not the raw `.gortex.yaml` text.

## Language servers that run project build code are off by default

Language servers that run a project's own build code while loading it are now
off until you turn them on, because any agent with access to Gortex could make
them run code as you. See
[docs/lsp.md](lsp.md#servers-that-run-the-projects-build) and
[SECURITY.md](../SECURITY.md#language-servers-and-repository-build-code).

Visible effects:

- **Off by default:** sourcekit-lsp (Swift), OmniSharp / csharp-ls (C#,
  including the `dotnet restore` Gortex ran before them),
  kotlin-language-server, ruby-lsp / solargraph, zls (Zig), ocamllsp (OCaml),
  lua-language-server, haskell-language-server, elixir-ls and pyrefly. Files
  in those languages keep their tree-sitter graph but get no LSP enrichment;
  the enrichment status and on-demand LSP tools say the server is off and how
  to turn it on.
- **Rust: build scripts and proc-macros are off.** rust-analyzer stays on,
  with `cargo.buildScripts.enable`, `procMacro.enable` and `checkOnSave` set
  to `false`. Symbols that come from a build script (`include!` of generated
  `OUT_DIR` files, `cfg`s it emits) are missing, and proc-macro expansions
  (derives, attribute and function-like macros) are not resolved by the
  language server. Opt in with `GORTEX_LSP_RUST_TRUST_BUILD=1` (or the
  settings below).
- **phpactor** stays on without including the project's Composer autoloader;
  `GORTEX_LSP_PHP_TRUST_BUILD=1` restores it. pyright stays on.
- **How to turn them on:**
  - `gortex init` shows a screen listing the installed build-running servers,
    with their benefit and risk, and asks: off (default), this project, or all
    projects. `gortex init --lsp-build-trust off|project|global` does the same
    without the wizard.
  - `gortex config lsp-build-trust project [path]` / `global` / `off` changes
    it later; `gortex config lsp-build-trust status [path]` shows it.
  - Or set `lsp.build_trust` in `~/.gortex/config.yaml` by hand, or a
    server's `GORTEX_LSP_<SERVER>_TRUST_BUILD=1` (`GORTEX_LSP_TRUST_BUILD=1`
    for all) in the daemon's environment.
  - A repository's `.gortex.yaml` cannot turn them on. Turning servers on
    applies without a restart; after turning them off, a server already
    running keeps running until `gortex daemon restart`.
- **Once on, uncommitted build files still block a server.** For example,
  Swift files under an untracked or modified `Package.swift`,
  `Package@swift-*.swift`, `Package.resolved` or `.sourcekit-lsp/config.json`
  are not LSP-enriched until the change is committed.
- **Agents cannot write language server configuration:** agent sessions are
  refused writes to `.sourcekit-lsp/`, `buildServer.json`, `.bsp/`,
  `.swiftpm/`, `.build/`, `rust-analyzer.toml`, `rust-project.json`,
  `.cargo/config(.toml)`, `rust-toolchain(.toml)`, `.phpactor.json` /
  `.phpactor.yml`, `*.pth`, `pyvenv.cfg`, `.venv/`, `venv/`, `site-packages/`,
  `node_modules/`, `.ruby-lsp/`, `.terraform/` and your Gortex config
  directory, at any depth, fixture, example and template trees included.
  Build files such as `Package.swift`, `Cargo.toml` or `*.csproj` stay
  writable.
- **Agents cannot write other agents' skills or commands:** `.agents/skills/`,
  `.github/skills/` and `.gemini/commands/` are refused on the same terms as
  `.claude/skills/`.
- **Text search redacts Terraform files like `read_file` does:** `.tf`,
  `.tofu` and `Kustomization` files are config files by name, so text search
  withholds their credential values.

## Redaction

- A URL password (`scheme://user:pass@host`) is withheld from every file a read
  tool serves. Config files use the broad pattern; other files use a narrower
  one that leaves URLs like `http://host:8080/x@y` alone.

## Guidance text

- Repository, directory and symbol names are rendered as one bounded, inert line
  wherever they appear in initialize instructions, hook output and localization
  text, and suggested shell commands quote every path.

## What this release changes on the edit and read paths

- **Unchanged search documents are no longer rewritten on an edit**
  (#1042, "Structural reconcile: delete FTS documents only for symbols that
  vanished", via #1822). An edit that adds, removes or renames a symbol now
  deletes the search documents of only the symbols that vanished and inserts
  only the new ones, instead of deleting and re-inserting every symbol in the
  file. A one-symbol rename in a large file (`internal/graph/graph.go`) writes
  2 symbol-search rows instead of about 1,100. No schema change; existing
  stores are used as they are.
- **Equal-score symbol search results come back in a fixed order** (#1998,
  "order equal-score symbol hits by node id"). Symbol hits with the same score
  used to come back in storage row order, which depended on the store's edit
  history. They are now ordered by node id on every symbol search path and in
  the ranker. Results, scores and the set of hits are unchanged; only the order
  among ties is now deterministic, so the top hit for a query with tied scores
  may differ from v0.64.12.
- **Repository coupling is read after an edit's patch returns, not inside it**
  (#1988, "Edit patches spend ~250 ms refreshing repository coupling, and
  whether they do depends on a 2 s startup read", via #1990 and #1999). The
  coupling frontier read no longer runs on the edit path, so an edit's patch
  no longer waits for it, whether or not the startup coupling read finished.
- **Analysis reads no longer wait for the store writer** (#1047, "Move analysis
  readers off writeMu and bound edit-path WAL holders", via #1838). Mandatory
  analysis reads take their generation check and rows from one read snapshot
  instead of holding the writer gate. Bounding edit-path WAL holders is not
  part of this release; it is tracked in #1072.
- **The default MCP dispatch cap scales with CPUs** (#1045, "Grow the SQLite
  reader pool, split interactive from background reads, then raise the
  dispatch cap", via #1985). The default is now twice the visible CPU count, at
  least 8 and at most 16. Hosts with 1–4 CPUs keep the previous 8. With 16
  readers or more, read latency is unchanged or slightly lower and no request
  is refused as busy; peak memory footprint is about 125–160 MiB higher in our
  measurement. With 32 agents all editing at once, local edit acknowledgement
  p95 rises from about 20 ms to about 100 ms, because twice as many requests
  run concurrently. To return to the previous behaviour, set
  `GORTEX_MCP_MAX_CONCURRENT_DISPATCHES=8` in the daemon's environment.
- **Caller reads that lose their projection get a typed refusal** (#1868,
  "Return a typed refusal when a caller read loses its same-byte projection",
  via #1869). Such a read now returns a typed, retriable refusal instead of an
  untyped error.
- **Every read tool types a superseded refusal the same way** (#2019). When a
  concurrent edit supersedes the pending file view a read was built on, read
  tools return the typed, retriable `projection_superseded` refusal.
  Previously callers, call chain, cfg, `get_symbol`, `get_symbol_source`,
  `search_symbols`, `read_file` and `search_text` could return it as an
  untyped error. That included a caller read that outlived its retry allowance
  while a peer's edit retired its file view. Write tools keep the generic
  error.
- **A linked worktree family is admitted once its own base is ready** (#1500,
  "admit a linked worktree family once its own base is ready", via #1989).
  At startup a linked worktree no longer waits for unrelated repositories'
  bases before it can serve; in our measurement its gate opened 12.9 s sooner
  (median of 10 runs).
- **SQLite driver upgraded** (via #1987): `modernc.org/sqlite` v1.64.0, with
  `modernc.org/libc` pinned to v1.80.1. Read latency at 16 and 32 agents
  improved slightly and store allocations dropped. The 8-editor full-ACK tail
  (#1997) showed no change beyond run-to-run noise in the release
  measurement. Small store cleanups for the new driver follow in #2016; they
  change no behaviour.
- **`edit_symbol` and `move_symbol` no longer fail while the file is
  publishing** (#1718, via #2017). Earlier, if a previous edit of the same
  file had not yet reached the graph, a declaration that exists on disk could
  fail with an untyped "symbol not found". These tools now resolve the target
  under the file's edit order, from the file's current contents. When that is
  not possible yet, they return the typed, retriable `symbol_edit_pending`
  refusal. Edits whose target is already in the graph take the same path as
  before.

## Contributor fixes (#1968)

- **Automatic re-extraction on upgrade** for Rust, TypeScript, JavaScript,
  Dart, Kotlin, Objective-C, Markdown, Python and C++: their extractor versions
  changed, so existing indexes re-extract those files on the first start.
- **Python `from X import a, b` lines link to what they import** (#2003).
  Each imported name gets its own edge, so import lines show up in
  `find_usages` and are rewritten by `rename_symbol`. First-party modules are
  no longer reported as external packages.
- **C++: Unreal Engine and export macros** (#2005). Classes behind reflection
  and `*_API`/`*_EXPORT` macros are read correctly, and a definition replaces
  its forward declaration. Project-specific macros can be listed in the new
  `index.cpp_ignore_macros` setting; see [languages.md](languages.md).
- **C++ rename covers method declarations and override families** (#2006).
  `rename_symbol` on a C++ method also renames its in-class declaration and
  the methods that really override it. It refuses when a planned site is
  still pending, or when a same-name method hides the target instead of
  overriding it.
- **scip-clang indexes can be imported for C and C++** (#2007); see
  [lsp.md](lsp.md).
- **A language server that answers nothing is flagged** (#2002) in
  `index_health` instead of looking like a completed enrichment pass.
- **Impact keeps module-level callers** (#2004). Callers at file scope stay
  in the blast radius; such entries have kind `file`.
- **`*.env` files are treated as dotenv text** for secret redaction (#1996).
- **LSP inbound dispatch edges use an index seek** (#2001) instead of a scan.
- **#1953** ("don't attribute code after a function to that function"): the
  corrected contract attribution applies only to files that are re-indexed.
- **`.env` and `.env.*` files are indexed** for env-var providers, with their
  values redacted.
- **Guessed Rust links are no longer emitted.** Some links that were correct
  by luck, such as builder chains and `X::new().m()` in integration tests, stay
  unresolved.
- **#1754** ("retry a yielded initial base copy, and start watchers after the
  first attempt"): a startup base copy that yields is retried a bounded number
  of times, and watchers are held for at most 15 seconds.
- **#1964** ("size daemon shadow admission budget from host memory"): the
  daemon's in-memory index budget is sized from host memory, so peak heap can
  be higher than in v0.64.12.
- **#1851** ("enable incremental auto_vacuum and reclaim disk space after
  generation retirement"): stores use incremental `auto_vacuum` and reclaim
  disk space after a generation is retired. `GORTEX_SKIP_STORE_COMPACT=1` turns
  it off.

## Not in this release

- **Edit coalescing (#1041, "Coalesce concurrent edits into one graph patch
  per repository") is not shipped.** Concurrent edits to one repository still
  each run their own graph patch. The work moved to a later release.
- **Worktree work** #1037 (remainder; "Worktree edits: fast ack with exact
  read-back, edit-preemptible view builds, no 5 s route wait"), #1038
  ("Worktrees: incremental dirty builds, coalesced view builds, own
  interactive build slots") and #1043 ("Prioritize edits on the repository
  lane: background work yields in ≤250 ms chunks") moved to v0.64.14.
- **The one-editor relations latency target** (how soon callers and usages
  reflect an edit) moved to #1054 ("Split the edit executor so the file graph
  commits in one transaction before relations").
- **Cold-path maintenance work** is not in this release.
- **#1050** ("Retry the committed-base copy with backoff and run it before
  watchers start") is superseded by #1777 ("indexer: stepped initial-base copy
  with a repository-scoped witness"). #1754's bounded retries cover it until
  then (see Contributor fixes above).
- **#1778** ("indexer: base re-parse under concurrent edits grows the WAL to
  8–31 GB"): reproduced, but the fix is not in this release. It moved to
  v0.64.14.
- Read-back under 0.5 s p95 is not met in v0.64.13; it is tracked for
  v0.64.14/v0.65.
