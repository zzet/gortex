# LSP Routing

Gortex uses the Language Server Protocol (LSP) for two things:

1. **Compiler-grade resolution during enrichment.** When the resolver
   leaves an edge as `ast_inferred` or `text_matched`, an LSP server
   (`textDocument/definition` + `textDocument/implementation`) upgrades
   it to `lsp_resolved` / `lsp_dispatch`. This raises precision on
   `find_usages`, `get_callers`, `find_implementations`, and the
   contract pipeline's binding resolver.
2. **On-demand actions** via the four MCP tools that wrap the LSP
   action surface: `get_diagnostics`, `get_code_actions`,
   `apply_code_action`, `fix_all_in_file`.

Both paths route through the same per-daemon `lsp.Router` — one
subprocess per language server, lazy-spawned on first request, idle
reaper at ten minutes, LRU eviction at six concurrent.

## Server registry

The core registry (`internal/semantic/lsp/registry.go`):

| Spec name                    | Command                          | Languages                   | Default priority |
| ---------------------------- | -------------------------------- | --------------------------- | ---------------- |
| `gopls`                      | `gopls`                          | go                          | 3                |
| `tsgo`                       | `tsgo --lsp`                     | typescript, javascript      | 5                |
| `typescript-language-server` | `typescript-language-server`     | typescript, javascript      | 6                |
| `pyright`                    | `pyright-langserver`             | python                      | 5                |
| `pyrefly`                    | `pyrefly lsp`                    | python                      | 6                |
| `ty`                         | `ty server`                      | python                      | 7                |
| `rust-analyzer`              | `rust-analyzer`                  | rust                        | 5                |
| `clangd`                     | `clangd --background-index`      | c, c++, objc, objc++        | 5                |
| `jdtls`                      | `jdtls`                          | java                        | 6                |
| `kotlin-language-server`     | `kotlin-language-server`         | kotlin                      | 6                |
| `omnisharp`                  | `omnisharp -lsp`                 | csharp                      | 5                |
| `ruby-lsp`                   | `ruby-lsp`                       | ruby                        | 5                |
| `phpactor`                   | `phpactor language-server`       | php                         | 5                |
| `lua-language-server`        | `lua-language-server`            | lua                         | 5                |
| `sourcekit-lsp`              | `sourcekit-lsp`                  | swift                       | 5                |
| `haskell-language-server`    | `haskell-language-server-wrapper`| haskell                     | 5                |
| `elixir-ls`                  | `elixir-ls`                      | elixir                      | 5                |
| `ocamllsp`                   | `ocamllsp`                       | ocaml                       | 5                |
| `zls`                        | `zls`                            | zig                         | 5                |
| `mql-lsp-server`             | `mql-lsp-server`                 | mql                         | 5                |

Several specs declare `AlternativeCommands` — Gortex picks the first
binary on `PATH`:

- `pyright` → falls back to `jedi-language-server` or `pylsp`.
- `ruby-lsp` → falls back to `solargraph stdio`.
- `phpactor` → falls back to `intelephense --stdio`.

Lower priority numbers win when more than one provider serves the same
language. `gopls` is `3` so it beats SCIP-based providers (`5`) for Go;
`jdtls` is `6` so it's lower-priority than the SCIP-java path that
ships separately.

When several specs cover the same file extension, routing prefers the
highest-priority spec whose binary is actually installed. `tsgo` — the
native-Go TypeScript compiler's LSP mode — is the default TS/JS winner
when its binary is on `PATH` (one native process instead of a
node + tsserver + typingsInstaller tree); `typescript-language-server`
serves wherever `tsgo` is missing or fails to spawn. The same rule
gives `.py` a `pyrefly` fallback when `pyright` is not installed, and a
`ty` fallback after that. `ty` (Astral's Python type checker) is ranked
last so installing it never changes routing for a machine that already
has `pyright` or a trusted `pyrefly`. The `pyright` spec counts as
installed when only one of its alternates (`jedi-language-server`,
`pylsp`) is on `PATH`, so those still win over `ty`.

A server that is off for the repository is passed over the same way as
a missing one: a server disabled with `GORTEX_LSP_DISABLE` or
`enabled: false`, and a server that runs the project's build and that
you have not turned on for that repository (see
[Servers that run the project's build](#servers-that-run-the-projects-build)).
The next installed server for the extension serves instead, at index
time and for queries alike. Turned on, a build-running server keeps its
place in the order.

`ty` runs no project code: it reads the virtual environment from its
layout and never starts an interpreter, so, like `pyright`, it is on
without a build trust opt-in. `pyrefly` is off until you trust its
build, so with `pyrefly` and `ty` installed and `pyright` absent, `ty`
serves Python until you trust `pyrefly` for the repository, and
`pyrefly` serves from then on.

To make `ty` the Python server while `pyright` is also installed, disable
`pyright` (`GORTEX_LSP_DISABLE=pyright`, or `enabled: false` under its
`semantic.providers` entry). Raising `ty`'s `priority` in `.gortex.yaml`
moves only the index-time enrichment pass to `ty`; query-time requests
can still start `pyright`, because extension routing follows the
built-in order above.

`ty` and other servers built on incremental query engines cancel every
in-flight request when an open document changes and answer it with
`ContentModified` (`-32801`). Gortex resends read-only requests
(`textDocument/*`, call and type hierarchy, `workspace/symbol`) up to
three times when that happens. A reference-confirmation request that is
still cancelled after that is asked again once the concurrent part of the
pass has stopped opening and closing documents. A request that never gets
an answer marks the pass `partial`, with the count in `abort_reason` and
`bound_reason: content_modified`: `index_health` reports the enrichment as
incomplete and advises re-running it (a longer
`GORTEX_LSP_ENRICH_TIMEOUT` does not help, since the pass finished in
time), no completion marker is written, and the deferred enrichment path
keeps the repository pending so a later pass asks again. A pass that is
also cut by its deadline reports `bound_reason: budget`. `ty` keeps the `didOpen` / `didClose`
document lifecycle: it does not notice on-disk edits to a file that was
never opened, so `GORTEX_LSP_OPEN_DOCS=off` would let it answer from
stale text.

`ty` searches only its configured roots, so a script that imports a file
beside it by bare name (`from common import read`, with `common.py` in the
script's own directory, which Python puts on `sys.path`) resolves under
`pyright` but not under `ty`. The enrichment pass finds those directories
in the graph (a per-name import edge that landed on a definition next to
the importing file) and passes them to `ty` as `environment.extra-paths`
in its `initializationOptions`. Nothing is written into the repository.
`ty` merges them after the project's own `ty.toml` / `[tool.ty]` list,
which keeps its entries and wins on a module name both define. Extra
paths apply to the whole workspace and are searched before the standard
library and installed packages, so a directory is left out when it holds
a module some file imports under a name that is also a standard-library
module, a top-level module of the repository root or `src/`, or a module
of another such directory, or a module that a file outside the directory
imports as a third-party package (a script folder with its own `yaml.py`
next to `import yaml` elsewhere). `ty` reads its options only at initialize, so the first pass
that finds a different set restarts the server once.

`clangd` is the one server that needs a compilation database for full
enrichment. Point it at a `compile_commands.json` (or a `compile_flags.txt`
/ `.clangd`) at the repo root; without one, gortex degrades that repository's
enrichment to reference confirmation — see
[Enrichment cost model](#enrichment-cost-model).

## Enabling a server

Installing a supported server on the daemon's `PATH` usually registers it
automatically. To configure one explicitly, add it to the daemon's
`.gortex.yaml`. For example, this enables clangd for index-time enrichment:

```yaml
semantic:
  enabled: true
  eager_lsp: true
  providers:
    - name: clangd
      enabled: true
```

Names match the **Spec name** column above. A registered server can start
on demand. The index-time LSP batch pass is off by default. To enable it,
set `semantic.eager_lsp: true` or start the daemon with
`GORTEX_LSP_EAGER=1`. The environment value overrides the config
(`GORTEX_LSP_EAGER=0` disables the batch pass). This setting applies to
all tracked repositories. Each pass still requires an available provider
and eligible indexed symbols. For full clangd enrichment, supply a
compilation database as described below.

The daemon reads these batch settings at startup. Use
`gortex daemon start --config /path/to/daemon.yaml` to select the file
explicitly. Without `--config`, the daemon reads `.gortex.yaml` from its
config directory (`~/.gortex` by default, or `$XDG_CONFIG_HOME/gortex`
when set). Any `.gortex.yaml` in the daemon's starting directory is
layered over it, subject to the repository-local execution policy.
The operator config or an explicit `--config` path is the usual place
to declare providers.

`gortex track` writes `config.yaml` in the config directory to keep the
repository roster. A `semantic:` block is preserved when the roster is
updated. Reading the roster does not load batch settings. Tracking a
repository does not read its `.gortex.yaml` for batch settings.
Its repository-level indexing settings, including `semantic.skip_embed`
and `semantic.skip_search`, still apply.

## Installing the underlying servers

Gortex does not ship the LSP binaries. Install the ones you want to
use; the router falls back gracefully when a binary is missing
(`SpecAvailable(name)` returns false → tool returns a structured
`no_lsp_for` error instead of hanging).

```bash
# Go
go install golang.org/x/tools/gopls@latest

# Rust
rustup component add rust-analyzer

# Python (pick one)
npm install -g pyright            # recommended
uv tool install ty                # alt (ty server)
pip install jedi-language-server  # alt
pip install python-lsp-server     # alt (pylsp)

# TypeScript / JavaScript (pick one)
npm install -g @typescript/native-preview          # ships tsgo (preferred)
npm install -g typescript typescript-language-server  # node-based fallback

# C / C++ / Objective-C
brew install llvm                 # ships clangd
# or apt install clangd

# Java
brew install jdtls

# Kotlin
brew install kotlin-language-server

# C#
dotnet tool install --global Microsoft.OmniSharp

# Ruby (pick one)
gem install ruby-lsp              # recommended
gem install solargraph            # alt

# PHP (pick one)
composer global require phpactor/phpactor
npm install -g intelephense       # alt

# Lua
brew install lua-language-server

# Swift
# Bundled with Xcode toolchain on macOS; no separate install.

# Haskell
ghcup install hls

# Elixir
brew install elixir-ls

# OCaml
opam install ocaml-lsp-server

# Zig
brew install zls

# MQL4/MQL5 (pick one)
# Standalone binary from GitHub Releases (no .NET runtime needed, recommended).
# Pinned to a tagged release with SHA256 verification — never install from
# releases/latest (that silently tracks whatever shipped last):
wget https://github.com/davalillo/mql-language-server/releases/download/v2.4.2/CHECKSUMS.txt \
     https://github.com/davalillo/mql-language-server/releases/download/v2.4.2/mql-lsp-server-linux-x64
sha256sum -c --ignore-missing CHECKSUMS.txt
chmod +x mql-lsp-server-linux-x64 && sudo mv mql-lsp-server-linux-x64 /usr/local/bin/mql-lsp-server
# Releases also ship mql-lsp-server-{linux-arm64,osx-arm64,osx-x64,win-arm64,win-x64.exe}:
# swap the asset name, then the binary name, to match your platform.
# Upgrading: bump the tag (and its checksums) deliberately with the same commands.
# or as a .NET global tool (requires .NET 10):
dotnet tool install -g mql-language-server --version 2.4.2
```

Verify with `gortex daemon status` — the `lsp` row reports `alive`
against the live-provider cap plus the eviction count, followed by one
line per running server carrying its workspace, `last_used` age, and
`in_use` pin count. Newly enabled specs show up only after the first
request that needs them.

## SCIP index tools

A language server answers one request at a time. A
[SCIP](https://github.com/sourcegraph/scip) indexer instead compiles the
whole repository once and writes every definition, reference and
implementation relationship to one file. Gortex can run such a tool and
import its index, which confirms the edges the compiler agrees with and
adds the ones tree-sitter could not see, at the `lsp_resolved` tier.

No SCIP indexer runs unless an entry names it. Add one per tool:

```yaml
semantic:
  enabled: true
  providers:
    - name: scip-csharp
      command: scip-dotnet
      args: [index]
      languages: [csharp]
      priority: 1
      enabled: true
    - name: scip-rust
      command: rust-analyzer
      args: [scip, .]
      languages: [rust]
      priority: 1
      enabled: true
    - name: scip-typescript
      command: scip-typescript
      args: [index]
      languages: [typescript, javascript]
      priority: 1
      enabled: true
    - name: scip-python
      command: scip-python
      args: [index]
      languages: [python]
      priority: 1
      enabled: true
    - name: scip-cpp
      command: scip-clang
      args:
        - --compdb-path=/abs/path/to/compile_commands.json
        - --index-output-path={output}
        - --jobs=8
      languages: [cpp, c]
      priority: 1
      enabled: true
```

How an entry is read:

- `name` must start with `scip-` and `command` must be set; that pair is
  what selects the SCIP importer rather than a language server. In logs
  and `gortex daemon status` the provider is reported as
  `scip-<first language>`, so naming the entry the same way keeps the two
  in step.
- `command` is looked up on `PATH`, or give a full path. The provider is
  skipped when the command cannot be found.
- Gortex runs the command in the repository root with `--output <file>`
  appended to `args`, and sets `SCIP_OUTPUT` to the same path. A tool
  that ignores both and writes `index.scip` or `dump.scip` in the
  repository root is picked up from there. A fallback file that already
  existed before the run is not taken as the run's output, but when the
  tool rewrites it with a fresh index, that index is copied and the
  file itself is left in place; one the tool leaves untouched is not
  used.
- A tool whose output flag has another name takes the path through the
  `{output}` placeholder: an argument containing `{output}` gets the
  path in its place, and `--output` is then not appended. scip-clang
  needs this (`--index-output-path={output}`); it rejects `--output`.
- `mode: definitions` imports definitions only and skips the reference
  edges.
- The entries are read from the daemon's own configuration, for example
  the file given to `gortex daemon start --config`. A repository's own
  `.gortex.yaml` does not add one: an entry is a command the daemon
  executes, and the daemon builds its provider list from its own
  configuration only.

What to expect:

- The tool runs when a repository is first indexed, and again on a daemon
  start that finds the repository's files changed. To run it again with
  nothing changed, start the daemon once with
  `GORTEX_WARMUP_FORCE_ENRICH=1`. It is a whole-repository run each time:
  an edit is not reflected in the imported edges until the next run.
- An entry that lists two languages runs the tool once per repository,
  not once per language.
- The run shares the per-repository enrichment time limit: ten minutes
  plus 40 ms per symbol node, capped at ninety minutes, or exactly
  `GORTEX_LSP_ENRICH_TIMEOUT` when that is set. A tool still running at
  the limit is stopped and nothing is imported.
- An index larger than 1 GiB, or one that cannot be decoded, is not
  imported, and the daemon log records the reason.
- The tool has to be able to compile the repository. Restore or install
  its dependencies first (`dotnet restore`, `npm install`, a Python
  environment); a project the tool cannot load contributes no edges.

C and C++ indexes (scip-clang) are read with a few rules of their own:

- A class lists its whole ancestry in the index. Gortex records `extends`
  edges to its direct bases only, and an overriding method gets an
  `overrides` edge to the method it overrides, so `relations` with
  `hierarchy` and `overrides` answer from them.
- A class or function the index uses but does not define, because its
  body is in a file outside the compilation database (an engine or SDK
  tracked as a second repository), is bound to the one node of a tracked
  repository with the same owner, name and kind. An overloaded name, a
  class seen only through forward declarations, a method of a class name
  that two libraries define, and a free function whose only namesake is in
  another namespace bind to nothing.
- That binding needs the other repository in the store when the pass
  runs. The first index of a repository under 50,000 files is built in
  memory (`GORTEX_SHADOW_MAX_FILES`), and its pass sees only that
  repository. Track the engine or SDK first, then the game, then restart
  the daemon once with `GORTEX_WARMUP_FORCE_ENRICH=1`. That pass runs the
  tool again, against the store, and adds the edges into the other
  repository.
- scip-clang indexes the files under the directory it runs in, the
  repository root; headers outside it are not imported.
- A provider entry has no per-repository setting: it runs in every
  tracked repository with C or C++ files, with the same arguments. With a
  game and its engine tracked, a `--compdb-path` that names the game's
  database would also be run from the engine's root. Point `command` at a
  wrapper that runs the tool only in the game's root and elsewhere writes
  an empty file to the output path, which imports nothing.

Tools the import has been run against:

| Language                | Tool                             | Notes |
| ----------------------- | -------------------------------- | ----- |
| C#                      | `scip-dotnet` 0.2.16             | Run on a 19,900-file repository with several solutions. `index` with no path uses the solution in the repository root; list the solutions after `index` when there are several or they live in subdirectories. |
| Rust                    | `rust-analyzer scip` (1.95.0)    | Small sample only. Calls through a trait object and a generic resolve. |
| TypeScript / JavaScript | `scip-typescript` 0.5.2          | Small sample only. Needs a `tsconfig.json` in the repository root, or add `--infer-tsconfig`. Calls through an interface method were not attributed in that run, which predates the TypeScript extractor emitting a node for each interface method signature. |
| C / C++                 | `scip-clang` 0.4.3               | An Unreal Engine 5 game: 1,619 translation units from its `compile_commands.json`, 3,248 files in the index. 16 minutes with `--jobs=10` on a 32-thread machine that was busy with other builds, peak memory of the tool's processes 9-11 GB, a 121 MB index, imported in 3 seconds: 34,048 edges confirmed, 37,867 added, among them 1,041 method overrides and 873 base classes. Pass `--compdb-path` with an absolute path and `--index-output-path={output}`. Unreal writes each command into a `@file.rsp` response file that ends with `-MD -MF <file>`; that run used a copy of the database with the response files expanded and those flags removed, so nothing was written next to the sources. With the engine (88,000 files) tracked as a second repository, a second pass bound 15,948 calls, 1,370 overrides and 582 base classes into it; its import took 12 seconds after the tool run. |
| Python                  | `scip-python` 0.6.8              | Two repositories of about 300 Python files each, in under 30 seconds. It reads every Python file under the repository root, tracked or not, so a local virtual environment or generated output inside the checkout multiplies its work: one such checkout had not finished after 46 minutes, and its tracked files alone took four. It also needs git, or `--project-version`, to name the project. On Windows this release stops at start-up with an invalid regular expression error (it builds a pattern from the path separator), so it needs a fixed build there. |

## Lifecycle

The router applies these defaults in `cmd/gortex/server.go` and
`cmd/gortex/mcp.go`:

| Knob              | Default      | What it does                                                                                          |
| ----------------- | ------------ | ----------------------------------------------------------------------------------------------------- |
| `WithIdleTimeout` | 10 minutes   | Subprocess closes if no `For()` / `ForSpec()` call lands in this window.                              |
| `WithReaperInterval` | 1 minute   | Background tick invokes `Reap()` to enforce the idle timeout.                                          |
| `WithMaxAlive`    | 6 servers    | LRU eviction kicks in when a seventh distinct server would spawn — the least-recently-used one closes. |

These defaults suit a polyglot workspace where most languages are
touched only intermittently. The idle timeout is overridable at runtime:
`GORTEX_LSP_IDLE_TTL` accepts a Go duration (`45m`, `2h`); `0` or a
negative value disables reaping entirely. Useful when a long enrichment
window should keep a warm server around — a big Roslyn workspace is
expensive to reload. The reaper interval and max-alive bound are still
compile-time (`lsp.NewRouter(...).With...`).

### Workspace roots

Each cached provider is keyed by `(spec, workspace)`, and the workspace
is what the language server is initialised against **and chdir'd into**.
It always comes from the tracked repo's own recorded path — never from
the directory the daemon process happened to be launched in. A daemon
tracking several repos is normally started from none of them, so a
workspace derived from its launch cwd would name a directory that exists
nowhere and fail the spawn.

The router therefore requires an absolute, existing directory and
rejects anything else before spawning. `gortex daemon --detach` can be
started from anywhere; no repo needs to be the daemon's cwd.

### Checkout workspaces

A routed checkout — a linked worktree served from its family's shared lane
(see [multi-repo.md](multi-repo.md#checkout-families-and-worktree-views)) — runs
its own enrichment stage against its own root when its working-tree layer is
built. Those servers are additional to the ones the tracked repositories keep
warm, since a worktree is a second copy of a repository that already has one, so
they are capped separately:

```yaml
semantic:
  checkout_lsp: on               # "" / "on" run the stage (default), "off" switches it off
  checkout_lsp_max_workspaces: 4 # slots the live (language, checkout root) pairs may spend
```

`checkout_lsp` is a tri-state: anything but an explicit `off` runs the stage, so
a config written before the knob existed keeps the shipped default.
`checkout_lsp_max_workspaces` is a global budget across every checkout of every
family; zero takes the built-in 4. It is the budget, not the switch, that bounds
the cost — set `checkout_lsp: off` to disable the stage rather than setting it
to zero.

The budget counts **slots, not workspaces**, because a language server's cost is
its resident set and those differ by an order of magnitude. One ordinary server
— the 200-500MB subprocess most of them are — spends one slot; a server whose
resident set is measured in gigabytes spends several, so the number bounds
approximate memory rather than instance count:

| server | languages | slots |
| --- | --- | --- |
| `jdtls` | `java` | 2 |
| `omnisharp` / `csharp-ls` | `csharp` | 2 |
| every other server | | 1 |

At the default of 4 that admits one heavy workspace with two ordinary ones
beside it, or two heavy ones on their own — where counting workspaces admitted
four of them, which on a worktree-heavy day is ~20GB of language servers on top
of what the tracked repositories keep warm. Raising the number raises the
weighted budget: `checkout_lsp_max_workspaces: 6` buys a third jdtls workspace,
or six ordinary ones. A budget below a server's own weight never admits that
server at all, which is how a machine says "no Java or C# servers for checkouts
here" without switching the stage off for every other language.

A pair the budget cannot admit is refused, not queued: a build that waits for a
server slot is a checkout whose view stops moving. The starved languages leave
the generation's language-server capabilities `incomplete` (and `off` leaves
them `disabled_by_config`), so a query through that view reports the shortfall
— on the response's `degraded_capabilities`, or as a typed refusal when the
caller required it ([mcp.md](mcp.md#capability-arguments)) — instead of
answering thinly and looking complete doing it. The next working-tree build
over that checkout runs the stage again. A pair a pass is currently holding is
never the eviction victim; otherwise the least-recently-acquired pair loses its
slots and its servers are stopped. Eviction gives back the victim's whole
weight, so displacing one heavy workspace makes room for two ordinary ones
rather than costing a second server as well. A refusal stops nothing: the
budget weighs what eviction could reach before taking any of it, so a pair that
would still not fit once every unheld pair was stopped leaves them all warm and
skips its stage alone.

The type check of a committed tree (the shared base, its advance, a commit
layer) takes a slot from the same budget and gives it back when it ends. To get
one it may stop unheld pairs the same way, least recently acquired first; a
checkout stopped like that warms up again at its next edit. Held pairs and other
committed trees' checks stay out of its reach, and when what is left does not
free enough it is refused, and the base or layer is published with its
type-checker results marked `incomplete`. Edits come first: one that needs the
slot ends the committed tree's check and takes it.

## Enrichment cost model

The resolution path (use 1 at the top of this page) runs as a batch
**enrichment pass** — one pass per (repository × language server) — that walks
the repo's nodes for that language and upgrades edges the AST resolver left
ambiguous. A pass runs up to five phases:

1. **Interface pass** — for each interface / abstract declaration, asks the
   server for its implementations (`textDocument/implementation`) and links the
   dispatch edges.
2. **Confirm pass** — for every ambiguous edge (one whose confidence the
   resolver could not raise to certainty), asks for the referent's references
   (`textDocument/references`) and confirms or refutes the edge. Grouped by
   referent file so each file opens once.
3. **Definition-rebind fallback** — for edges the confirm pass could not settle
   from references alone, asks for the call site's definition
   (`textDocument/definition`) and rebinds the edge to the concrete target.
   An answer that agrees with the heuristic target counts as
   `edges_confirmed`; an answer naming a different same-name declaration
   rewrites the edge (tagged `rebound_from`) and counts as `edges_rebound` —
   a correction of the heuristic graph, not a confirmation of it. One
   exception: an answer naming the *declared* dispatch member (interface /
   abstract base) while the stored target is one of its concrete
   implementations does not rewrite anything — the stored edge is a
   devirtualization guess definition cannot vouch for, so the compiler-proven
   edge to the declared member is added (`edges_added`) and the guess keeps
   its heuristic tier.
4. **References-add pass** — only for servers that expose references but not a
   call hierarchy; recovers the caller edges a declaration's references imply.
5. **Per-file sweep** — the whole-repo hover / hierarchy phase. Per function or
   method it prepares a call hierarchy and reads outgoing (and, where it helps,
   incoming) calls; per type or interface it reads the super/subtype hierarchy;
   per symbol it hovers for a type string.

Each phase opens the files it touches on the language server (`didOpen`) and
closes them when done (`didClose`). The first four phases carry most of the
precision gain; the sweep carries most of the cost — on a warm restart, where
every node already reloads with its resolved edges and type stamp, the sweep is
almost pure churn.

### Bounded document session

All five phases share one **document session** per pass. It opens each file on a
server at most once while the file is in use, keeps recently-closed files warm
in an LRU tail so a later phase reuses the open document instead of reopening
it, and closes everything at pass end. The simultaneously-open ceiling is
`2 × max_parallel` documents per server (floor 4): the pinned working set stays
within `max_parallel` (bounded by the pass's file semaphore) and the extra
headroom is the warm tail. `didOpen` / `didClose` stay paired per (file,
server) — a file opened on a server that later dies still gets its close attempt
on that server — while the server's open-document set stays bounded.

This matters most for `clangd` without a compilation database: every `didOpen`
triggers a full fallback-preamble + AST rebuild, so reopening the same file
across phases multiplies that cost.

### Servers that skip the lifecycle entirely

A server whose spec sets `NoDidOpen` answers position requests (hover,
references, call hierarchy) for files it loaded from its own workspace,
without any `didOpen` — and for one server family that is worth far more
than the saved notification. csharp-ls schedules read-only requests
concurrently but treats every `didOpen` / `didClose` as an exclusive write:
it waits for all in-flight reads to retire and blocks every read queued
behind it. A pass that interleaves opens with its queries therefore
serializes to single-request throughput no matter how many requests it
keeps in flight — measured on a real C# monorepo as ~8 req/s with the
lifecycle against ~1,000 req/s without it. With `NoDidOpen` the document
session degrades to a pure content cache (file bytes still read from disk
once per file) and the pass sends zero document notifications. The
`GORTEX_LSP_OPEN_DOCS` env var overrides in both directions: `1` forces
the lifecycle back on, `0` skips it for every server.

### Servers that skip the heavy request classes

A server whose spec sets `NoHeavyRequests` never receives the two request
classes that ride its find-references machinery: `textDocument/references`
and `callHierarchy/incomingCalls`. For the one spec that sets it today — C#
(`omnisharp`, including its `csharp-ls` fallback command) — the reason is a
memory leak, not throughput: released csharp-ls builds (≤ 0.26) hold ~10MB
plus a set of OS handles per references round trip and ~0.7MB per
incomingCalls, released only at process exit. A full enrichment pass over a
large repo pushes tens of GB through that leak, and a long-lived daemon
answering usage queries accumulates it one request at a time.

What changes under the opt-out:

- **Edge confirmation moves to definition.** The references confirm pass
  (phase 2) is skipped and the definition pass (phase 3) becomes the primary
  confirm source, covering every sited ambiguous edge — the same verdicts at
  position-request cost. Edge tiers and recall are unaffected.
- **`callHierarchy/incomingCalls` is never sent.** Dispatch fan-out stays
  with the graph-side interface-dispatch synthesizer; the outgoing side of
  the call hierarchy still runs.
- **The references-add pass (phase 4) is skipped** — it exists for servers
  without a call hierarchy and is references-driven by definition.
- **On-demand confirmation is disabled.** The query-time path that upgrades
  `find_usages` / `get_callers` answers with a live LSP round trip returns
  immediately for these servers, so C# usage queries answer from the stored
  graph tiers alone.

The `GORTEX_LSP_HEAVY` env var overrides the spec in both directions, with
the same value vocabulary as `GORTEX_LSP_OPEN_DOCS`: `on` / `1` / `true`
restores references and incomingCalls for an opted-out server, `off` / `0`
/ `false` disables them for every server, and an empty or unrecognised
value falls through to the spec. The knob is deliberately env-only: it
exists to match a specific server *build*, not a workspace, and a durable
config key would outlive the build it was set for.

> **Warning:** set `GORTEX_LSP_HEAVY=on` for C# only on a csharp-ls build
> that carries the FindReferences leak fix
> ([razzmatazz/csharp-language-server#410](https://github.com/razzmatazz/csharp-language-server/pull/410)).
> On any released build up to 0.26, a full heavy pass over a large repo can
> push ~30GB through the leak and OOM the server mid-pass.

### Sweep modes

The per-file sweep (phase 5) is gated by a **sweep mode**:

| Mode     | Behaviour                                                                                                                                                                                                                                                                                                                                                              |
| -------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `demand` | **Default.** Sweep a file only when its declarations still carry unresolved same-name call candidates (enrichment demand) or it carries a dispatch-relevant declaration: a callable taking part in dynamic dispatch, an interface, or a type involved in a super/subtype hierarchy (an `implements` / `extends` edge in either direction — a bare data type does not admit its file). In a language whose edge set carries no extractor-produced hierarchy edges at all (e.g. C, C++, Objective-C, Swift — the sweep's `typeHierarchy` hop is the only producer there), the type check falls back to admitting every type. A file with no signal is skipped, so a warm restart pays no sweep for it. Within a swept file, a node that already carries a `semantic_type` stamp from an earlier pass is not re-hovered. |
| `full`   | Sweep every file of the language — maximal hover and hierarchy coverage, the right choice for a first cold index.                                                                                                                                                                                                                                                       |
| `off`    | Skip the per-file sweep entirely. The confirm / rebind / references-add / interface passes still run, so edge tiers and recall are unaffected — only hover type strings and sweep-recovered hierarchy edges are dropped.                                                                                                                                                 |

Resolution precedence, highest first:

1. The `GORTEX_LSP_SWEEP` environment variable (`demand` / `full` / `off`, with
   `none` accepted as an alias for `off`; case- and whitespace-insensitive). Set
   it where you launch `gortex daemon` / `gortex server` to dial one run without
   editing config.
2. The `.gortex.yaml` key `semantic.lsp_sweep` (same values).
3. A per-server default. Most servers have none and fall through to the global
   default; **rust-analyzer defaults to `full`**. Rust method calls bind
   overwhelmingly to standard-library receiver types the graph never indexes, so
   static confirmation leaves rust-analyzer's net-new call-hierarchy edges on the
   table — its recall lives in the full sweep. Either operator source above
   overrides it, so `semantic.lsp_sweep: demand` (or the env) puts rust-analyzer
   back on the demand gate.
4. The `demand` default.

An unrecognised value at any level is ignored and the next source applies.

```yaml
semantic:
  enabled: true
  lsp_sweep: demand   # demand (default) | full | off
```

### Incoming-calls policy

In the sweep's call-hierarchy step, outgoing calls are always fetched — the
sweep visits every caller, so a declaration's outgoing hops alone reconstruct
every intra-repo static call edge. Incoming calls are fetched only where the
outgoing side is blind: a dispatch-relevant declaration (whose concrete callers
land on the incoming side of an interface method, not its outgoing side) or one
that still carries unresolved demand — or under `full` mode. Files are swept
demand-first, so a declaration whose incoming calls are skipped at a deadline
cut still loses no reachable edge. The count of declined round trips rides on
the pass-complete log as `incoming_calls_skipped`.

A server whose outgoing side omits property reads (`ty`: its outgoing calls
leave out `item.value` for a `@property def value`, while incoming calls on the
getter list every reader) is also asked for the incoming calls of every
property getter the sweep visits, one request per getter. The readers land as
`lsp_resolved` call edges at the read, as an outgoing hop would have put them.

### Compile-database preflight (clangd)

Before enriching a repository with a server that needs a compilation database
(`clangd`), gortex checks the workspace root for one of:

- `compile_commands.json` — canonical CMake / Bear output
- `build*/compile_commands.json` — out-of-tree build directories
- `compile_flags.txt` — clangd's flat-flags fallback
- `.clangd` — a hand-written clangd config

If none is present, clangd rebuilds a full fallback AST on every `didOpen`, and
opening a header directly makes it a standalone translation unit with no
cross-file signal to show for the cost. Rather than drive that churn, the pass
**degrades to reference confirmation**: it runs the confirm and rebind passes
(which work inside the fallback translation unit on fallback flags) and skips
the interface pass, the references-add pass, the entire per-file sweep, and all
header files. Edge tiers are unaffected, and the pass's yield lands under
`edges_confirmed` / `edges_rebound` as usual — a degraded pass that settles
most of its edges through the definition fallback reports mostly rebinds, not
zero yield. Hover type strings and call / type-hierarchy edges are absent for
that pass.

A degraded pass warns once with the remediation and marks its result
`degraded`. `index_health` surfaces a recommendation naming the repository and
provider:

> generate compile_commands.json (cmake -DCMAKE_EXPORT_COMPILE_COMMANDS=ON,
> bear -- make, or meson) at the repo root, then reindex

Degradation is deliberate, not a failure — `semantic_enrichment_ok` stays true.

### Telemetry

The pass-complete log line (`LSP enrich: hover phase complete`) carries the cost
accounting for the pass:

| Field | Meaning |
| ----- | ------- |
| `sweep_mode` | The effective sweep mode for the pass. |
| `did_opens` | Total `didOpen` calls across every phase. |
| `reopened_files` | Files opened more than once (a warm-tail miss). |
| `doc_evictions` | LRU evictions — a `didClose` forced to make room. |
| `peak_open_docs` | Peak simultaneously-open documents on any one server. |
| `req_references`, `req_implementations`, `req_definitions`, `req_hovers` | Per-method request counts. |
| `req_prepare_call_hierarchy`, `req_outgoing_calls`, `req_incoming_calls` | Call-hierarchy request counts. |
| `incoming_calls_skipped` | Incoming-calls round trips the policy above declined. |
| `req_prepare_type_hierarchy`, `req_supertypes`, `req_subtypes` | Type-hierarchy request counts. |
| `skipped_already_stamped` | Nodes whose hover was skipped because they already carried a `semantic_type`. |

A degraded pass logs `LSP enrich: degraded pass complete (reference
confirmation only)` instead, with `degraded=true` and the document-open counters
but no hover / hierarchy counts.

## Diagnostics

Two surfaces:

### Pull (poll-based)

`get_diagnostics` returns the most recent `publishDiagnostics` payload
the LSP server produced for a file. Use it for one-shot reads, batch
checks, or contexts where the agent doesn't maintain a long-lived
session.

### Push (opt-in)

`subscribe_diagnostics` opts the calling MCP session into
`notifications/diagnostics` push events. After subscribing, every LSP
`publishDiagnostics` for any router-managed server is forwarded to the
session as an MCP notification with this shape:

```json
{
  "method": "notifications/diagnostics",
  "params": {
    "uri":         "file:///abs/path/to/main.go",
    "path":        "/abs/path/to/main.go",
    "server":      "gopls",
    "diagnostics": [
      { "range": {"start": {"line": 41, "character": 4}, "end": {...}},
        "severity": 1, "message": "missing return", "source": "gopls" }
    ]
  }
}
```

Push semantics:

- **Opt-in per session.** Sessions that never call `subscribe_diagnostics`
  receive nothing — no broadcast spam.
- **Delta-only.** Identical re-publishes (which some servers emit on
  every save even when nothing changed) are suppressed at the
  broadcaster — your subscribers only see real changes.
- **All-router-managed servers.** One subscription covers every spec
  the user enabled in config. The `server` field on each notification
  identifies which LSP produced the payload.
- **Non-blocking.** Notifications use `SendNotificationToAllClients`
  which drops to an error hook when a session's notification channel
  is full — slow consumers don't block the LSP message-pump.

Call `unsubscribe_diagnostics` to opt back out (idempotent).

Pair with `get_code_actions` + `apply_code_action` + `fix_all_in_file`
for the full edit-time diagnostic loop without polling.

## Language-specific behaviour

A few servers need per-language handling beyond the generic router. These
knobs are **environment variables** read by the daemon process — set them
where you launch `gortex daemon` / `gortex server`. There is no `.gortex.yaml`
key for them today; the one exception is `GORTEX_LSP_JDTLS_XMX`, which is also
read from the server's `env:` list (see the heap cap below).

### C# — NuGet audit advisories (`omnisharp` / `csharp-ls`)

The Roslyn `MSBuildWorkspace` these servers build escalates a NuGet audit
*warning* (the `NU19xx` family — e.g. a transitively vulnerable package) to a
**fatal** project-load failure and drops every project that references the
flagged package. Those projects then have no compilation, so the server emits
false `CS####` "unresolved type / namespace" diagnostics — even though
`dotnet build` / `dotnet test` keep `NU19xx` a non-fatal warning and succeed.

Gortex applies two complementary, C#-scoped fixes, **both on by default**:

| Env var | Default | Effect |
| --- | --- | --- |
| `GORTEX_LSP_CSHARP_RESTORE` | on | Before spawning the C# server, run `dotnet restore <resolved solution> -p:NuGetAudit=false` in the workspace (falling back to a bare directory restore when no solution resolves) so the MSBuild workspace loads every project (root-cause fix). Best-effort: a failure logs and falls through to a normal spawn; skipped on passive IDE attach and when `dotnet` is not on `PATH`. |
| `GORTEX_LSP_CSHARP_DIAG_FILTER` | on | Strip diagnostics whose code is the `NU####` NuGet family from `publishDiagnostics` before storing / fanning out (symptom fix). Deliberately narrow — real `CS####` compiler diagnostics always pass through. |
| `GORTEX_LSP_CSHARP_SOLUTION` | unset | Solution csharp-ls loads and the pre-restore targets — a PATH-style list of `.sln`/`.slnx` paths (relative to a workspace root, or absolute inside one); each tracked root uses the first entry that resolves inside it, so one daemon-global value serves a multi-repo daemon. Unset auto-detects a lone root-level solution; a falsy value (`0` / `off` / `false` / `no` / `none`) disables injection and auto-detect, leaving csharp-ls's own recursive discovery untouched. The resolved pin and any ignored entries are logged at spawn. |
| `GORTEX_LSP_RESOLVER_CSHARP` | off | Opt-in: add csharp-ls to the resolve-time LSP helper for repos with C# intent (root-level `.sln`/`.slnx`/`.csproj`). Any set, non-falsy value enables (`1` / `true` / `on` / `yes`); off by default because a Roslyn workspace load costs real memory and startup time. |

Set either to a falsey value (`0` / `off` / `false` / `none`) to disable it —
e.g. `GORTEX_LSP_CSHARP_RESTORE=0` for offline / air-gapped indexing or to
keep indexing off the network. Restore is on by default because gortex only
indexes repositories you explicitly add (it never auto-discovers), and
spawning the C# server already evaluates the project's MSBuild graph — so the
restore adds no execution surface beyond the workspace load it precedes. A
successful restore logs `lsp: csharp pre-restore complete (NuGetAudit
suppressed)`; a failure logs `lsp: csharp pre-restore failed; spawning server
anyway` with the restore output tail.

### Java — build-backed resolution (`jdtls`)

By default `jdtls` runs in a **no-build** mode (JRE-only classpath, Maven /
Gradle import and autobuild disabled) so indexing an untrusted Java repo never
runs its build. Resolution is more limited in this mode (jdtls falls back to
an "invisible project"). Set `GORTEX_LSP_JDTLS_TRUST_BUILD=1` (or `true`) to
allow full Maven / Gradle import + autobuild for higher-fidelity resolution —
**opt-in**, because it executes the repository's build tooling. Enable it only
for repositories you trust.

### Swift — build server configs (`sourcekit-lsp`)

`sourcekit-lsp` reads Build Server Protocol configs — a `buildServer.json`, or
any file in a `.bsp/` directory (including a `.bsp` that is a symlink) — and
launches the command they name, so such a file in a repository is code that
runs when Gortex opens it. Without the opt-in below Gortex therefore:

- does not start `sourcekit-lsp` (or any server that serves Swift, whatever
  launcher starts it) when the workspace root or an additional workspace folder
  has such a config, checked through the root's resolved path on every start
  and restart; and
- never opens a Swift file, during enrichment or on demand, whose directory or
  any directory above it up to the root has one, since opening it would make a
  running server discover that directory as a workspace. A config in a
  subdirectory skips only the files beneath it; the rest of the repository is
  still enriched.

A skipped enrichment pass is reported with the reason (`index_health`),
on-demand tools such as `get_diagnostics` return the same reason, and the
daemon logs one warning per workspace naming the variable below. Every other
language, and Swift repositories without such a file, are unaffected.

Set `GORTEX_ALLOW_LOCAL_BUILD_SERVERS=1` (or `true`) in the daemon's
environment to allow it for repositories you trust. It is read from the
daemon's environment only; no repository or user config file can set it, and
an embedded `gortex mcp` ignores it. The check runs
on every server start, so after setting it restart the daemon; re-index the
repository if you want the skipped enrichment pass to run at the same commit.

### Servers that run the project's build

Several servers compile or evaluate project files to answer queries. Any
agent with access to Gortex can write those files and then, with an ordinary
read, make such a server run them as you. Gortex therefore keeps every
build-running server **off by default**, and runs the ones that can work
without build code in a build-free mode.

| Server | Default | Trust variable |
| --- | --- | --- |
| `rust-analyzer` | on, with build scripts, proc-macros and check-on-save off (`cargo.buildScripts.enable`, `procMacro.enable`, `checkOnSave` sent as `false`) | `GORTEX_LSP_RUST_TRUST_BUILD` restores them |
| `jdtls` | on, with Maven / Gradle import and autobuild off (above) | `GORTEX_LSP_JDTLS_TRUST_BUILD` |
| `phpactor` | on, without including the project's Composer autoloader (`composer.enable: false`); its indexer still locates classes. intelephense runs no project code | `GORTEX_LSP_PHP_TRUST_BUILD` |
| `sourcekit-lsp` | **off**; when on, gated on `Package.swift`, `Package@swift-*.swift`, `Package.resolved`, `.sourcekit-lsp/config.json` | `GORTEX_LSP_SWIFT_TRUST_BUILD` |
| `kotlin-language-server` | **off**; when on, gated on Gradle and Maven build files (`*.gradle(.kts)`, `gradle.properties`, the wrappers, `gradle/wrapper/*`, version catalogs, `buildSrc/`, `pom.xml`, `.mvn/`) | `GORTEX_LSP_KOTLIN_TRUST_BUILD` |
| `omnisharp` / `csharp-ls` (and the C# pre-restore) | **off**; when on, gated on MSBuild files (`*.csproj`, `*.fsproj`, `*.vbproj`, `*.proj`, solutions, `*.props`, `*.targets`, `*.rsp`, `global.json`, `nuget.config`, `omnisharp.json`) | `GORTEX_LSP_CSHARP_TRUST_BUILD` |
| `ruby-lsp` / `solargraph` | **off**; when on, gated on `Gemfile` / `gems.rb`, their lockfiles, `*.gemspec`, `.bundle/config`, `.rubocop.yml`, `.solargraph.yml`, `ruby_lsp/` add-ons | `GORTEX_LSP_RUBY_TRUST_BUILD` |
| `zls` | **off**; when on, gated on `build.zig`, `build.zig.zon`, `zls.json` | `GORTEX_LSP_ZIG_TRUST_BUILD` |
| `ocamllsp` | **off**; when on, gated on `dune`, `dune-project`, `dune-workspace`, `.merlin` | `GORTEX_LSP_OCAML_TRUST_BUILD` |
| `lua-language-server` | **off**; when on, gated on `.luarc.json` / `.luarc.jsonc` | `GORTEX_LSP_LUA_TRUST_BUILD` |
| `haskell-language-server` | **off**: type checking runs Template Haskell, which any source file can enable | `GORTEX_LSP_HASKELL_TRUST_BUILD` |
| `elixir-ls` | **off**: loading the project compiles it, which runs module bodies and macros from every source file | `GORTEX_LSP_ELIXIR_TRUST_BUILD` |
| `pyrefly` | **off**: it runs the interpreter, or interpreter-finding command, the project's `pyrefly.toml` / `pyproject.toml` names, or a venv it finds in the project. pyright (the default Python server) and ty stay on | `GORTEX_LSP_PYREFLY_TRUST_BUILD` |

> **Note on `rust-analyzer`:** even in its default build-free mode (build
> scripts, proc-macros, and check-on-save off), `rust-analyzer` still runs
> `cargo metadata` to load the workspace graph. That can fetch git and registry
> dependencies declared in `Cargo.toml` over the network from the daemon
> process — outside an agent's sandbox. Set `GORTEX_LSP_DISABLE=rust-analyzer`
> in the daemon's environment to turn `rust-analyzer` off for every repository
> if you want to prevent that network access.

**Turning them on.** Pick one of:

- `gortex init` asks when any of these servers is installed (off, this
  project, or every project), and `gortex init --lsp-build-trust
  off|project|global` sets it without the wizard;
- `gortex config lsp-build-trust project [path]` / `global` / `off` changes it
  later, and `gortex config lsp-build-trust status [path]` shows it. Each
  change leaves exactly the setting asked for: `project` also clears the
  global setting, and `off` also removes a parent project entry that covered
  the path (it says which). Both print the setting now in effect, and warn
  when a trust variable is set in the environment;
- edit your user config by hand:

  ```yaml
  # ~/.gortex/config.yaml (or $XDG_CONFIG_HOME/gortex/config.yaml)
  lsp:
    build_trust:
      global: []            # servers trusted everywhere: names, languages, or "all"
      projects:
        - root: /home/me/src/app
          servers: [swift]  # empty or omitted: every server
  ```

- or set the server's variable (or `GORTEX_LSP_TRUST_BUILD=1` for all of them)
  in the daemon's environment.

The setting is read only from your user config (`~/.gortex/config.yaml`, or
`$XDG_CONFIG_HOME/gortex/config.yaml`) and the daemon's environment: neither a
repository's `.gortex.yaml` nor a server config file passed via `--config`
grants trust, and agent sessions cannot write your config directory. Run
`gortex config lsp-build-trust status` to see which config file is read.

- **The trust variables are read from a daemon you start yourself**
  (`gortex daemon start`, or the installed service). Variables set by an MCP
  client's configuration are not used by an embedded `gortex mcp` (enabled by
  `mcp.allow_embedded`), which ignores `GORTEX_LSP_<SERVER>_TRUST_BUILD`,
  `GORTEX_LSP_TRUST_BUILD` and `GORTEX_ALLOW_LOCAL_BUILD_SERVERS` and logs one
  warning naming them, or by a daemon Gortex starts automatically, which is
  started without them and warns that it was.
- **A Gortex config inside a repository is not used** for build trust or for
  `mcp.allow_embedded`. When the user config path (after `XDG_CONFIG_HOME`,
  `HOME` and symbolic links are resolved) lies inside a served or tracked
  repository, or inside the working directory, nothing is trusted from it, and
  `gortex config lsp-build-trust status` says the config is not used. A
  working directory that is your home directory or one of its parents does not
  count.

Turning servers on applies the next time Gortex uses them, with no
restart. Turning them off stops new files reaching them at once; a server
already running keeps running until the daemon restarts (`gortex daemon
restart`). Deleting the user config resets build trust: a running daemon
writes its tracked repositories back to it, but not `lsp.build_trust`.

**The build-file gate (second layer).** Once a server with build files is on,
it is still not started in a workspace, and no file is opened in it, while one
of its build files is untracked, staged but not committed, or differs from
`HEAD` — in the opened file's directory or any directory above it up to the
workspace root (checked on every open), or elsewhere in the work tree as `git
ls-files` lists it (refreshed at most every 30 seconds, and on every server
start). The gate always checks against the workspace the server serves, not a
directory a tool passes in. It compares each file's bytes with the blob `HEAD`
records (a checkout with CRLF line endings matches; a committed symbolic link
must keep its committed target text, and its target must be committed and
unchanged too), and caches its verdict by the file's identity, size and
modification time. It is a second layer, not a boundary: see the risks you
accept by turning a server on in
[SECURITY.md](../SECURITY.md#language-servers-and-repository-build-code).

A refused workspace or document is reported like the build server case above:
the enrichment pass is skipped with the reason, on-demand tools return it, and
the daemon logs one warning per server and workspace.

Agent sessions cannot write the files that pick what these servers run,
whatever their contents — `.sourcekit-lsp/`, `buildServer.json`, `.bsp/`,
`.swiftpm/`, `.build/`, `rust-analyzer.toml`, `rust-project.json`,
`.cargo/config(.toml)`, `rust-toolchain(.toml)`, `.phpactor.json` /
`.phpactor.yml`, `*.pth`, `pyvenv.cfg`, `.venv/`, `venv/`, `site-packages/`,
`node_modules/`, `.ruby-lsp/` and `.terraform/` — at any depth (see
[SECURITY.md](../SECURITY.md#language-servers-and-repository-build-code)).

### Java — heap cap (`jdtls`)

Gortex starts `jdtls` with a 2 GiB maximum heap (`--jvm-arg=-Xmx2G`). Without
a cap the JVM's heap ceiling is a quarter of physical RAM, and G1 lets the heap
grow to it before collecting, so one server can hold many gigabytes of garbage.
On a Linux or macOS host with less than 8 GiB of RAM the default is lowered to
a quarter of RAM (at least `1G`, the launcher's fixed `-Xms`), so it never
raises the JVM's own ceiling. Where Gortex cannot read host RAM (other
platforms) the default stays `2G`, and in a container with a memory limit below
host RAM the default is computed from host RAM; set the cap explicitly there.

Set `GORTEX_LSP_JDTLS_XMX` to change the cap (JVM size syntax, e.g. `4G` or
`3072m`; at least `1G`) or to `off` (or `0`, `false`, `no`, `n`, `none`) to pass
none, either in the daemon's environment or in the server's `env:` list in
`.gortex.yaml` (which wins). No cap is added when the configured `jdtls` args
already size the heap with any max-heap or max-RAM flag (`-Xmx`,
`-XX:MaxHeapSize=`, `-XX:MaxRAM=`, `-XX:MaxRAMPercentage=`,
`-XX:MaxRAMFraction=`), or when `JDK_JAVA_OPTIONS`, `JAVA_TOOL_OPTIONS` or
`_JAVA_OPTIONS` does (in the server's `env:` or the daemon's environment) and
`GORTEX_LSP_JDTLS_XMX` is unset. The chosen value is logged as
`lsp: jdtls max heap` when the server starts, with a warning when
`_JAVA_OPTIONS` sets an explicit max heap (`-Xmx` or `-XX:MaxHeapSize=`),
which the JVM applies after the command line.

The cap goes through the upstream `jdtls` launcher's `--jvm-arg` option, and
heap flags in the configured args only count in that form
(`--jvm-arg=-Xmx4G`): the launcher passes other unrecognised args to jdtls
itself, not to the JVM. A packaged `jdtls` wrapper that runs `java` directly may
not understand `--jvm-arg`; if jdtls fails to start or ignores the cap, set
`GORTEX_LSP_JDTLS_XMX=off` and size the heap through the wrapper.

## Troubleshooting

- **Java enrichment failing, `OutOfMemoryError` in jdtls's stderr:** the
  project needs more than the default heap cap, which is likely with
  `GORTEX_LSP_JDTLS_TRUST_BUILD=1` or many workspace folders. Raise
  `GORTEX_LSP_JDTLS_XMX` (e.g. `4G`).
- **`no_lsp_for` error:** the file extension didn't match any
  registered spec. Either the spec isn't enabled in `.gortex.yaml`, or
  the binary isn't on `PATH`. Run the spec's `--version` directly to
  confirm install.
- **`router spawn <name>: ...` error:** the binary was on `PATH` at
  boot but the subprocess failed to initialise (commonly a missing
  dependency such as `node` for `pyright`, or a workspace-config
  mismatch). The error surfaces the LSP server's stderr.
- **`semantic enrichment complete` logged at warn, `unresponsive: true`
  in `index_health`:** the server started but answered none of the
  requests the pass sent (every one timed out or failed), so the pass
  produced nothing for that language and `semantic_enrichment_ok` is
  false. `degraded_reason` gives the request count. A server that is
  still warming up, for example on its first index of a workspace, can
  also time out every request of a small pass (30 s each by default;
  `GORTEX_LSP_CALL_TIMEOUT` changes it); the flag clears on the next
  pass once it answers. If it persists, run the server by hand against the
  repository, or try a newer release of it.
- **`workspace ... is not usable as a working directory` error:** the
  caller supplied a workspace root that names no directory. The router
  refuses it rather than spawning the server there, because that value
  becomes the subprocess's working directory. A rejection is local to
  the one workspace — the spec stays available for every other tracked
  repo.
- **Server keeps restarting:** the idle reaper closed it, then the
  next request re-spawned. Raise `GORTEX_LSP_IDLE_TTL` (Go duration;
  `0` disables reaping) if this hurts warm-cache benchmarks.
- **High memory under polyglot load:** lower `WithMaxAlive` from 6 to
  3-4. The LRU evicts the least-recent server transparently.

## Implementation notes

- The router lives at `internal/semantic/lsp/router.go`. It satisfies
  the `semantic.LSPRouter` interface so `semantic.Manager` can drive
  batch enrichment without taking a hard import dependency on the lsp
  package (which would create a cycle — lsp already imports semantic
  for the Provider interface).
- `tools_lsp.go::lspProviderForPath` queries the router first; if no
  router is wired (legacy boot paths, tests), it falls back to a scan
  through `Manager.AllProviders()` so user-defined daemons (specs not
  in the registry) still work.
- One `*lsp.Provider` per spec, regardless of how many MCP sessions
  hit it. Concurrency is bounded by `ServerSpec.MaxParallel` (6-10
  inflight requests per server depending on the spec).
  `semantic.lsp_max_parallel` in config overrides the spec's cap for
  every router-spawned server — the durable knob for a machine whose
  servers multiplex better than the conservative default assumes. The
  `GORTEX_LSP_MAX_PARALLEL` env override wins over both for one-run
  experiments (and also reaches resolver-pool providers, which take env +
  spec only; legacy config-declared providers keep their explicit
  setting). Non-positive or unparseable values fall through.
