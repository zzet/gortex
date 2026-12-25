# Contributing to Gortex

Thank you for considering contributing to Gortex! This guide will help you get
started.

## Come say hello

Most day-to-day discussion happens on Discord:

**[discord.gg/39MFHu3J5d](https://discord.gg/39MFHu3J5d)**

If you're new, join and introduce yourself — what you work on, which languages
or ecosystems you care about, and what brought you to Gortex. It's the fastest
way to:

- find out whether someone is already working on the thing you want to build,
- sanity-check a design before you write the code,
- get unstuck on a build, a tree-sitter grammar, or a failing test,
- coordinate on larger changes that touch several subsystems.

Issues and pull requests are still the source of truth for anything that ships.
Discord is where the coordination happens so PRs don't collide.

Please also read the [Code of Conduct](CODE_OF_CONDUCT.md); it applies to
Discord, issues, and pull requests alike. Security issues go through
[SECURITY.md](SECURITY.md), **not** a public issue.

## Licensing of contributions

Gortex is released under the [Apache License, Version 2.0](LICENSE.md).
By submitting a contribution (a pull request, patch, or other work) you
agree that it is licensed to the project under the same Apache 2.0 terms,
as described in section 5 of the License. You retain copyright in your
contribution; the project retains a perpetual, worldwide, royalty-free
license to use, modify, and redistribute it as part of Gortex.

Contributors are listed in [CONTRIBUTORS.md](CONTRIBUTORS.md). Add yourself
to that file in a dedicated PR, linking your previous contributions, if you'd
like to be credited.

## Getting Started

### Prerequisites

- Go 1.26+ (the toolchain version is pinned in `go.mod`; CI builds with it)
- CGO enabled and a working C/C++ compiler — tree-sitter grammars are C.
  On Windows the mingw-w64 toolchain works; that's what CI uses.
- Git

### Building

```bash
git clone https://github.com/zzet/gortex.git
cd gortex
go build -o gortex ./cmd/gortex/
```

A cold build compiles several hundred vendored tree-sitter grammars, so expect
minutes rather than seconds the first time. Later builds hit the Go build cache
and are fast.

Add `-trimpath` (as `AGENTS.md` and the Makefile do) if you work in more than
one worktree: it keeps the Go build cache shared between them, at the cost of
module-relative paths in stack traces. CI builds untrimmed.

`make build` does the same thing but adds `-tags llama` for the in-process
llama.cpp LLM provider. The plain `go build` above is the configuration CI
checks and is the right default for most work. Other optional build tags:

| Tag | Enables |
|-----|---------|
| `llama` | In-process llama.cpp provider (`llm.provider: local`) |
| `embeddings_onnx` | ONNX Runtime embedding backend |
| `embeddings_gomlx` (+ `XLA`) | GoMLX embedding backend |
| `netgo,osusergo,static_link` | The fully static Linux release build |

### Running Tests

```bash
make test PKGS=./internal/<pkg>/...   # the packages you touched
make test                              # every package
```

CI runs the suite under `-race` on Linux. A few packages — `internal/indexer`,
`internal/mcp` and `internal/graph/store_sqlite` in particular — are slow under
`-race`, so if you hit the default 10-minute panic, raise the timeout rather
than assuming a hang. CI leaves SQLite's transpiled C and its libc out of race
instrumentation, which makes those packages several times faster; to match it
locally, add
`-gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false`.

To run a package the way CI does, one worker process per CPU:

```bash
TEST_RACE=true go run ./scripts/ci-test --partition mcp+store
```

### Linting

```bash
make lint      # golangci-lint run --timeout=5m
```

**A green test run is not the full CI gate.** CI pins golangci-lint to
**v2.14.0** and fails the build on any finding. Run it locally before opening a
PR — config lives in [`.golangci.yaml`](.golangci.yaml).

```bash
make fmt       # gofmt -s -w .
```

### Running Benchmarks

```bash
make bench
```

Or target a single package:

```bash
go test -bench=. -benchmem ./internal/parser/languages/
go test -bench=. -benchmem ./internal/query/
go test -bench=. -benchmem ./internal/graph/
```

### What CI checks

A PR containing only verified additions or edits to Markdown under `docs/`
can skip product tests, builds, lint and benchmarks. Planning, its policy tests,
**CI result** and separate security checks remain in place. The adapter-count
documents (`docs/agents.md` and `docs/skills.md`), empty comparisons and changes
with `ci:macos` or a full-suite override keep standard checks.

A verified PR changing only ordinary Go files of the standalone `bench/load`
client keeps full harness tests on Linux and Windows and all lint checks.
It skips product builds, runtime smoke and unrelated microbenchmarks. See
[Standalone load client changes](docs/ci-testing.md#standalone-load-client-changes)
for the eligibility rules. Use `ci:macos` or `ci:full` to request broader checks.

Standard PRs run the following checks
([`.github/workflows/ci.yml`](.github/workflows/ci.yml)):

- affected complete packages on PRs, and the full test suite on main/manual
  runs, under `-race` on `ubuntu-24.04` (with coverage on full runs) and
  without `-race` on `macos-latest` and `windows-latest`, as several jobs per OS
  (macOS still race-checks the indexer's watcher tests). A batch of tests or a
  package that fails while other tests share the runner is rerun once, whole
  and alone; if every test passes then, the job passes and flags the failure
  as flaky. A data race, a panic, a crash or a timeout is never rerun.
- `go build` on each OS
- a static Linux build (`netgo,osusergo,static_link`) verified to be
  self-contained and smoke-tested inside `debian:11` and `alpine:3`
- golangci-lint
- builds with the ONNX and GoMLX embedding tags
- [parser, query and graph microbenchmarks](docs/ci-testing.md#pr-microbenchmarks)
  unless the plan verifies unrelated test-only edits; `ci:full` forces them

See [CI test selection](docs/ci-testing.md) for full-suite fallbacks, the
`ci:full` PR label, and the `CI_FULL_TESTS=true` repository rollback switch.
CI/dependency changes and Dependabot PRs always run the full suite.

Pull requests run no macOS jobs (tests or build) unless they carry the
`ci:macos` or `ci:full` label, or change a file whose build only macOS can
check (such as `foo_darwin.go`). When a PR changes another macOS-sensitive path
(darwin-specific or cgo Go files, `internal/platform`, path keys, the file
watcher, daemon start and socket code, native sources, `go.mod`/`go.sum`, or
the CI workflows and scripts), the job summary lists it; add `ci:macos` to test
it on macOS before merging. Pushes to `main` always run the macOS test
partitions and the macOS build. A plain push to `main` leaves the macOS watcher race job
and the bench harness tests to the nightly run; `ci:full`, manual runs and the
nightly run include them. Other labels do not start CI work.

Additional workflows cover security scanning, the install script, init smoke
tests, and skill drift.

## How to Contribute

### Reporting Bugs

- Open an issue with a clear description
- Include the output of `gortex version` and `go version`
- Provide a minimal reproduction if possible

### Suggesting Features

- Open an issue describing the feature and its use case
- For language support requests, say whether an upstream tree-sitter grammar
  exists — see [Adding a Language](#adding-a-language) for the tiers

### Submitting Code

1. Fork the repository
2. Create a feature branch (`git checkout -b feature/my-feature`)
3. Write tests for your changes
4. Ensure tests for the packages you touched pass (`make test PKGS=./internal/<pkg>/...`); CI runs the full suite
5. Ensure the linter is clean (`make lint`)
6. Commit with a clear message
7. Open a pull request and fill in the template

Small, focused PRs get reviewed fastest. If a change is large or crosses
subsystem boundaries, raise it on Discord or in an issue first — it's much
cheaper to redirect a design than a finished branch.

## Adding a Language

This is one of the most impactful contributions. Gortex indexes languages
through three engine tiers, in order of decreasing extraction depth and
increasing ease:

1. **Bespoke tree-sitter** — a vendored grammar under
   [`internal/parser/tsitter/`](internal/parser/tsitter/) plus a hand-tuned
   extractor in [`internal/parser/languages/`](internal/parser/languages/) with
   per-language S-expression queries. Worth it when you need ORM, contract,
   dataflow, or scope-aware call resolution.
2. **Regex** — pattern-matched line scanning for languages with no upstream
   grammar. Shared block helpers live in `helpers_indent.go`.
3. **Forest signature-only** — if
   [`alexaandru/go-sitter-forest`](https://github.com/alexaandru/go-sitter-forest)
   already ships a grammar, add the module and append one row to
   `forestLanguages` in
   [`forest_registrations.go`](internal/parser/languages/forest_registrations.go).
   Cheapest path, broadest coverage, no deep extraction.

[**docs/languages.md**](docs/languages.md) documents each tier, the current
language matrix, and the exact steps — read it before you start.

Hand-written extractors implement the `parser.Extractor` interface
([`internal/parser/extractor.go`](internal/parser/extractor.go)) and are
registered in `RegisterAll` in
[`register.go`](internal/parser/languages/register.go). Registration order
matters: extractors registered before `registerForestLanguages` claim their
extensions ahead of the generic forest grammars.

**What to extract (in priority order):**

- Functions/methods with `EdgeMemberOf` to their class/type
- Classes/types/interfaces
- Interface method specs in `Meta["methods"]` (enables IMPLEMENTS inference)
- Imports
- Call sites
- Variables/constants

**Reference implementations:**

- `golang.go` — the most complete extractor
- `python.go` — simple OOP language
- `rust.go` — systems language with impl blocks
- `nim.go` / `abap.go` — regex-tier templates
- `yaml.go` — simple config extractor

Every extractor ships a `_test.go` with at least a happy-path and an
empty-input case. Debug the AST first — tree-sitter node types vary between
grammars.

## Code Style

- Follow standard Go conventions (`gofmt -s`, `go vet`, golangci-lint)
- No unnecessary abstractions — three similar lines is better than a premature
  helper
- Comments explain *why*, not *what*; match the density of the surrounding code
- Tests should be self-contained with inline source snippets
- Extractor test helpers (`nodesOfKind`, `edgesOfKind`) are shared across test
  files

## Project Structure

```
cmd/gortex/          CLI entry point and subcommands
pkg/gortex/          Public API for embedding Gortex in another Go program
docs/                Reference documentation (see below)
internal/
  analysis/          Communities, processes, hotspots, architecture rollups
  contracts/         Contract definitions and checking
  daemon/            Long-running daemon: lifecycle, watchers, federation
  graph/             Core graph data structures (Node, Edge, Graph)
  indexer/           Directory walker, file watcher, incremental reindex
  llm/               LLM providers and the `ask` agent
  mcp/               MCP server and tool handlers
  parser/            Extractor interface, tree-sitter plumbing, registry
    languages/       Per-language extractors (one file each)
    forest/          Generic signature-only extractor over go-sitter-forest
    tsitter/         Vendored grammar wrappers for the bespoke tier
  persistence/       SQLite graph store and sidecars
  query/             Query engine (BFS traversal, SubGraph)
  resolver/          Cross-file reference resolution, IMPLEMENTS inference
  review/            PR review and diff analysis pipeline
  search/            FTS adapter, trigram, and semantic search
  server/            HTTP transports and the web dashboard
```

`internal/` holds many more focused packages than the ones above; those are the
load-bearing ones to know first.

## Public API (`pkg/gortex`)

`New(opts ...Option) (*Engine, error)` opens a SQLite graph store, which can
fail — construction returns an error rather than a bare `*Engine`. Pass
`WithStorePath` to keep the store at a path of your choosing and reuse the
index on the next run; without it the store lives in a temp directory.

Every `Engine` must be closed. `Close` checkpoints the write-ahead log, closes
the database handle, and removes the temp directory when `New` created one —
skipping it leaks a file handle and a background goroutine.

## Where to Read Next

| Doc | Covers |
|-----|--------|
| [docs/architecture.md](docs/architecture.md) | How the pieces fit together |
| [docs/languages.md](docs/languages.md) | Language matrix and adding a language |
| [docs/mcp.md](docs/mcp.md) | MCP server, tool presets, transports |
| [docs/cli.md](docs/cli.md) | CLI verb reference |
| [docs/llm.md](docs/llm.md) | LLM provider configuration |
| [docs/features.md](docs/features.md) | Capability tour |
| [AGENTS.md](AGENTS.md) | Repo conventions for coding agents |
| [CLAUDE.md](CLAUDE.md) | Imports `AGENTS.md` and adds the Claude Code-only notes |

## Questions?

Ask on [Discord](https://discord.gg/39MFHu3J5d), open an issue, or start a
discussion. We're happy to help!
