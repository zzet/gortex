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

## Language servers no longer run uncommitted build code

Language servers that compile or evaluate project files now leave build code
alone unless it is the repository's committed code, and run in a build-free
mode where they have one. See
[docs/lsp.md](lsp.md#servers-that-run-the-projects-build) and
[SECURITY.md](../SECURITY.md#language-servers-and-repository-build-code).

Visible effects:

- **Rust: build scripts and proc-macros are off.** rust-analyzer starts with
  `cargo.buildScripts.enable`, `procMacro.enable` and `checkOnSave` set to
  `false`. Symbols that come from a build script (`include!` of generated
  `OUT_DIR` files, `cfg`s it emits) are missing, and code produced by
  proc-macros — derives, attribute macros, function-like macros — is not
  expanded, so references through it are not resolved by the language server.
  The tree-sitter graph is unchanged. Opt in with
  `GORTEX_LSP_RUST_TRUST_BUILD=1`.
- **Swift: files under an untracked or modified manifest are not
  LSP-enriched.** sourcekit-lsp is not started, and no Swift file is opened in
  it, while a `Package.swift`, `Package@swift-*.swift`, `Package.resolved` or
  `.sourcekit-lsp/config.json` in the file's directory chain or elsewhere in
  the work tree is untracked, ignored, staged but not committed, or differs
  from `HEAD`. Committed, unchanged packages work as before. Commit the change,
  or opt in with `GORTEX_LSP_SWIFT_TRUST_BUILD=1`.
- **The same gate applies to the other build-running servers:**
  kotlin-language-server (Gradle / Maven files), the C# servers and the C#
  pre-restore (MSBuild files), ruby-lsp / solargraph (Bundler files and
  add-ons), zls (`build.zig`, `build.zig.zon`, `zls.json`), ocamllsp (dune
  files, `.merlin`) and lua-language-server (`.luarc.json`). Opt in per server
  with `GORTEX_LSP_KOTLIN_TRUST_BUILD`, `GORTEX_LSP_CSHARP_TRUST_BUILD`,
  `GORTEX_LSP_RUBY_TRUST_BUILD`, `GORTEX_LSP_ZIG_TRUST_BUILD`,
  `GORTEX_LSP_OCAML_TRUST_BUILD` or `GORTEX_LSP_LUA_TRUST_BUILD`.
- **haskell-language-server and elixir-ls are not started by default.**
  Loading a project in either runs its source code (Template Haskell; Elixir
  compilation). Opt in with `GORTEX_LSP_HASKELL_TRUST_BUILD=1` or
  `GORTEX_LSP_ELIXIR_TRUST_BUILD=1`.
- **phpactor does not include the project's Composer autoloader.** Its own
  indexer still locates classes. Opt in with `GORTEX_LSP_PHP_TRUST_BUILD=1`.
- **`GORTEX_LSP_TRUST_BUILD=1` trusts every server at once.** All of these
  variables are read from the daemon's environment only; restart the daemon
  after changing one. A skipped workspace or file is reported with the reason
  (enrichment status, on-demand tool errors) and one daemon warning that names
  the variable.
- **Agents cannot write language server build configuration.** Agent sessions
  are refused writes to `.sourcekit-lsp/`, `buildServer.json`, `.bsp/`,
  `.swiftpm/`, `.build/`, `rust-analyzer.toml`, `.cargo/config(.toml)`,
  `rust-toolchain(.toml)`, `node_modules/`, `.ruby-lsp/` and `.terraform/` at
  any depth, fixture, example and template trees included. Committed build
  files such as `Package.swift`, `Cargo.toml` or `*.csproj` stay writable.
- **Agents cannot write other agents' skills or commands:** `.agents/skills/`,
  `.github/skills/` and `.gemini/commands/` are refused on the same terms as
  `.claude/skills/`.

## Redaction

- Terraform files (`.tf`, `.tofu`) and `Kustomization` files are config files
  by name, so text search withholds their credential values as `read_file`
  does.
- A URL password (`scheme://user:pass@host`) is withheld from every file a read
  tool serves. Config files use the broad pattern; other files use a narrower
  one that leaves URLs like `http://host:8080/x@y` alone.

## Guidance text

- Repository, directory and symbol names are rendered as one bounded, inert line
  wherever they appear in initialize instructions, hook output and localization
  text, and suggested shell commands quote every path.
