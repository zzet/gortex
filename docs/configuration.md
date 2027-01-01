# `.gortex.yaml` Reference

Gortex reads configuration from two places:

- **`.gortex.yaml`** — read in two roles, and the role a key is read in decides whether a tracked repository's own file can set it (see [Where each key is read](#where-each-key-is-read)):
  - the **daemon's own config**: the file passed with `--config` (any path is accepted), else the platform file `~/.gortex/.gortex.yaml` (`<XDG_CONFIG_HOME>/gortex/.gortex.yaml` when `XDG_CONFIG_HOME` is an absolute path) when one exists, with `./.gortex.yaml` from the working directory layered on top of it when present. Only a file named exactly `.gortex.yaml` is loaded from the working directory. In the platform config directory the daemon searches by name and takes the first of `.gortex.json`, `.gortex.toml`, `.gortex.yaml`, `.gortex.yml` or a bare `.gortex`, parsed as YAML; use `.gortex.yaml`;
  - a **tracked repository's config**: `.gortex.yaml` at that repository's root. Other names and extensions are not loaded.
- **`~/.gortex/config.yaml`** — the global user config (`<XDG_CONFIG_HOME>/gortex/config.yaml` when `XDG_CONFIG_HOME` is an absolute path). It holds the tracked-repository roster (`repos`, `projects`, `active_project`), a global `exclude`, user-level `llm`, `embedding` and `edit`, and operator-only policy such as `mcp.allow_embedded`, `mcp.tools`, `review.post.allow_public` and `lsp.build_trust`. See [multi-repo.md](multi-repo.md), [llm.md](llm.md) and [lsp.md](lsp.md).

A `.gortex.yaml` found in the working directory is treated as a repository config: the platform `.gortex.yaml` (if any) is layered underneath it and the gates in [Settings a repository file cannot change](#settings-a-repository-file-cannot-change) apply. An explicit `--config` file and the platform file are operator config.

Every file is parsed on top of the compiled-in defaults: omitting a key keeps its default.

---

## Where each key is read

**Read from each tracked repository's own `.gortex.yaml`:**

- [`exclude`](#exclude), [`include`](#include), [`respect_gitignore`](#respect_gitignore)
- [`guards`](#guards)
- [`workspace` / `project`](#workspace-project-projects-cross_workspace_deps)
- [`index`](#index), except `index.grammars`, `index.extractor_plugins` and `index.fallback_chunkers`, which are daemon-only (see below)
- [`watch`](#watch)
- [`review`](#review)
- [`contracts`](#contracts)
- `mcp.tools` (deny entries and narrowing only), [`mcp.smart_context`](#mcp)
- `semantic.skip_embed`, `semantic.skip_search`
- `search.index_prose`

**Read only from the daemon's own config:**

- [`architecture`](#architecture), [`events`](#events), [`artifacts`](#artifacts), [`rule_files`](#rule_files), [`queries`](#queries)
- [`edit`](#edit), [`scope`](#scope), [`search`](#search) (other keys)
- [`embedding`](#embedding), [`semantic`](#semantic) (other keys), [`llm`](#llm)
- [`mcp`](#mcp) (the `tools` policy and `redact_config_secrets`)
- [`federation`](#federation), [`views`](#views), [`contract_analysis`](#contract_analysis)
- `index.grammars`, `index.extractor_plugins`, `index.fallback_chunkers`: the daemon builds one shared parser registry at startup from its own config. A tracked repository's entries never register a language in the daemon; they reach only the parser worker processes used when `index.crash_isolation` is on.

A daemon-only key placed in a tracked repository's `.gortex.yaml` is accepted by the parser but is not used to configure the daemon. Daemon-level keys are read when the daemon starts and need `gortex daemon restart` to change. `guards` falls back to the daemon's rules for a repository that declares none.

---

## Settings a repository file cannot change

A `.gortex.yaml` may come from an untrusted clone, so Gortex discards execution-capable and operator-only settings from it unless the operator opts in. The table below describes the file the daemon (or `gortex mcp`) loads from its working directory: there a discarded key falls back to the operator's value (the platform config), or to the default when there is none.

A tracked repository's `.gortex.yaml` goes through the same filter, but most of these keys are never read from it at all (`llm`, `embedding.*`, `semantic.providers`, `semantic.additional_workspace_folders`, `rule_files` and the daemon-only `index.grammars` and `index.extractor_plugins` come from the daemon's config only). The opt-in variables therefore do not make a tracked repository's `llm:` block, for example, take effect; they only let the daemon use that block from a file in its working directory. For a tracked repository a discarded key always falls back to the compiled default. The last column shows which rows apply to tracked repositories.

| Setting | Behavior in a repository `.gortex.yaml` | Opt-in | Applies to tracked repositories |
| --- | --- | --- | --- |
| `index.extractor_plugins` | Ignored (runs commands) | `GORTEX_ALLOW_LOCAL_EXTRACTOR_PLUGINS=1` | No: daemon-only key |
| `index.transforms` | Ignored (runs commands) | `GORTEX_ALLOW_LOCAL_TRANSFORMS=1` | Yes |
| `index.grammars` | Ignored (loads native libraries) | `GORTEX_ALLOW_LOCAL_GRAMMARS=1` | No: daemon-only key |
| `semantic.providers` | Ignored (spawns subprocesses) | `GORTEX_ALLOW_LOCAL_SEMANTIC_PROVIDERS=1` | No: daemon-only key |
| `llm` (whole block) | Ignored (selects binaries / endpoints) | `GORTEX_ALLOW_LOCAL_PROVIDERS=1` | No: daemon-only key |
| `embedding.provider`, `embedding.api_url`, `embedding.api_model` | Ignored (redirects embedding traffic) | `GORTEX_ALLOW_LOCAL_PROVIDERS=1` | No: daemon-only key |
| `mcp.tools` | May only add `deny` entries or narrow the surface (a `readonly`, `edit`, `nav` or `localization` preset, or `mode: hide`); anything that widens it is ignored | Operator config, `GORTEX_TOOLS` or `--tools` | Yes |
| `mcp.redact_config_secrets` | Ignored | Operator config only | No: daemon-only key |
| `review.post.allow_public` | Ignored | Operator config only | Yes |
| `semantic.enabled` | May turn enrichment off, not on | Operator config only | Filtered, but the key is read from the daemon's config only |
| `rule_files`, `semantic.additional_workspace_folders` | Entries outside the repository root (absolute paths elsewhere, `..` escapes, `~`) are dropped | Operator config only | No: daemon-only keys |
| `cross_workspace_deps` | Ignored with a warning | `repos[].cross_workspace_deps` in `~/.gortex/config.yaml` (`gortex workspace deps add`) | Yes |

---

## Applying changes

`gortex daemon reload` re-reads `~/.gortex/config.yaml` and every tracked repository's `.gortex.yaml`, pushes the refreshed `exclude` / `include` lists into each repository's live indexer, and re-evaluates workspace/project slugs. It also adds and removes tracked repositories to match `repos` in `~/.gortex/config.yaml`. Guard rules are read from the reloaded config on the next `check_guards` call, and the per-repository `review`, `contracts`, `mcp.tools` and `mcp.smart_context` settings take effect on the next tool call, because they are read through the config manager on every call. Other repository keys (`index.*`, `watch.*`) are not pushed into running indexers or watchers; run `gortex daemon restart` to apply them.

`gortex config exclude add` / `remove` trigger a reload automatically after writing the file.

---

## Validation and warnings

- **Unknown keys** at any nesting depth are ignored. A warning is logged for a tracked repository's file, by `gortex init` and by `gortex config exclude list` (for example `index.ignore` instead of `exclude`). The daemon's own config file (`--config`, platform or working directory) gets no unknown-key check.
- **Malformed YAML or a type error** in a tracked repository's file: the daemon logs a warning and keeps that repository's last good parse. A negative `index.declared_context_max` is treated the same way.
- **Invalid slugs:** `workspace` and `project` must be 1–64 characters of Unicode letters, digits, ASCII space, `.`, `_` or `-`, with no leading or trailing space and not `.` or `..`; control, format and bidi characters, `/`, `:` and backticks are rejected. An invalid slug is ignored with a warning and the default applies.
- **Errors when loading the daemon's own config:** setting both `project` and `projects`, an `edit.ack` other than `local` or `full`, a negative `index.declared_context_max`, a `cross_workspace_deps` entry without `workspace` or `modules`, a non-empty `cross_workspace_deps[].mode` other than `read-only` (an empty `mode` means `read-only`), or a `semantic.providers[].connect` block without a non-empty `address` and a `network` of `tcp`, `tcp4`, `tcp6` or `unix`.
- **Semantic keys in a repository file:** `semantic.enabled`, `semantic.eager_lsp` and `semantic.providers` log a warning that they belong in the daemon's config.

---

## `guards`

Co-change and boundary rules, evaluated by `check_guards` and by the `change_contract` pipeline. Each changed symbol is checked against the rules of its own repository.

`kind: co-change` reports a violation when the change set contains a symbol whose file path starts with `source` but none whose path starts with `target`. `kind: boundary` reports a violation when a changed symbol whose path starts with `source` has an outgoing `calls` or `references` edge to a symbol whose path starts with `target`. `source` and `target` are plain string prefixes (not segment-aware: `internal/mcp` also matches `internal/mcpx`) compared with the symbol's graph file path; `except` globs are matched against that same path. Under the daemon that path always begins with the repository prefix, even when only one repository is tracked, so `source`, `target` and event globs must include it (for example `myrepo/internal/ui/`); `except: "**/*_test.go"` works either way. `architecture` globs are different: they are repository-relative.

Severity maps to the `change_contract` verdict: `error` → refuse, `warn` → warn, `info` → annotate.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `guards.rules[].name` | `string` | `""` | Rule identifier shown on violations. |
| `guards.rules[].kind` | `string` | `""` | `co-change` or `boundary`. Rules with any other kind are never evaluated. |
| `guards.rules[].source` | `string` | `""` | Path prefix for source symbols. |
| `guards.rules[].target` | `string` | `""` | Path prefix for target symbols. |
| `guards.rules[].message` | `string` | generated | Replaces the generated explanation. |
| `guards.rules[].severity` | `string` | `warn` | `error`, `warn` or `info`. |
| `guards.rules[].except` | `[]string` | `[]` | Path globs (`**` supported); a matching symbol is skipped. |

```yaml
guards:
  rules:
    - name: ui-no-direct-db
      kind: boundary
      source: myrepo/internal/ui/
      target: myrepo/internal/db/
      severity: error
      message: "UI code must go through internal/service/"
      except:
        - "**/*_test.go"
    - name: api-types-require-docs
      kind: co-change
      source: myrepo/internal/api/types/
      target: myrepo/docs/api/
```

Test a rule with `gortex edit guards --ids myrepo/internal/ui/panel.go::Render` (the CLI form of `check_guards`).

---

## `architecture`

Layered dependency rules evaluated with `guards` by `check_guards` and `change_contract`. Seed a starter block from detected communities with `analyze kind=suggest_boundaries`.

Only `calls` and `references` edges are checked. A symbol in no layer, and an edge to a symbol in no layer or within one layer, is unconstrained. A file matching several layers belongs to the first by layer name in sorted order. Globs are matched against the repository-relative path (`**` matches any number of segments).

For a cross-layer edge, an explicit `deny` of the target layer always wins; otherwise a non-empty `allow` requires the target to be listed (`*` permits any); with no `allow`, a `*` in `deny` rejects every cross-layer edge.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `architecture.layers.<name>.paths` | `[]string` | `[]` | Globs assigning files to the layer. When empty, the layer claims files with `<name>` as a full path segment. |
| `architecture.layers.<name>.allow` | `[]string` | `[]` | Layers this layer may depend on. |
| `architecture.layers.<name>.deny` | `[]string` | `[]` | Layers this layer must not depend on. |
| `architecture.severity` | `string` | `warn` | Severity of layer allow/deny violations. |
| `architecture.rules[].name` | `string` | derived | Rule label. |
| `architecture.rules[].layer` | `string` | `""` | Scope the rule to symbols in this layer. |
| `architecture.rules[].pattern` | `string` | `""` | Scope the rule to symbols whose file matches this glob (both must match when `layer` is also set). A rule with neither `layer` nor `pattern` matches nothing. |
| `architecture.rules[].max_fan_out` | `int` | `0` | Maximum distinct symbols a scoped symbol may call or reference (`0` disables). |
| `architecture.rules[].deny_callers_outside` | `[]string` | `[]` | Callers of a scoped symbol must match one of these globs; callers inside the scoped set are always allowed. |
| `architecture.rules[].message` | `string` | `""` | Prefixed to the generated violation text. |
| `architecture.rules[].severity` | `string` | `warn` | `error`, `warn` or `info`. |
| `architecture.rules[].except` | `[]string` | `[]` | Path globs exempt from the rule. |

```yaml
architecture:
  severity: error
  layers:
    domain:
      paths: ["internal/domain/**"]
      deny: ["*"]
    service:
      paths: ["internal/service/**"]
      allow: ["domain"]
    http:
      paths: ["internal/http/**"]
      allow: ["service", "domain"]
  rules:
    - name: keep-handlers-thin
      layer: http
      max_fan_out: 12
    - name: internal-db-callers
      pattern: "internal/db/**"
      deny_callers_outside: ["internal/service/**"]
      severity: error
```

---

## `events`

Event-boundary rules over the pub/sub graph (`emits`, `produces_topic`, `listens_on`, `consumes_topic` edges), evaluated for changed symbols as a `change_contract` rule family. Path globs are matched against the symbol's graph file path, which begins with the repository prefix under the daemon (for example `myrepo/services/billing/**`).

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `events.rules[].name` | `string` | `event:<topic>` | Rule label. |
| `events.rules[].topic` | `string` | `""` | Glob on the topic name; empty matches any topic. |
| `events.rules[].producer` | `string` | `""` | Path glob that may produce matching topics. |
| `events.rules[].consumer` | `string` | `""` | Path glob that may consume matching topics. |
| `events.rules[].require_consumer` | `bool` | `false` | A produced matching topic must have at least one consumer. |
| `events.rules[].forbid` | `[]string` | `[]` | Path globs forbidden from producing or consuming matching topics. |
| `events.rules[].severity` | `string` | `warn` | `error`, `warn` or `info`. |
| `events.rules[].message` | `string` | generated | Replaces the generated violation text. |

```yaml
events:
  rules:
    - name: billing-events-owner
      topic: "billing.*"
      producer: "myrepo/services/billing/**"
      require_consumer: true
      forbid: ["myrepo/services/frontend/**"]
      severity: error
```

---

## `exclude`

Gitignore-style ignore patterns applied to indexing and watching. Effective excludes are layered in this order; later layers can re-include with `!pattern`:

1. Built-in baseline (`node_modules`, `.git`, build outputs, …)
2. The `.gitignore` chain from the enclosing git root down to the tracked root (unless `respect_gitignore: false`)
3. Global `exclude` in `~/.gortex/config.yaml`
4. The matching repository entry's `exclude` in `~/.gortex/config.yaml`
5. Top-level `exclude` in the repository's `.gortex.yaml`
6. Legacy `index.exclude` / `watch.exclude`, used only when top-level `exclude` is empty

Per-directory `.gortexignore`, `.ignore` and `.rgignore` files also apply. See [multi-repo.md](multi-repo.md) for negation and parent-folder rules.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `exclude` | `[]string` | `[]` | Patterns added after the outer layers. |

```yaml
exclude:
  - "dist/**"
  - "**/*.generated.go"
```

---

## `include`

Force-includes paths over the built-in, `.gitignore`, global and repository exclude layers. A leading or inner `/` anchors a pattern at the repository root; otherwise it matches at any depth. Anchored literal paths (for example `vendor/acme/lib/`) keep their ancestor directories open; wildcards and unanchored literals reopen a target only when its parents are open. Per-directory ignore files, git metadata, non-MCP agent state and escaping symlinks stay excluded. Details: [multi-repo.md](multi-repo.md).

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `include` | `[]string` | `[]` | Force-include patterns. |

```yaml
include:
  - "vendor/acme/lib/"
```

---

## `respect_gitignore`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `respect_gitignore` | `bool` | `true` | Fold the repository's `.gitignore` chain into the effective excludes. Set `false` to index gitignored generated or vendored code. |

---

## `workspace`, `project`, `projects`, `cross_workspace_deps`

Workspace and project identity. See [multi-repo.md](multi-repo.md) for precedence and claim rules.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `workspace` | `string` | repository prefix | Workspace slug. Overridden by `repos[].workspace` in `~/.gortex/config.yaml`; a repository-local claim is honoured only while no other tracked repository uses the name. |
| `project` | `string` | repository prefix | Project slug within the workspace. Mutually exclusive with `projects`. |
| `projects[].name`, `projects[].paths` | `string`, `[]string` | — | Monorepo project/glob list. Accepted and validated (mutually exclusive with `project`), but the indexer currently stamps one project per repository; per-file assignment from these globs is not applied. |
| `cross_workspace_deps` | `[]object` | `[]` | Ignored in a repository's own file. Declare on the repository's entry in `~/.gortex/config.yaml` (`gortex workspace deps add`): `workspace`, `modules`, `mode` (`read-only`, the only accepted value). |

```yaml
workspace: acme-platform
project: api
```

---

## `artifacts`

Non-code knowledge files (schemas, API specs, infra configs, ADRs) indexed as `artifact` nodes and queried with `search_artifacts` / `get_artifact`. The manifest is read from the daemon's config, applied to every tracked repository root, and materialized once per daemon lifetime.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `artifacts[].path` | `string` | — | Repo-relative file path or glob (`**` supported). |
| `artifacts[].kind` | `string` | detected | `schema`, `api`, `infra` or `doc`. When empty, detected from the file name and extension, falling back to `doc`. |
| `artifacts[].name` | `string` | file basename | Display name. |

```yaml
artifacts:
  - path: "docs/adr/*.md"
    kind: doc
  - path: "api/openapi.yaml"
    kind: api
    name: public-api
```

---

## `rule_files`

TOML files of user-defined tree-sitter domain-extractor rules, surfaced through `analyze kind=domain`. Loaded once at daemon start from the daemon's config; each entry is globbed (a pattern matching nothing is tried as a literal path) relative to the daemon's working directory.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `rule_files` | `[]string` | `[]` | Paths or globs of TOML rule files. |

```yaml
rule_files:
  - ".gortex/rules/*.toml"
```

---

## `queries`

Named bundles of structural detectors, run with `analyze kind=named name=<name>`. A detector joins a bundle if it carries any listed tag or its exact name is listed.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `queries[].name` | `string` | — | Bundle name passed to `analyze kind=named`. |
| `queries[].description` | `string` | `""` | Summary. |
| `queries[].tags` | `[]string` | `[]` | Select detectors carrying any of these tags (for example `injection`, `secrets`, `crypto`). |
| `queries[].detectors` | `[]string` | `[]` | Select detectors by exact name, including rules from `rule_files`. |
| `queries[].severity` | `string` | `""` | Minimum severity: `info`, `warning` or `error`; detectors below it are dropped. |

```yaml
queries:
  - name: security-audit
    description: "Injection and secret checks"
    tags: [injection, secrets]
    severity: warning
```

---

## `edit`

Reply policy of the source-editing tools. Daemon config (or `~/.gortex/config.yaml`); not a tool argument.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `edit.ack` | `string` | `local` | `local` replies once the edit is on disk, the edited file's own projection is exact and the watcher has admitted the change; cross-file relations catch up in the background. `full` waits for the whole admitted patch. |

```yaml
edit:
  ack: full
```

---

## `index`

### Core options

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `index.exclude` | `[]string` | `[]` | **Deprecated**; use top-level [`exclude`](#exclude). Merged only when top-level `exclude` is empty. |
| `index.workers` | `int` | `runtime.NumCPU()` | Concurrent parse workers. `GORTEX_INDEX_WORKERS` (a positive integer) replaces the default; the file value wins over it. |
| `index.max_file_size` | `int64` | `0` (no cap) | Skip files larger than this many bytes. |
| `index.max_parse_bytes_in_flight` | `int64` | `536870912` (512 MiB) | Cap on raw source bytes admitted into concurrent extraction (`0` disables). |
| `index.max_extract_millis` | `int` | `0` (no cap) | Per-file extraction timeout in milliseconds; a timed-out file gets a skip node. |
| `index.index_minified` | `bool` | `false` | Index minified/bundled artifacts instead of skipping them. |
| `index.index_generated_parsers` | `bool` | `false` | Fully parse generated tree-sitter `parser.c` tables instead of the compact projection. |
| `index.crash_isolation` | `bool` | `false` | Run tree-sitter extraction in worker subprocesses so a grammar crash or hang quarantines only the bad file. Env: `GORTEX_PARSER_ISOLATION` (`1`/`true`). |
| `index.merkle` | `bool` | `false` | Detect incremental changes with a BLAKE3 Merkle tree instead of mtimes. Env: `GORTEX_MERKLE` (`1`/`true`). |
| `index.skip_untracked_assets` | `bool` | `false` | On a cold full-index walk in a git repository, skip document/data/image assets git does not track (untracked source is still indexed). |
| `index.synthesize_external_calls` | `bool` | `true` | Create identity nodes for calls into un-indexed third-party packages. Env: `GORTEX_SYNTH_EXTERNAL_CALLS` (`1`/`true`, else off). |
| `index.framework_synthesizers` | `[]string` | unset (all) | Allow-list of framework resolver names; an explicit `[]` disables the framework pipeline. |
| `index.synthesize_speculative_dispatch` | `bool` | `false` | Emit low-confidence `calls` edges for dynamic-dispatch blind spots, hidden from default queries. Env: `GORTEX_SYNTH_SPECULATIVE` (`1`/`true`). |
| `index.scoped_global_passes` | `bool` | `true` | On incremental reindex, scope `InferImplements` / `InferOverrides` to affected types. Env: `GORTEX_INDEX_SCOPED_GLOBAL_PASSES` (`1`/`true`, else off). |
| `index.affected_by_reresolve_max` | `int` | `0` (built-in `200`) | Cap on referencing files re-resolved after a save changes a file's signatures. |
| `index.declared_context_max` | `int` | `0` (built-in `1024`) | Cap on the read-only declared-context half of a sparse build's affected closure; clamped to `4096`; negative values are rejected. |
| `index.http_client_aliases` | `[]string` | `[]` | Wrapped HTTP client functions (for example `apiGet`, `client.request`) recognized as HTTP consumer contracts. See [contracts.md](contracts.md). |
| `index.cpp_ignore_macros` | `[]string` | `[]` | C/C++ macros read as if they expanded to nothing (one leading or trailing `*` allowed, for example `*_EXPORT`, `MYLIB_*`). See [languages.md](languages.md). |

### `index.dirty_chain`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `index.dirty_chain.semantic_typecheck_cache_mb` | `int` | `0` (provider default `256`) | Retained `go/types` type-check state across checkouts, in MiB (least recently used checkout dropped first). |
| `index.dirty_chain.resolver_evidence_scope` | `bool` | `true` | Skip re-attempting parked unresolved references whose candidate declarations an edit left unchanged. Env: `GORTEX_RESOLVER_EVIDENCE_SCOPE=on\|off`. |

### `index.content`

Bounds admission of document, image and data assets. Each byte cap is tri-state: `> 0` sets the limit, `0` uses the built-in default, `< 0` removes the cap.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `index.content.max_document_bytes` | `int64` | `10485760` (10 MiB) | Per-file cap for document assets (PDF, pptx, xlsx, plain text). |
| `index.content.index_data` | `bool` | `false` | Admit `.parquet`, `.npy`, `.npz`, `.lance`, `.arrow` and `.feather` files as metadata-only nodes. |
| `index.content.max_data_bytes` | `int64` | `67108864` (64 MiB) | Per-file cap for data assets when `index_data` is on. |
| `index.content.max_image_bytes` | `int64` | `33554432` (32 MiB) | Per-file cap for image assets (`.png`, `.jpg`, `.gif`, `.webp`, `.bmp`, `.tiff`, `.ico`, `.svg`). |

### `index.coverage`

Per-domain extractor toggles. Every domain accepts `enabled: true|false`.

| Domain | Default `enabled` |
| --- | --- |
| `function_shape`, `concurrency`, `constants`, `type_shape`, `codegen`, `todos`, `ownership`, `licenses`, `modules`, `fixtures`, `clones` | `true` |
| `configs`, `flags`, `observability`, `pubsub`, `sql`, `cross_language` | `false` |

Additional keys that are read:

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `index.coverage.todos.tags` | `[]string` | `[TODO, FIXME, HACK, XXX, NOTE]` | Marker tokens the TODO scanner recognizes. |
| `index.coverage.todos.max_text` | `int` | `200` | Maximum stored text length per marker. |
| `index.coverage.clones.threshold` | `float64` | `0.82` | Jaccard similarity at or above which two functions are recorded as clones; clamped to `(0, 1]`. |

### `index.event_bus`

Declares producer/consumer boundaries for a custom event bus or SSE flow so they pair into contracts. The `CODEGRAPH_EVENT_CONFIG` environment variable (a JSON list) overrides it.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `index.event_bus[].name` | `string` | — | Logical bus name pairing producers and consumers. |
| `index.event_bus[].type` | `string` | — | `producer` or `consumer`. |
| `index.event_bus[].callee` | `string` | `""` | Dotted call suffix (for example `bus.publish`). |
| `index.event_bus[].callee_pattern` | `string` | `""` | Substring match on the callee (for example `EventSource`). |
| `index.event_bus[].hook_pattern` | `string` | `""` | Alias for `callee_pattern`. |
| `index.event_bus[].decorator` | `string` | `""` | Decorator that marks a consumer function. |
| `index.event_bus[].interface` | `string` | `""` | Base class whose subclasses' methods are consumers. |
| `index.event_bus[].topic_arg` | `string` | `topic` | Argument carrying the topic: a positional index (`"0"`) or keyword name. |
| `index.event_bus[].guards` | `bool` | `false` | Extract the consumer's first `if`/`elif` dispatch chain onto the contract. |

### `index.fallback_chunkers`

Regex chunkers for languages without a tree-sitter grammar. Built-in extractors win on language or extension collisions. Daemon config only: a tracked repository's entries do not register a language.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `index.fallback_chunkers[].language` | `string` | — | Language name. |
| `index.fallback_chunkers[].extensions` | `[]string` | — | Extensions with a leading dot (for example `[".dsl"]`). |
| `index.fallback_chunkers[].patterns[]` | `object` | — | `kind` (a valid graph node kind), `regex` (Go syntax), `name_group` (`int`; `0` means capture group 1). |

### `index.transforms`, `index.grammars`, `index.extractor_plugins`

Execution-capable hooks. Only `index.transforms` is read per repository, and it is ignored in a repository `.gortex.yaml` unless opted in. `index.grammars` and `index.extractor_plugins` are daemon config only: the daemon registers them in its shared parser registry at startup, and a tracked repository's entries never register a language (see [Settings a repository file cannot change](#settings-a-repository-file-cannot-change)).

| Key | Fields |
| --- | --- |
| `index.transforms[]` | Pipe a file through a command before parsing: `name`, `extensions` (empty = every file), `command` (argv list), `as_language`, `timeout_millis`. |
| `index.grammars[]` | Load a compiled tree-sitter library: `language`, `library`, `symbol` (default `tree_sitter_<language>`), `extensions`. Not supported by the statically linked Linux release binary. |
| `index.extractor_plugins[]` | External post-parse extractor emitting JSON nodes/edges (content on stdin, `GORTEX_FILE_PATH` in the environment): `language`, `extensions`, `command`, `args`, `timeout_ms`. |

---

## `watch`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `watch.enabled` | `bool` | `false` | Opt in to the adaptive polling fallback that runs alongside the fsnotify watcher (re-checks git HEAD and tracked-file mtimes). |
| `watch.paths` | `[]string` | `["."]` | Paths watched by standalone `gortex mcp --watch`. |
| `watch.debounce_ms` | `int` | `150` | Per-file debounce window in milliseconds. |
| `watch.exclude` | `[]string` | `[]` | **Deprecated**; use top-level [`exclude`](#exclude). |
| `watch.storm_threshold` | `int` | `0` (built-in `50`) | Events within `storm_window_ms` that switch to a batched reconcile; `< 0` disables storm mode. |
| `watch.storm_window_ms` | `int` | `0` (built-in `500`) | Sliding window for counting events. |
| `watch.storm_quiet_period_ms` | `int` | `0` (built-in `500`) | Quiet time before a batched reconcile drains. |

---

## `scope`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `scope.intent_defaults` | `bool` | `true` | When a call names no scope, start locate-style tools at the session's repository and reach/analyze-style tools at the workspace. `GORTEX_SCOPE_INTENT_DEFAULTS` (`0`/`false`/`no`, `1`/`true`/`yes`) overrides it. |

---

## `search`

Tunes `search_symbols` / `winnow_symbols`. See [semantic-search.md](semantic-search.md). Only `index_prose` is read per repository.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `search.weights` | `map[string]float64` | built-in | Per-signal rerank weights; `0` disables a signal. Signals: `bm25`, `semantic`, `semantic_cosine`, `fan_in`, `hits`, `fan_out`, `churn`, `co_change`, `community`, `minhash`, `api_signature`, `type_signature`, `recency`, `feedback`, `file_coherence`, `path_penalty`, `definition_bias`, `source_bias`, `provenance`, `proximity`, `overload`. |
| `search.keyword_soup_rewrite` | `string` | `split` | Handling of boolean/OR-soup queries: `split` (BM25 OR-merge plus a `query_advice` nudge), `nudge` (nudge only) or `off`. |
| `search.rerank_embedder` | `bool` | unset | Controls the rerank semantic-cosine channel and on-demand download of `minishlab/potion-code-16M-v2` (~32 MB from Hugging Face; not bundled in the binary). Unset: uses the baked GloVe vectors (or an already-installed local `potion-code-16M-v2` model) with no network request unless using the `local` embeddings provider (`embedding.provider: local`), in which case `potion-code-16M-v2` downloads on first use (`static` and `api` providers do not trigger a download). `true`: opt into downloading and using `potion-code-16M-v2` regardless of `embedding.provider`. `false`: disable the rerank semantic-cosine channel completely (no potion load or download even when using the `local` embeddings provider; use on memory-constrained machines). See also `GORTEX_POTION=0` and `GORTEX_POTION_DOWNLOAD=0`. |
| `search.equivalence_classes` | `bool` | `true` | Deterministic synonym expansion from curated and repository-mined concept classes. |
| `search.equivalence_extra` | `map[string][]string` | `{}` | Extra synonym classes (label → member words); a label naming a curated word extends that class. |
| `search.index_prose` | `bool` | `true` | Feed Markdown prose-section (`doc`) nodes into BM25 search (`corpus: "docs"` / `"all"`). |
| `search.vocab_anchored_expansion` | `bool` | `false` | Default for the `vocab_anchored` argument of `search_symbols`. |
| `search.cosine_rerank` | `bool` | `true` | Refine the reranked order with exact cosine similarity when the vector channel is active. |

---

## `embedding`

The semantic-search vector channel. Provider guide: [semantic-search.md](semantic-search.md). In a `.gortex.yaml` in the daemon's working directory `provider`, `api_url` and `api_model` are gated (see [Settings a repository file cannot change](#settings-a-repository-file-cannot-change)).

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `embedding.enabled` | `bool` | unset | Unset: vectors are built only when a `local` or `api` provider is configured (`static` stays text-only). `true` forces the configured provider on; `false` turns the channel off. |
| `embedding.provider` | `string` | `static` | `static` (baked GloVe vectors), `local` (in-process transformer) or `api` (Ollama / OpenAI-compatible HTTP). |
| `embedding.api_url` | `string` | `""` | Endpoint for `api`; the wire format is detected from the URL. |
| `embedding.api_model` | `string` | per format | Model for `api` (`nomic-embed-text` for Ollama, `text-embedding-3-small` for OpenAI when empty). |
| `embedding.variant` | `string` | `""` | Pin a local transformer variant (for example `fp32`, `bge_small`, `jina_code`) for `local`. |
| `embedding.max_symbols` | `int` | `0` (built-in `100000`) | Maximum symbols embedded; above it the vector index is skipped. `GORTEX_EMBEDDINGS_MAX_SYMBOLS` overrides it. |
| `embedding.chunk_threshold_lines` | `int` | `0` (built-in `60`) | Symbols longer than this are split into AST windows before embedding. |
| `embedding.chunk_window_lines` | `int` | `0` (built-in `40`) | Line span of each window. |
| `embedding.api_concurrency` | `int` | `0` (built-in `4`) | Parallel embedding requests for `api`. |

---

## `semantic`

Semantic enrichment (`go/types`, LSP). Setup: [lsp.md](lsp.md). Only `skip_embed` and `skip_search` are read per repository; the rest is daemon config.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `semantic.enabled` | `bool` | `true` | Master switch for enrichment. |
| `semantic.timeout_seconds` | `int` | `120` | Timeout of an enrichment pass in seconds. |
| `semantic.enrich_on_watch` | `bool` | `false` | Run enrichment on file-watcher updates. |
| `semantic.go_types` | `bool` | `true` | In-process `go/packages` + `go/types` provider for Go. Env: `GORTEX_GO_TYPES` (`1`/`true`, else off). |
| `semantic.eager_lsp` | `bool` | `false` | Run LSP servers during synchronous enrichment instead of spawning them on demand. Env: `GORTEX_LSP_EAGER`. |
| `semantic.lsp_sweep` | `string` | `demand` | Per-file LSP sweep: `demand` (files with unresolved same-name call candidates), `full` or `off`. Env: `GORTEX_LSP_SWEEP`. |
| `semantic.lsp_open_docs` | `string` | `""` | `didOpen`/`didClose` lifecycle: empty (each server spec decides), `on` or `off`. Env: `GORTEX_LSP_OPEN_DOCS`. |
| `semantic.lsp_max_parallel` | `int` | `0` (per server) | Concurrent requests per LSP server when positive. Env: `GORTEX_LSP_MAX_PARALLEL`. |
| `semantic.additional_workspace_folders` | `[]string` | `[]` | Extra workspace folders sent in LSP `initialize`. |
| `semantic.exclude_globs` | `[]string` | `[]` | Extra path globs skipped by enrichment. Only a standalone `**` spans directories. For example, `src/**.ts` matches files directly in `src`, while `src/**/*.ts` also matches files in subdirectories. |
| `semantic.providers[]` | `object` | built-in | Custom or overridden provider specs: `name`, `command`, `args`, `languages`, `priority`, `enabled`, `mode`, `daemon`, `max_parallel`, `env`, `connect` (`network`, `address`, `fallback_spawn`). |
| `semantic.skip_embed` | `[{language, kinds}]` | built-in baseline | `(language, kind)` pairs kept in the graph but not embedded. |
| `semantic.skip_search` | `[{language, kinds}]` | built-in baseline | `(language, kind)` pairs kept in the graph but left out of the text search index. |

---

## `mcp`

Tool-surface policy, secret redaction and `smart_context` sections. Full reference: [mcp.md](mcp.md). The operator-side `GORTEX_MCP_TOOLS_PRESET`, `_MODE`, `_ALLOW` and `_DENY` variables set the same `mcp.tools` block.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `mcp.tools.preset` | `string` | `core` | `core`, `full`, `agent`, `facade-v1`, `readonly`, `edit`, `nav` or `localization`. Env: `GORTEX_TOOLS`; the operator-side `GORTEX_MCP_TOOLS_PRESET` sets the same field. |
| `mcp.tools.mode` | `string` | `defer` | `defer` publishes the preset eagerly and keeps the rest reachable through `tools_search`; `hide` removes and blocks the rest. Env: `GORTEX_TOOLS_MODE`; the operator-side `GORTEX_MCP_TOOLS_MODE` sets the same field. |
| `mcp.tools.allow` | `[]string` | `[]` | Tools added to the preset. Ignored in a repository file. Operator env: `GORTEX_MCP_TOOLS_ALLOW`. |
| `mcp.tools.deny` | `[]string` | `[]` | Tools removed from the surface. In a repository file these are added to the operator's `deny`. Operator env: `GORTEX_MCP_TOOLS_DENY`. |
| `mcp.redact_config_secrets` | `bool` | `true` | Withhold secret-shaped values from config/data files on content-serving read tools. |
| `mcp.smart_context.in_pack` | `bool` | `false` | Master switch for optional `smart_context` enrichment sections (a per-call `include_*` argument overrides it). |
| `mcp.smart_context.include_call_paths` | `bool` | `false` | Anchored call-path chains, when `in_pack` is on. |
| `mcp.smart_context.include_flows` | `bool` | `false` | Flow spine and dynamic-boundary announcements, when `in_pack` is on. |
| `mcp.smart_context.include_confidence` | `bool` | `false` | Retrieval-confidence verdict, when `in_pack` is on. |

---

## `llm`

Backend for the `ask` tool and `search_symbols` assist. Daemon config only: a tracked repository's `llm:` block is never read. A `.gortex.yaml` in the daemon's working directory has the block ignored unless `GORTEX_ALLOW_LOCAL_PROVIDERS=1`; put it in `~/.gortex/config.yaml`. All provider keys and environment overrides: [llm.md](llm.md).

---

## `review`

Settings for `gortex review` and the MCP `review` / `review_pack` / `post_review` tools. Read per repository. See [cli.md](cli.md).

`review.rules` merge in precedence order: an explicit `--rules` file or the repository's `.gortex/review.yaml`, then the repository's `.gortex.yaml`, then `~/.gortex/config.yaml`, then the embedded defaults (a `test` rule for `**/*_test.go` and a `general` catch-all). The first rule whose `path` matches a changed file selects its `severity` and `rulepack`; a rule with `disabled: true` is skipped, so the next matching rule applies.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `review.rules[]` | `object` | embedded defaults | `name`, `path` (gitignore-style glob), `severity` (`info`, `warning`, `error` or `critical` floor), `rulepack`, `disabled`. |
| `review.min_confidence` | `float64` | `0` (keep all) | Drop findings scored below this confidence (`0`–`1`). |
| `review.min_severity` | `string` | `""` (keep all) | Drop findings below `info`, `warning`, `error` or `critical`. |
| `review.categories` | `[]string` | `[]` (all) | Keep only these finding categories. |
| `review.max_findings` | `int` | `0` (no cap) | Maximum findings surfaced. |
| `review.quick_max_lines` | `int` | `0` (built-in `40`) | A change of at most this many changed lines uses the quick (rules-only) mode. |
| `review.deep_min_lines` | `int` | `0` (built-in `400`) | A change of at least this many lines escalates to deep review. |
| `review.deep_min_files` | `int` | `0` (built-in `20`) | A change touching at least this many files escalates to deep review. |
| `review.post.allow_public` | `bool` | `false` | Allow posting comments to public or fork repositories. Operator-only. |

```yaml
review:
  min_severity: warning
  max_findings: 25
  rules:
    - name: strict-auth
      path: "internal/auth/**"
      severity: error
```

---

## `federation`

Read-only cross-daemon fan-out. See [multi-repo.md](multi-repo.md).

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `federation.per_remote_timeout_ms` | `int` | `0` (built-in `2000`) | Per-remote deadline in milliseconds. |
| `federation.budget_ms` | `int` | `0` (built-in `3000`) | Overall fan-out budget in milliseconds. |
| `federation.breaker_threshold` | `int` | `0` (built-in `3`) | Consecutive failures before a remote's circuit breaker opens. |
| `federation.breaker_cooldown_ms` | `int` | `0` (built-in `30000`) | Breaker cooldown in milliseconds. |
| `federation.name_keyed_fallback` | `bool` | `false` | For id-keyed tools, also run a bare-name search on each remote and return it in a separate `name_hits` section. |
| `federation.edges.enabled` | `bool` | `false` | Mint cross-daemon proxy nodes and hydrate them lazily. Env: `GORTEX_FEDERATION_EDGES` (`1`/`true`). |
| `federation.edges.ttl_ms` | `int` | `0` (built-in `300000`) | Proxy-node neighbor-cache TTL in milliseconds. |
| `federation.edges.max_proxy_nodes` | `int` | `0` (built-in `5000`) | Maximum proxy nodes across all remotes. |
| `federation.edges.hydrate_depth` | `int` | `0` (built-in `1`) | Neighbor rings pulled per hydration. |

---

## `views`

Retention of pinned ref views (branches, tags, commits), linked-worktree activation and parking. See [worktrees.md](worktrees.md).

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `views.retain_inactive` | `string` | `""` (built-in `168h`) | Inactivity window for ref views, including names that never built successfully. A running build keeps its selector. |
| `views.max_cached_generations` | `int` | `0` (built-in `32`) | Cached ref-view generations per graph. |
| `views.max_bytes_per_graph` | `int64` | `0` (built-in 24 GiB) | Estimated SQLite indexed payload in bytes per graph, based on maintained node and edge counts, not source file sizes. |
| `views.superseded_chain_retention` | `int` | `0` (built-in `2`) | Replaced dedicated base chains kept per graph, counting only those a revert could re-adopt; `< 0` keeps none. |
| `views.lazy_worktree_activation` | `bool` | `false` | Keep linked worktrees discovered while the daemon runs dormant until a session or query selects them. Env: `GORTEX_WORKTREE_LAZY_ACTIVATION`. |
| `views.coordinator_parking` | `string` | `""` (`on`) | `on` parks idle and over-cap linked-worktree coordinators; `off` keeps every coordinator and worktree text index live. |
| `views.idle_coordinator_minutes` | `int` | unset (built-in `120`) | Minutes with no use and no uncommitted edit before a linked worktree's build loop and watcher park; the next use resumes without a rebuild. `0` disables idle parking. |
| `views.max_live_coordinators` | `int` | `0` (derived) | Cap on live linked-worktree coordinators; past it the least recently used parkable one is parked. Honoured as written. |
| `views.coordinator_memory_budget` | `int64` | `0` (derived) | Memory in bytes the live coordinators may use together; the cap is this divided by 512 MiB, clamped to 2–16. Zero takes half the daemon's memory limit. |
| `views.idle_checkout_days` | `int` | unset (built-in `7`) | Days with no use and no uncommitted edit before a linked worktree's layers are released; the next use rebuilds them. Layers holding a replaced copy and committed bases with no remaining checkout or ref consumer use the shorter of 15 minutes and the configured idle period. `0` disables all three releases. Env: `GORTEX_IDLE_CHECKOUT_MINUTES`, `GORTEX_IDLE_CHECKOUT_DAYS` (override, in that order). |

By default, unrouted layers across all checkouts share a single **2 GiB**
target. A physical generation counts once, even if several checkouts retain
it. Set `GORTEX_RETAINED_LAYERS_MAX_BYTES` to a byte count to change this
target, or to `0` or `off` to disable it.
The separate global count cap (`GORTEX_RETAINED_LAYERS_MAX`) defaults to 8.

To avoid rebuilding on a quick switch back, checkout layers that just left
an active route may exceed this target by up to 25% **in total** for 60
seconds. The sweep evicts cold layers first and enforces the ceiling even
on recently displaced layers. Count and age limits still apply. The gauge
`views_retained_layer_grace_bytes` reports this temporary excess at the last
sweep. Ref-view budgets don’t get this allowance.

Both byte limits count shared ancestors once per budget and exclude dedicated
bases. They estimate indexed payload, not immediately recoverable disk space.
**Review custom byte limits on upgrade.** The same number can evict eligible
layers sooner: the indexed size is often tens of times the source size. This
ratio varies by repository. See the [upgrade guide](upgrade-v0.64.15.md#retained-cache-byte-limits).

**When row counts are unavailable, neither byte limit is enforced.** Unlike
previous versions, the daemon does not fall back to source file sizes. Only
count and age limits apply during initial seeding, with
`GORTEX_SQLITE_ROW_COUNTERS=0`, or on a new store with
`GORTEX_SQLITE_LAZY_INDEXES=off`. If only some counts are available, the
sweep can evict priced entries when their known total alone exceeds the
budget. It never evicts an unpriced entry for its byte cost.

---

## `contract_analysis`

When the daemon spends CPU on contract analysis of linked git worktrees. Daemon config only. See [contracts.md](contracts.md) and [worktrees.md](worktrees.md).

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `contract_analysis.linked_policy` | `string` | `idle` | `idle`, `throttled` or `eager`. Env: `GORTEX_CONTRACT_LINKED_POLICY`. |
| `contract_analysis.linked_idle_window` | `string` | `""` (built-in `5s`) | Go duration the daemon must be idle before a linked job starts under `idle`. |
| `contract_analysis.linked_throttle_interval` | `string` | `""` (built-in `30s`) | Minimum Go duration between starts of one worktree's job under `throttled`. |

---

## `contracts`

Per-repository contract settings, read from each tracked repository's own `.gortex.yaml`. See [contracts.md](contracts.md#ignoring-expected-orphans).

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `contracts.ignore` | `[]string` | `[]` | Contract-ID globs whose orphans `contracts check` and `contracts validate` leave out, for this repository's contracts only. Each response reports the number hidden as `ignored`. `*` and `?` stay within one `/` segment, `**` crosses segments; an entry that can't be compiled is skipped. |

---

## Accepted but currently unused keys

These keys parse without a warning but no code reads them, so setting them changes nothing: `index.languages`, `query.default_depth`, `query.max_depth`, `mcp.transport`, `mcp.port`, `semantic.watch_debounce_ms`, `semantic.refute_unconfirmed`, the `languages` list of the `index.coverage` domains that accept one (not `todos`, `flags`, `sql` or `clones`), `index.coverage.flags.recognizers`, and the `index.coverage.sql` keys other than `enabled`.
