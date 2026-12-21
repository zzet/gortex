# Cross-repo API contracts

Gortex detects API contracts across repos and matches providers to consumers:

```bash
# After indexing, contracts are auto-detected
gortex track .

# Via MCP tools
contracts                        # list all detected contracts (default action)
contracts {action: "check"}      # find mismatches and orphans
```

| Contract type | Detection | Provider | Consumer |
|--------------|-----------|----------|----------|
| **HTTP routes** | Framework annotations (gin, Express, FastAPI, Spring, etc.) | Route handler | HTTP client calls (fetch, http.Get) |
| **gRPC** | Proto service definitions | Service RPC | Client stub calls |
| **GraphQL** | Schema type/field definitions | Schema | Query/mutation strings |
| **Message topics** | Pub/sub patterns across Kafka, RabbitMQ, NATS, and Redis (`KindTopic` nodes, `produces_topic` / `consumes_topic` edges); dynamic topic names suppressed | Publish calls | Subscribe calls |
| **WebSocket** | Event emit/listen patterns | `emit()` | `on()` |
| **Env vars** | `os.Getenv`, `process.env`, `.env` files, Terraform `aws_lambda_function` `environment.variables` | `Setenv` / `.env` / Terraform `environment.variables` key | `Getenv` / `process.env` |
| **OpenAPI** | Swagger/OpenAPI spec files | Spec paths | (linked to HTTP routes) |
| **Temporal workflows** | Go SDK `worker.RegisterActivity(WithOptions)` / `RegisterActivities` / Java `@ActivityInterface` / `@WorkflowInterface` annotations | Activity / workflow function (carries `temporal_role` Meta) | `workflow.ExecuteActivity` / `ExecuteChildWorkflow` / `client.ExecuteWorkflow` / handler & signal/query calls |

Contracts are normalized to canonical IDs (e.g., `http::GET::/api/users/{id}`) and matched across repos to detect orphan providers/consumers and mismatches.

An env-var read with an inline default (`os.getenv("X", d)`, `os.environ.get("X", d)`, `process.env.X ?? d`, `process.env.X || d`) carries `has_default`, and a commented `# X=value` line in a `.env.example`-style template (`.env.example`, `.env.sample`, `.env.template`, `.env.dist`, `example.env`, ...) declares an optional provider. Both still pair and show in `contracts list`, but `contracts check` does not report them as orphans when unmatched.

An HTTP consumer targeting an external third-party host (a concrete public hostname or IP from a literal URL or unambiguous same-file URL constant) carries `host` and `external: true`. Unmatched consumers to an external host are listed in `contracts list` (and still pair when a provider matches), but `contracts check` and `contracts validate` do not report them as orphans — unless another consumer to that same host pairs with a workspace provider, in which case the host is treated as a workspace domain and unmatched calls to it stay visible as orphans. Unresolved dynamic root calls with no literal path segment (such as `f"{server}/{topic}"`) are skipped.

A contract declared in a test file (`*_test.go`, `*.test.ts`, anything under `test/`, `tests/`, ...) or under `testdata/`, `bench/fixtures/` or `__fixtures__/`, such as a route on an `httptest` fake server, is listed in `contracts list` and still pairs, but `contracts check` and `contracts validate` do not report it as an orphan.

### Ignoring expected orphans

Some orphans are expected, such as a call to a third-party API whose host arrives as a parameter, so Gortex can't tell it apart from a workspace service. List them by contract ID under `contracts.ignore` in the repository's own `.gortex.yaml`:

```yaml
# .gortex.yaml at the repository root
contracts:
  ignore:
    - "http::GET::/v1/orders"
    - "http::*::/v2/**"
    - "env::OPTIONAL_*"
```

- A matching contract is left out of the orphan lists of `contracts check` and of the `orphan_consumer` / `orphan_provider` issues of `contracts validate`, so the Stop hook stops repeating it. It is still listed by `contracts list` and still pairs when a counterpart exists.
- Each response reports how many orphans it hid, as `ignored` in its summary.
- Globs match the whole ID: `*` and `?` stay within one `/` segment, `**` matches across segments. An entry that can't be compiled is skipped.
- A repository's list only applies to its own contracts.
- The list is read through the daemon's per-repository config, so `gortex daemon reload` applies an edit without a re-index. A missing key hides nothing; a malformed `.gortex.yaml` keeps its last good parse, as for every other key.

## Temporal edge taxonomy

The Go and Java extractors tag Temporal call sites with a `via` Meta value on the `EdgeCalls` edge (plus `temporal_kind` and `temporal_name`); `ResolveTemporalCalls` rewrites the resolvable ones (`temporal.stub` / `temporal.start`) to the registered handler / workflow node. Because they are ordinary `EdgeCalls`, `find_usages` / `get_callers` / `explain_change_impact` traverse them with no temporal-specific code.

| `via` | Direction | Emitted from | `temporal_kind` | Resolved? |
|-------|-----------|--------------|-----------------|-----------|
| `temporal.register` | provider tag | `worker.RegisterActivity(WithOptions)` / `RegisterWorkflow(WithOptions)` / `RegisterActivities` | `activity` / `workflow` | indexed, not rewritten |
| `temporal.stub` | workflow → activity / child-workflow | `workflow.ExecuteActivity` / `ExecuteLocalActivity` / `ExecuteChildWorkflow` | `activity` / `workflow` | yes → registered handler |
| `temporal.start` | service → workflow | `client.ExecuteWorkflow` / `SignalWithStartWorkflow` | `workflow` | yes → registered workflow |
| `temporal.handler` | workflow exposes | `workflow.SetQueryHandler` / `GetSignalChannel` / `SetUpdateHandler` (+`WithOptions`) | `query` / `signal` / `update` | provider edge |
| `temporal.signal-send` | sender → running workflow | `workflow.SignalExternalWorkflow` / `client.SignalWorkflow` | `signal` | consumer edge |
| `temporal.query-call` | caller → running workflow | `client.QueryWorkflow` | `query` | consumer edge |

Extra Meta on these edges: `temporal_registered_name` (the `RegisterOptions{Name}` override that is the actual dispatch key), `temporal_register_plural` (a `RegisterActivities(&Struct{})` registration whose exported methods are each promoted), and `temporal_name_origin=env_default` (a dispatch name resolved from an env-var-with-literal-default, landed at the speculative tier). Node roles are stamped as `temporal_role` (`activity` / `workflow` / `activity_interface` / `workflow_interface` / `signal` / `query` / `update`). Aliased `import wf "go.temporal.io/sdk/workflow"` receivers are canonicalised before detection.

### Repo-local env-helper allow-list (Go)

A workflow often picks its activity name through a project-local env-or-default helper rather than a literal:

```go
name := wfutils.GetEnvOrDefault("ACTIVITY_NAME", "ChargeCard")
workflow.ExecuteActivity(ctx, name)
```

The Go extractor recognises a small built-in set of such helper names (`GetEnvOrDefault`, `GetEnvOrDefaultValue`, `EnvOr`, `GetenvDefault`, `GetEnvDefault`) and takes the second argument as the dispatch name. A recognised name is stamped `temporal_env_source=allowlist` and the resolver lands the edge at the **inferred (visible)** tier. Any other helper whose name merely contains `env` falls back to `temporal_env_source=heuristic`, which stays at the **speculative (hidden)** tier.

To promote your own helper names into the allow-list tier, declare them per repository:

```yaml
# .gortex/temporal-allowlist.yaml  — git-ignore this file
env_helpers:
  - GetEnvOrFallback
  - ActivityNameFor
```

The file is read **only** when the opt-in gate is set, because a checked-out repository could otherwise change how the indexer attributes dispatch:

```bash
export GORTEX_ALLOW_LOCAL_TEMPORAL=1
```

Notes:

- Declare the **bare function name**, without a package qualifier: only the trailing identifier of the call site is matched, so `ActivityNameFor` covers both `ActivityNameFor(...)` and `cfgutil.ActivityNameFor(...)`. Matching is **case-insensitive**, same as the built-in names.
- The list is loaded once per indexed repository, at the repository root, and applies to that repository only — a multi-repo daemon never leaks one repo's names into another. Editing the file takes effect on the next daemon start.
- Everything fails soft: gate unset, file missing, or file malformed all mean "no extra names". The built-in list and the heuristic still apply, so you never lose edges by getting this wrong — you only lose the promotion to the visible tier.
