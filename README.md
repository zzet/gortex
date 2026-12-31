<div align="center">

<img src="assets/wall.svg" alt="Gortex" width="460">

### One fast live code graph for your coding agents

Your agents stop grepping and re-reading files. Gortex hands each one the exact source, callers and blast radius in one call, across every repository and worktree, fresh after every edit. One local daemon serves Claude Code, Codex, Cursor and 18 more agents in parallel.
One signed binary, no npm, pip or dependency chain · 100% local · Apache-2.0

[![CI](https://github.com/zzet/gortex/actions/workflows/ci.yml/badge.svg)](https://github.com/zzet/gortex/actions/workflows/ci.yml)
[![Latest release](https://img.shields.io/github/v/release/zzet/gortex?logo=github&sort=semver)](https://github.com/zzet/gortex/releases/latest)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE.md)
[![SLSA 3](https://img.shields.io/badge/SLSA-Level%203-green)](https://slsa.dev/spec/v1.0/levels#build-l3)
[![Sigstore signed](https://img.shields.io/badge/sigstore-signed-66D4FF?logo=sigstore&logoColor=white)](docs/installation.md#verifying-releases-supply-chain-security)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/zzet/gortex/badge)](https://scorecard.dev/viewer/?uri=github.com/zzet/gortex)
[![Discord](https://img.shields.io/badge/Discord-join-5865F2?logo=discord&logoColor=white)](https://discord.gg/39MFHu3J5d)
[![Sponsor Gortex](https://img.shields.io/badge/Sponsor-ea4aaa?logo=githubsponsors&logoColor=white)](https://github.com/sponsors/zzet?metadata_campaign=gortex_readme_badge)
<br />
[![macOS](https://img.shields.io/badge/macOS-supported-blue.svg)](#)
[![Linux](https://img.shields.io/badge/Linux-supported-blue.svg)](#)
[![Windows](https://img.shields.io/badge/Windows-supported-blue.svg)](#)

<a href="https://trendshift.io/repositories/36832" target="_blank"><img src="https://trendshift.io/api/badge/repositories/36832" alt="zzet%2Fgortex | Trendshift" width="250" height="55"/></a>

[Get started](#get-started) · [What your agent can do](#what-your-agent-can-do) · [Benchmarks](#benchmarks) · [Docs](#documentation) · [Discord](https://discord.gg/39MFHu3J5d)

</div>

## Why

A coding agent explores code through text: search, read a range, search again, open the next file. Each step is a tool call
and a slice of context, and the agent still infers who calls what from text matches.

Gortex indexes your repositories into a graph of symbols, calls, types, routes and cross-service contracts, keeps it current as
files change, and serves it to your agents over MCP or a plain CLI.

- **One call instead of a search-and-read loop.** Ask for a symbol and get its source, its callers and what a change would
  break, already resolved by the graph.
- **One signed binary.** Nothing to resolve from a package registry at install or startup. Linux and Windows builds are
  statically linked, macOS builds are notarized, and every release is cosign-signed with SLSA 3 provenance, so you can verify
  the file before you run it ([verify](docs/installation.md#verifying-releases-supply-chain-security)).
- **No stale index.** A file watcher updates the graph on every save, and edits made through Gortex show up in the next read.
  Every answer says how fresh it is, so an agent can wait for the index instead of trusting an old one.
- **All your repos, one graph.** HTTP routes, gRPC, GraphQL, message topics, WebSocket events, env vars, OpenAPI and Temporal
  workflows are matched across repositories, so "who calls this endpoint?" crosses service boundaries.
- **All your agents, one daemon.** One background process serves every agent session and every git worktree on the machine,
  each with its own view. Eight agents in parallel share one index, not eight.
- **Read, edit, verify, review.** Agents edit by symbol, preview what a change would break before writing it, find the tests to
  run, and review a pull request against the graph.
- **Answers you can check.** Every edge records how it was resolved (tree-sitter, Gortex's own resolvers, or a language server
  or SCIP index), so you know which links are compiler-exact.

## Get started

```bash
# 1. Install (macOS / Linux). Windows PowerShell: irm https://get.gortex.dev/install.ps1 | iex
curl -fsSL https://get.gortex.dev | sh

# 2. Once per machine: wire up every detected agent, start the daemon, track this directory
gortex install --start --track

# 3. Once per repository: index it and write the agent configuration
cd ~/projects/myapp && gortex init
```

<!-- TODO: show the real output of steps 2 and 3 under each command. -->

Open your agent in the repository and ask something real, such as *"What calls `Charge`, across all services, and which tests
cover it?"*. The agent answers from the graph without reading whole files.

The installer checks the SHA-256 sum and the cosign signature. Homebrew, `.deb` / `.rpm` / `.apk`, Scoop, the Claude Code plugin
and source builds are covered in [installation](docs/installation.md). `gortex doctor` checks the setup, `gortex upgrade`
updates in place, and `gortex uninstall` removes Gortex from a repository.

**Works with 21 coding agents out of the box:** Claude Code, Codex CLI, Cursor, VS Code / Copilot, Copilot CLI, Gemini CLI,
Antigravity, Kiro, Windsurf, Zed, Cline, Continue, Kilo Code, OpenCode, Aider, Hermes, Kimi, Muse, OpenClaw, Pi and Oh My Pi.
One `gortex install` configures every one it finds ([agents](docs/agents.md)).

## What your agent can do

| Ask your agent | What Gortex gives it |
| --- | --- |
| "How does a payment request reach the database?" | `explore` / `smart_context`: ranked source and call paths in one call |
| "What calls this, in every repo?" | `find_usages`, `get_callers`, `get_call_chain` |
| "What breaks if I change this signature?" | `verify_change`: broken callers and interface implementors, across repos |
| "Rename it everywhere" | `rename_symbol`, `batch_edit`: atomic edits checked against the graph |
| "What would this edit change?" | `preview_edit`: graph diff and affected tests, disk untouched |
| "Which tests should I run?" | `get_test_targets` |
| "Who consumes this endpoint or topic?" | `contracts` |
| "Review this pull request" | `review` / `gortex review`: line-anchored findings and a verdict |
| "What did we decide about this module?" | `surface_memories`: notes and decisions linked to symbols, kept across sessions |

**MCP or shell, same answers.** Agents that prefer the command line call `gortex call <tool>` or verbs such as
`gortex edit verify` and `gortex trace`; they reach the same handlers as the MCP server ([CLI](docs/cli.md)).

**A short tool list in the prompt.** Gortex has 183 tools, but an agent's prompt carries only the 35 it uses every day; the rest
load on demand through `tools_search`. Leaner presets exist for tight context budgets: `agent` (20 tools, about 30 KB of schema)
and `localization` (14 tools, about 22 KB) ([MCP](docs/mcp.md)).

## Benchmarks

Every number below comes from a benchmark in this repository, with the command to rerun it on your own code in
[BENCHMARK.md](BENCHMARK.md).

**Search quality** (156 hand-labelled queries): the right symbol is in the top 5 for 96.8% of exact-name queries; across all
queries, top-5 recall is 55.1%.

**Output format:** the compact GCX1 response format uses 27.4% fewer tokens than the same data as JSON, with 20 of 20 fixtures
round-tripping exactly ([wire format](docs/wire-format.md)).

**Many agents at once:** with 8 to 64 agents calling one daemon concurrently, no call was refused (October 2026 load test). In
the v0.64.14 release check, 8 agents edited one Go repository for 60 seconds: every applied edit was visible to readers and none
was lost.

<!-- TODO before publishing: run the end-to-end agent A/B in docs/04-evaluation (same task, with and without Gortex: tool calls,
     time, tokens, cost, answer quality, median of several runs, losses reported) and lead this section with it. -->

## Scale

<!-- TODO: re-measure on the current SQLite store before publishing. The figures below are from April 2026 (in-memory backend). -->

| Repository | Files | Nodes | Edges | Index time |
| --- | ---: | ---: | ---: | ---: |
| [torvalds/linux](https://github.com/torvalds/linux) | 70,333 | 1,690,174 | 6,239,570 | ~3 min |
| [microsoft/vscode](https://github.com/microsoft/vscode) | 10,762 | 204,501 | 808,902 | ~1 min |

## One graph across repositories

Gortex detects API contracts in every tracked repository and matches each provider to its consumers, so an agent can follow a
call from a frontend `fetch` to the handler in another service, or find a topic nobody subscribes to.

| Contract | Provider | Consumer |
| --- | --- | --- |
| HTTP routes (gin, Express, FastAPI, Spring, …) | Route handler | `fetch`, `http.Get`, HTTP clients |
| gRPC | Proto service RPC | Client stub calls |
| GraphQL | Schema type or field | Query and mutation strings |
| Message topics (Kafka, RabbitMQ, NATS, Redis) | Publish calls | Subscribe calls |
| WebSocket | `emit()` | `on()` |
| Environment variables | `.env`, `Setenv` | `Getenv`, `process.env` |
| OpenAPI | Spec paths | Linked to HTTP routes |
| Temporal | Activity or workflow function | `ExecuteActivity`, `ExecuteChildWorkflow` |

Contracts get canonical IDs such as `http::GET::/api/users/{id}`, so orphans and mismatches show up ([contracts](docs/contracts.md),
[multi-repo](docs/multi-repo.md)).

## Built for parallel agents

- **One daemon, many sessions.** Every agent window talks to the same process and the same on-disk SQLite graph; each session
  keeps its own scope and active project.
- **Worktrees just work.** A linked git worktree is found automatically and served as a view over its primary checkout, so an
  agent in each worktree sees its own branch ([worktrees](docs/worktrees.md)).
- **Unsaved buffers count.** Editors can push unsaved files as an overlay; every tool reads through it without touching the shared
  graph.
- **Memory that outlives the session.** Decisions, gotchas and invariants are stored against the symbols they concern and surface
  when the next agent touches that code.
- **Share one graph over HTTP.** `gortex daemon start --http-addr` serves the MCP Streamable HTTP endpoint and a versioned `/v1` REST API,
  with token auth ([server](docs/server.md)).

## Languages

275+ languages and file formats, in three tiers: dedicated tree-sitter extractors, regex extractors, and signature-level parsing
for the long tail, plus Jupyter and Databricks notebooks. Compiler-grade resolution comes from 20 language-server integrations
covering Go, TypeScript / JavaScript, Python, Rust, C / C++ / Objective-C, Java, Kotlin, C#, Ruby, PHP, Lua, Swift, Haskell,
Elixir, OCaml, Zig and MQL, and from imported SCIP indexes ([languages](docs/languages.md), [LSP](docs/lsp.md)).

## Local, private, verifiable

- **Runs on your machine.** No network calls and no model downloads by default. The optional LLM features work with 14 providers,
  local llama.cpp and Ollama included ([LLM](docs/llm.md)).
- **Telemetry is off by default.** If you opt in, it sends anonymous tool and command counts only, and honours `DO_NOT_TRACK`
  ([telemetry](docs/telemetry.md)).
- **Verifiable releases.** Sigstore-signed binaries with SLSA level 3 provenance ([verify a release](docs/installation.md#verifying-releases-supply-chain-security)).
- **Apache-2.0**, for individuals and companies alike.

## Documentation

| Topic | Reference |
| --- | --- |
| First 15 minutes | [onboarding.md](docs/onboarding.md) |
| Installation and release verification | [installation.md](docs/installation.md) |
| Every feature | [features.md](docs/features.md) |
| CLI | [cli.md](docs/cli.md) |
| MCP tools, resources, prompts, presets | [mcp.md](docs/mcp.md) |
| Agent integrations | [agents.md](docs/agents.md) |
| Multi-repo workspaces and contracts | [multi-repo.md](docs/multi-repo.md), [contracts.md](docs/contracts.md) |
| Worktrees | [worktrees.md](docs/worktrees.md) |
| Configuration (`.gortex.yaml`) | [configuration.md](docs/configuration.md) |
| HTTP server and web UI | [server.md](docs/server.md) |
| Languages and LSP | [languages.md](docs/languages.md), [lsp.md](docs/lsp.md) |
| Semantic search | [semantic-search.md](docs/semantic-search.md) |
| Token savings dashboard | [savings.md](docs/savings.md) |
| Architecture and graph schema | [architecture.md](docs/architecture.md) |
| Benchmarks and evaluation method | [BENCHMARK.md](BENCHMARK.md), [04-evaluation](docs/04-evaluation/) |

## Community

136 contributors and 133 releases since April 2026. Questions, ideas and design discussions happen on
[Discord](https://discord.gg/39MFHu3J5d); see [CONTRIBUTING.md](CONTRIBUTING.md) to add a language, a contract type or a feature.

## Build from source

```bash
make build   # requires Go 1.26+ and CGO (tree-sitter)
make test
make lint
```

## Support Gortex

If Gortex saves you or your team time, please consider sponsoring its development.
Sponsorship helps the Gortex team maintain language support, review contributions,
and cover the infrastructure behind our benchmarks, automated testing, and releases.

[♥ Sponsor Gortex on GitHub](https://github.com/sponsors/zzet?metadata_campaign=gortex_readme)

[![Gortex sponsors](https://zzet-sponsor-credits.devtuckso.workers.dev/readme.svg)](https://zzet-sponsor-credits.devtuckso.workers.dev/readme)

## License

Apache License 2.0. See [LICENSE.md](LICENSE.md). Copyright 2024-2026 Andrey Kumanyaev <me@zzet.org>.

> **Gortex has no cryptocurrency token or coin.** Any claim of an official Gortex token, sale or airdrop is false. Check
> announcements against this repository.

