# Architecture & graph schema

## Component diagram

```
gortex binary
  CLI (cobra)    ──> MultiIndexer ──> Graph store (SQLite, shared, per-repo indexed)
  MCP (stdio)    ──────────────────> Query Engine (repo/project/ref scoping)
  HTTP /v1/*     ──────────────────> same tools + /v1/graph + /v1/events (SSE)
  Daemon (unix)  ──────────────────> shared graph for every MCP client, session isolation
  MCP Prompts    ──────────────────> (pre_commit, orientation, safe_to_change)
  MCP Resources  ──────────────────> (16 read-only URIs — bootstrap state + analyzer rollups)
                   MultiWatcher <── filesystem events (fsnotify, per-repo)
                   CrossRepoResolver ──> cross-repo edge creation (type-aware)
                   Persistence ──> the same SQLite store, written as it indexes
```

## Data flow

1. On startup, opens the existing on-disk graph store if there is one and reconciles it against the filesystem; otherwise performs full indexing.
2. MultiIndexer walks each repo directory concurrently, dispatches files to language-specific extractors (tree-sitter).
3. Extractors produce nodes (files, functions, types, etc.) and edges (calls, imports, defines, etc.) with type environment metadata.
4. In multi-repo mode, nodes get `RepoPrefix` and IDs become `<repo_prefix>/<path>::<Symbol>`.
5. Resolver links cross-file references with type-aware method matching; CrossRepoResolver links cross-repo references with same-repo preference.
6. Query Engine answers traversal queries with optional repo/project/ref scoping.
7. MultiWatcher detects changes per-repo and surgically patches the graph (debounced per-file), then re-resolves cross-repo edges.
8. Every mutation lands in the store as it happens, so a shutdown has nothing left to flush and the next start reuses what is already there.

## Graph schema

**Node kinds:**

- Code structure: `file`, `package`, `function`, `method`, `type`, `interface`, `field`, `variable`, `constant`, `import`, `contract`, `param`, `closure`, `enum_member`, `generic_param`
- Coverage extensions: `module`, `table`, `column`, `config_key`, `flag`, `event`, `migration`, `fixture`, `todo`, `team`, `license`, `release`
- Infrastructure: `resource` (K8s manifest), `kustomization` (Kustomize overlay), `image` (Dockerfile FROM / K8s `container.image`)

**Edge kinds:**

- Calls / structure: `calls`, `imports`, `re_exports`, `defines`, `implements`, `extends`, `overrides`, `references`, `member_of`, `instantiates`, `provides`, `consumes`, `composes`, `aliases`, `typed_as`, `returns`, `captures`, `param_of` — `re_exports` is barrel-file forwarding (`export {x} from "mod"`, `export * from "mod"`, `export * as ns`), kept distinct from `imports` so a dependency walk separates forwarding hops from consumption
- Concurrency / mutation: `spawns`, `sends`, `recvs`, `reads`, `writes`, `reads_config`, `writes_config`
- Dataflow (CPG-lite): `value_flow`, `arg_of`, `returns_to`
- Metadata: `annotated`, `emits`, `throws`, `queries`, `reads_col`, `writes_col`, `toggles_flag`, `depends_on_module`, `matches`, `generated_by`, `tests`, `covered_by`, `owns`, `authored`, `licensed_as`
- Framework / infrastructure: `handles_route`, `models_table`, `renders_child`, `configures`, `mounts`, `exposes`, `depends_on`, `uses_env`
- Similarity: `similar_to` (MinHash + LSH near-duplicate clones; `Meta["similarity"]` carries the estimated Jaccard score), `semantically_related` (graph-diffusion smoothing — transitively blends clone-similarity scores so indirectly-related symbols connect)
- Workspace: `workspace_member` — links a package-manager workspace root (npm / pnpm / Cargo) to each of its members
- Cross-repo: `cross_repo_calls` / `cross_repo_implements` / `cross_repo_extends` — materialised whenever a `calls` / `implements` / `extends` edge's endpoints live in different repos

**Multi-repo fields:** Every node the daemon indexes carries a `repo_prefix`, and node IDs are always `<repo_prefix>/<path>::<Symbol>` — a workspace tracking one repo uses the same shape as one tracking twenty. Edges carry `cross_repo` (true when connecting nodes in different repos). An empty `repo_prefix` means one of two things: a synthetic global external (`dep::`, `external::`, non-Go `module::`) that no repository owns, or a graph built by the standalone `Indexer` (`gortex init`, the eval harnesses, `pkg/gortex`), which sets no prefix.

**Edge.Alias:** per-binding `imports` (`import { x as alias }`) and `re_exports` (`export { x as alias } from`) carry the renamed local / exported identifier on `Edge.Alias`; `To` still targets the upstream original name, so `Alias` is the only place the rename is recorded.

**Test taxonomy:** functions and methods in test files carry `Meta["is_test"]` + `Meta["test_role"]` (`test` / `benchmark` / `fuzz` / `example`) + `Meta["test_runner"]`. The runner identifier is one of `gotest` / `pytest` / `unittest` / `rspec` / `minitest` / `test-unit` / `jest` / `vitest` / `mocha` / `bun-test` / `node-test` / `playwright` / `cypress`, resolved from parser-stamped imports (JS / TS) with a Mocha-TDD `suite()` byte fallback and language-default fill-in (Go is always `gotest`, Python defaults to `pytest`, Ruby uses the `_spec.rb` / `_test.rb` suffix). The owning `KindFile` also gets the same `test_runner` stamp so file-level queries can group tests by runner without walking functions.

## Graph persistence

The SQLite store is the graph: the daemon writes into it as it indexes and queries it in place, and restores it on startup with incremental re-indexing of only changed files. There is no separate serialisation step and no other persistence format to choose. The explicitly enabled daemonless path (`mcp.allow_embedded: true` plus `gortex mcp --index`) uses a private temporary store that is deleted on shutdown, so it re-indexes the tree on every launch.

A cold index does pass through memory first: the indexer parses a repository into an in-memory staging graph and then bulk-drains it into the store, which is several times faster than writing every node and edge through as it is parsed. That staging buffer is an implementation detail of indexing — it holds one repository for the length of one index pass, is never queried by tools, and never outlives the process.

**Warm restarts are incremental.** On restart, each tracked repo is reconciled against disk independently and routed down one of three paths: `incremental` (no on-disk changes — the repo is not re-parsed, re-resolved, or re-enriched at all), `scoped` (only the changed/deleted files are re-parsed and cross-file resolution re-runs against just that delta), or `full_retrack` (a whole-repo evict-and-re-parse, reserved for when the change census can't be taken, churn exceeds ~40% of the repo, or the operator forces it — see `GORTEX_WARMUP_FULL_RETRACK` / `GORTEX_WARMUP_FULL_RESOLVE` in [multi-repo.md](multi-repo.md#daemon-tuning-optional)). Semantic-enrichment completion is persisted per `(repo, provider, commit)` in the graph store, so a repo whose marker still matches HEAD on a clean tree skips re-running its LSP hover pass on the next restart too. Each repo's reconcile logs its route (`route=incremental|scoped|full_retrack`) and an honest `full_retrack` flag; the daemon closes out warmup with a single `daemon: warmup summary` line recapping parse/resolve/enrichment timings for the whole restart.

**Interrupted work is recorded, not inferred.** The change census compares file mtimes, and a kill can leave every mtime current while a repository is half re-indexed or still owes passes. So the store keeps a durable record of work outstanding, written before the work starts and removed when it finishes. A whole-repository re-index records its start before its first destructive write, and removes the record in the same transaction that writes the repository's freshness row. A startup records the passes it defers until every repository is loaded (resolve, the contract pass, semantic enrichment), and each pass clears its own entry. A startup also records the workspace-wide passes it owes. The next start reads these records before the census:

| Found at start | Route |
|---|---|
| an interrupted re-index of a repository the store had published | `full_retrack`, logged with `reason=retrack_marker` |
| an interrupted first index | the census route, never the clean no-op, then the first index's own completion |
| mtimes but no freshness row | `full_retrack`, `reason=missing_index_state` |
| a deferred contract pass (its registry existed only in memory) | `full_retrack`, `reason=deferred_contracts` |
| other deferred passes | no re-parse: the passes run again for that repository |
| unfinished workspace passes | the repositories they named join the startup's changed set |

With the asynchronous contract core (the default), a repository's deferred contract pass is the module census, which reads no enrichment output. A startup runs it right after the go.mod contracts, before semantic enrichment, so a kill during enrichment does not cost a re-parse; the contract attachment itself resumes from the core's own journal. A graceful stop also drops that record: the stop always withdraws the root-manifest read receipts the census would have certified, so the next start refreshes those manifests instead of re-parsing. With the contract core off (`GORTEX_ASYNC_CONTRACTS=0`), the contract pass needs enrichment's output and runs after it.

Each record allows three automatic recovery attempts, and a recovery's own publish keeps the count. An attempt stopped by a graceful shutdown, or refused by a transient write refusal that the startup retries, does not count. An explicit `index_repository` starts the count over. After three, the daemon logs `automatic recovery stopped` and leaves the record in place for status; the repository is served as the store holds it, so queries may be incomplete until `index_repository` runs. `gortex daemon status`, `gortex repos` and `index_health` (`work_outstanding`) list the records that are still outstanding for every configured repository, loaded or not. Records are kept per repository prefix; an index without one (the standalone CLI, an old single-repository store) keeps none. A re-stamp (the full re-index that follows a repository's workspace or project change) keeps a record of its own, kind `restamp_pending`: phase `running` while it is queued, running or between retries, `failed` once its retries ran out (a daemon reload or restart starts it again). It is removed when the re-stamp succeeds, or when a later start finds the stored names already match; `gortex repos` shows it as `restamping` or `restamp failed`.

**XDG base directories.** Gortex honors the XDG Base Directory spec — `XDG_CONFIG_HOME` for configuration, `XDG_DATA_HOME` for durable data (the graph store, memories, notes, feedback), and `XDG_CACHE_HOME` for disposable state (daemon socket / pid / log, token cache, savings ledger). When set to an absolute path, the variable wins on every platform (Linux / macOS / Windows alike). When unset, every path resolves to its prior default — so upgrading never orphans an existing install's config, memories, or cache. `--cache-dir` relocates the side stores (notes, feedback, server id) explicitly; the graph store follows `XDG_DATA_HOME`.

## Scale — battle-tested on large repos

Measured on an Apple Silicon laptop with the default CGO build:

| Repository | Files | Nodes | Edges | Index time | Throughput | Peak heap |
| ---------- | ----: | ----: | ----: | ---------: | ---------: | --------: |
| [torvalds/linux](https://github.com/torvalds/linux) | 70,333 | 1,690,174 | 6,239,570 | ~3 min | 300 files/s | 5.07 GB |
| [microsoft/vscode](https://github.com/microsoft/vscode) | 10,762 | 204,501 | 808,902 | ~1 min | 143 files/s | 580 MB |
| zzet/gortex (self) | 430 | 5,583 | 53,830 | 3.4s | 127 files/s | 52 MB |

Parsing dominates wall time (65–80%); reference resolution and search-index build scale sub-linearly. The indexing and parsing pipeline runs entirely in-process — no external services, no database, no network. Optional features that *do* reach the network (LLM providers, first-run model downloads, PR-review forge calls, the remote-daemon roster) are off by default; anonymous usage telemetry is likewise off by default and transmits nothing unless an endpoint is configured (see [telemetry.md](telemetry.md)).
