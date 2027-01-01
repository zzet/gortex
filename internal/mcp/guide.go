package mcp

import (
	"sort"
	"strings"
)

// The guide is the single on-demand home for Gortex reference detail that
// used to be pre-paid in the installed CLAUDE.md section: the LLM-provider
// matrix, the non-obvious capabilities catalog, the token-economy deep-dive,
// the MCP resources list, and pointers into the analyze / search_ast
// catalogs (which live authoritatively in `kind:"help"` / `detector:"help"`
// and the gortex://schema resource). Nothing here is deleted from the
// product — it stops being ambient and becomes reachable via the
// `gortex://guide` MCP resource and the `gortex guide [topic]` CLI verb.
//
// Single-home invariants enforced by tests:
//   - the LLM-provider matrix lives ONLY here (not in the CLAUDE.md sections);
//   - the analyze kind catalog lives in `kind:"help"` / gortex://schema and is
//     rendered here from the same source — never re-inlined into CLAUDE.md;
//   - the wire-FORMAT deep-dive lives ONLY in the server instructions
//     (sharedParamLegend) — the guide points at it, it is not repeated here.

// guideProviders is the LLM-provider matrix + the `ask` delegation surface,
// relocated verbatim out of the installed rule block. The 14-provider
// enumeration is the single-home marker asserted by the gates.
const guideProviders = `## LLM providers (powers ` + "`ask`" + ` and ` + "`search_symbols assist:`" + ` modes)

Selected via ` + "`llm.provider`" + ` in ` + "`.gortex.yaml`" + ` or ` + "`~/.gortex/config.yaml`" + `, or ` + "`GORTEX_LLM_PROVIDER`" + ` / ` + "`GORTEX_LLM_MODEL`" + `. One of:
` + "`local`" + ` / ` + "`anthropic`" + ` / ` + "`openai`" + ` / ` + "`azure`" + ` / ` + "`ollama`" + ` / ` + "`claudecli`" + ` / ` + "`codex`" + ` / ` + "`copilot`" + ` / ` + "`cursor`" + ` / ` + "`opencode`" + ` / ` + "`gemini`" + ` / ` + "`bedrock`" + ` / ` + "`deepseek`" + ` / ` + "`requesty`" + `.
Only ` + "`local`" + ` needs a ` + "`-tags llama`" + ` build; the HTTP and subprocess adapters are pure Go, available in every binary.

| Provider | Backend | Requires |
|---|---|---|
| ` + "`local`" + ` (default) | in-process llama.cpp | ` + "`-tags llama`" + ` build + ` + "`llm.local.model`" + ` (a ` + "`.gguf`" + `) |
| ` + "`anthropic`" + ` | Messages API | ` + "`llm.anthropic.model`" + ` + ` + "`ANTHROPIC_API_KEY`" + ` |
| ` + "`openai`" + ` | Chat Completions | ` + "`llm.openai.model`" + ` + ` + "`OPENAI_API_KEY`" + ` |
| ` + "`azure`" + ` | Azure OpenAI | ` + "`llm.azure.deployment`" + ` + endpoint + ` + "`AZURE_OPENAI_API_KEY`" + ` |
| ` + "`ollama`" + ` | Ollama daemon | ` + "`llm.ollama.model`" + ` (+ ` + "`llm.ollama.host`" + `) |
| ` + "`claudecli`" + ` / ` + "`codex`" + ` / ` + "`copilot`" + ` / ` + "`cursor`" + ` / ` + "`opencode`" + ` | CLI subprocess | the named CLI on ` + "`$PATH`" + ` (signed in once) |
| ` + "`gemini`" + ` | Gemini ` + "`generateContent`" + ` | ` + "`llm.gemini.model`" + ` + ` + "`GEMINI_API_KEY`" + ` |
| ` + "`bedrock`" + ` | AWS Bedrock Converse (SigV4) | ` + "`llm.bedrock.model_id`" + ` + AWS creds (region default ` + "`us-east-1`" + `) |
| ` + "`deepseek`" + ` | DeepSeek Chat Completions | ` + "`llm.deepseek.model`" + ` + ` + "`DEEPSEEK_API_KEY`" + ` |
| ` + "`requesty`" + ` | Requesty gateway (OpenAI-compatible) | ` + "`llm.requesty.model`" + ` + ` + "`REQUESTY_API_KEY`" + ` |

Custom OpenAI-compatible endpoints register by name with ` + "`gortex provider add/list/show/remove`" + `. Anthropic accepts the tier sentinels ` + "`claude-haiku`" + ` / ` + "`claude-sonnet`" + ` / ` + "`claude-opus`" + ` and opt-in prompt caching / thinking / effort. ` + "`llm.routing`" + ` (off by default) routes ` + "`ask`" + ` to a cheaper or more capable model by graph-derived task complexity.

### Delegate research to a local agent (` + "`ask`" + `)

When a provider is configured the ` + "`ask`" + ` MCP tool is registered — a grammar-constrained agent that uses gortex tools to research one question and returns a synthesized answer. Reach for it when you'd otherwise issue many ` + "`search_symbols`" + ` / ` + "`get_callers`" + ` / ` + "`contracts`" + ` calls; pass ` + "`chain: true`" + ` to trace a request across repos. If ` + "`ask`" + ` isn't in ` + "`tools/list`" + `, no provider could construct — fall through to direct tools.

### ` + "`search_symbols assist:`" + ` modes

` + "`auto`" + ` (default — skips the LLM for identifier queries, expands NL queries), ` + "`on`" + ` (forces expansion+rerank), ` + "`off`" + ` (pure BM25), ` + "`deep`" + ` (adds a body-grounded verification pass; +1.5-4s; quality is model-dependent).`

// guideCapabilities is the non-obvious capabilities tour, relocated from the
// rule block. Reference material an agent reaches for on demand, not a
// mid-session action list.
const guideCapabilities = `## Non-obvious capabilities

- **` + "`compress_bodies: true`" + `** on ` + "`read_file`" + ` / ` + "`get_symbol_source`" + ` / ` + "`get_editing_context`" + ` elides function bodies to stubs while keeping signatures + doc-comments + structure. ~30-40% of original tokens. Composes with ` + "`format:\"gcx\"`" + `; safe to set unconditionally (no-op on unparseable input).
- **Overlay sessions** (` + "`overlay_push`" + ` / ` + "`overlay_list`" + ` / ` + "`overlay_drop`" + ` / ` + "`compare_with_overlay`" + `) let editor extensions push unsaved buffers as a per-session shadow graph — every subsequent tool call reads through it without mutating base. Idle TTL via ` + "`GORTEX_OVERLAY_IDLE_TTL`" + ` (default 30m).
- **Speculative execution** (` + "`preview_edit`" + ` / ` + "`simulate_chain`" + `) takes an LSP ` + "`WorkspaceEdit`" + ` and returns the graph diff + broken callers/implementors + impact rollup + suggested tests + optional diagnostics — disk untouched. ` + "`simulate_chain keep:true`" + ` promotes the final state into a real overlay.
- **Change-contract pipeline** (` + "`change_contract`" + ` / ` + "`symbols_for_ranges`" + `) lowers a WorkspaceEdit / diff range / symbol set / line-ranges into one verdict ` + "`{allow|warn|refuse}`" + ` with reasons, risk, a verification command, a stop condition, and an edit strategy. The pre-write **parse gate** on ` + "`edit_file`" + ` / ` + "`write_file`" + ` refuses edits that introduce new tree-sitter parse errors (override ` + "`allow_parse_errors`" + `).
- **MCP 2026 Streamable HTTP** at ` + "`POST /mcp`" + ` — mounted by ` + "`gortex daemon start --http-addr <addr>`" + `, which serves ` + "`/mcp`" + ` and the ` + "`/v1`" + ` REST surface on one listener (non-localhost binds require ` + "`--http-auth-token`" + `).
- **Artifacts** — non-code knowledge files (DB schemas, API specs, ADRs, infra configs) declared in ` + "`.gortex.yaml`" + ` ` + "`artifacts:`" + ` are indexed as ` + "`artifact`" + ` nodes; ` + "`search_artifacts`" + ` / ` + "`get_artifact`" + ` surface them.
- **` + "`get_architecture`" + `** — one-call architectural snapshot (languages, communities, hotspots, processes); pass ` + "`resolution`" + ` for a symbol → file → package → service → system rollup.
- **Capability edges** — ` + "`reads_env`" + ` / ` + "`executes_process`" + ` / ` + "`accesses_field`" + ` are first-class traversable edges for supply-chain / least-privilege audits ("what reads $AWS_SECRET", "what shells out", "what writes this field").
- **PR review, end-to-end** — ` + "`gortex prs`" + ` triages open PRs from the graph; ` + "`gortex review [<base>|--diff] [--audience agent|human]`" + ` reviews a diff. MCP mirrors: ` + "`pr_risk`" + ` / ` + "`list_prs`" + ` / ` + "`triage_prs`" + ` / ` + "`review`" + ` / ` + "`review_pack`" + `.
- **Broad ingest** — image + PDF nodes; first-class extractors for Terraform/HCL, Helm, Ansible, .NET ` + "`.sln`" + `/` + "`.csproj`" + `, MCP configs, Quarto, Luau, COBOL/JCL, C/C++ macros. ` + "`gortex db schema --postgres <dsn>`" + ` ingests a live DB schema.`

// guideTokens is the token-economy deep-dive MINUS the wire-format section
// (which lives authoritatively in the server instructions / sharedParamLegend
// and is only pointed at here — the single-home invariant for format).
const guideTokens = `## Token economy

The wire-FORMAT knobs (` + "`format`" + ` = json/gcx/toon, ` + "`max_bytes`" + `, ` + "`cursor`" + `, ` + "`fields`" + `, ` + "`limit`" + `, ` + "`scope`" + `, ` + "`repo`" + `/` + "`project`" + `/` + "`workspace`" + `/` + "`ref`" + `) are documented once in the MCP server ` + "`instructions`" + ` (the shared-parameter legend emitted at initialize). Read them there; this section covers the orthogonal content knobs.

### Content compression (` + "`compress_bodies`" + `)

Replaces every function/method body in returned source with a ` + "`{ /* N lines elided */ }`" + ` stub (language-appropriate). Signatures, doc-comments, imports, top-level constants/types, and structure stay intact. A 200-line file lands at ≤ 60 lines. Wired in 16 languages. Composes with ` + "`format:\"gcx\"`" + ` for stacked savings.

### Graceful degradation

List-shaped tools run through a per-response budget. On overflow the server strips verbose meta, then drops tier-3 rows (params/closures/low-confidence edges), then tier-2 rows, then tail-trims the longest tier-1 list — each escape stamped (` + "`_meta_stripped`" + `, ` + "`_dropped_tier_<N>_<list>`" + `, ` + "`_truncated_by_budget`" + `). Use the metadata to decide whether to narrow the filter, raise ` + "`max_bytes`" + `, or paginate.

### Reuse and freshness

Treat what you fetch as cached for the task — don't re-run the same query. ` + "`read_file`" + ` / ` + "`get_symbol_source`" + ` / ` + "`get_file_summary`" + ` / ` + "`get_editing_context`" + ` / ` + "`smart_context`" + ` return an ` + "`etag`" + ` and accept ` + "`if_none_match`" + ` — an unchanged target comes back ` + "`not_modified`" + ` at ~0 tokens. A ` + "`count: 0`" + ` while the daemon is warming (a ` + "`warming`" + ` block, or ` + "`index_health`" + ` not ready) means *not indexed yet*, not *absent*.`

// guideResources is the MCP resources catalog, relocated from the rule block.
const guideResources = `## MCP resources

Bootstrap-state tools are also exposed as read-only, URI-addressable resources — subscribe via ` + "`resources/subscribe`" + ` once and receive ` + "`notifications/resources/updated`" + ` after each graph re-warm (no polling).

| Resource | Payload |
|---|---|
| ` + "`gortex://stats`" + ` | ` + "`graph_stats`" + ` |
| ` + "`gortex://index-health`" + ` | ` + "`index_health`" + ` |
| ` + "`gortex://workspace`" + ` | ` + "`workspace_info`" + ` |
| ` + "`gortex://repos`" + ` | ` + "`list_repos`" + ` |
| ` + "`gortex://active-project`" + ` | ` + "`get_active_project`" + ` |
| ` + "`gortex://schema`" + ` | graph schema + analyze/search_ast catalogs |
| ` + "`gortex://guide`" + ` | this reference |

Analyzer rollups (read-only summaries of the indexed state): ` + "`gortex://report`" + ` (orientation), ` + "`gortex://god-nodes`" + ` (top hotspots), ` + "`gortex://surprises`" + ` (cycles + dead code + hubs), ` + "`gortex://audit`" + ` (CLAUDE.md drift), ` + "`gortex://questions`" + ` (TODOs), plus ` + "`gortex://communities`" + ` / ` + "`gortex://processes`" + ` templates.`

// guideWorkflow is the full session-start checklist, relocated here so the
// installed policy core keeps only the memory-trigger essentials.
const guideWorkflow = `## Session-start checklist

1. Confirm the daemon with ` + "`index_health`" + ` (cheap liveness + scope). Call ` + "`graph_stats`" + ` only when you need node/edge counts or ` + "`per_repo`" + ` orientation.
2. If ` + "`total_nodes`" + ` is 0, ` + "`index_repository`" + ` with path ` + "`\".\"`" + ` before anything else.
3. Call ` + "`distill_session`" + ` to recover prior-session memory (decisions, pinned notes, recent excerpts).
4. In multi-repo mode, ` + "`get_active_project`" + ` to check scope; ` + "`set_active_project`" + ` to switch.
5. Open a non-trivial task with ` + "`smart_context`" + `; then ` + "`surface_memories task:\"…\" symbol_ids:\"…\"`" + ` to pick up cross-session invariants.
6. Before editing a file, ` + "`get_editing_context`" + `; if you've touched the symbol before, ` + "`query_notes`" + ` / ` + "`query_memories`" + ` by symbol_id.
7. Before a signature change, ` + "`verify_change`" + `. For a refactor, ` + "`get_edit_plan`" + ` then ` + "`batch_edit`" + `.
8. Verify with the project's real build/test. Reserve ` + "`check_guards`" + ` / ` + "`get_test_targets`" + ` for substantive changes.
9. Before committing, ` + "`detect_changes`" + ` for scope + ` + "`diff_context`" + ` for graph-enriched review.

The behavior-critical memory triggers (distill_session, surface_memories, save_note, store_memory) live in the installed policy core (~/.claude/CLAUDE.md). This checklist is the fuller reference.`

const guideViews = `## Worktree and branch views

File reads of a live checkout verify current source bytes independently of relationship publication. For these reads, require_exact and require_fresh apply to the file and pinned editor buffer, and the rider reports freshness_scope:"file", capability_scope:"file", checkout_incarnation, and graph_freshness:"unknown" or "pending". The response's source_evidence identifies verified disk or overlay bytes. Pending file paths/count are compact known mutation metadata, not an exhaustive external-save inventory. This makes no whole-graph freshness claim. Scoped text searches use the same contract with freshness_scope:"text" and source_evidence reporting verified admitted inventory and files_scanned. They filter scope before limiting matches and include current additions, deletions, and pinned buffers. Scoped pending text results are lexical (symbols_enriched:false); explicit graph capabilities still use the graph lane. Identifier-class code declaration searches use freshness_scope:"declarations" and ranking:"lexical_name": local parser facts, exact names first, without relationship ranking or enrichment. Concept queries, other corpora, debug ranking, compact/GCX output, deep assist, and explicit graph capabilities retain the graph lane. Stable global text and declaration searches retain their indexed route. A following edit automatically waits for that same registered checkout to publish its write route within the original request budget, reserving time for the mutation; an early lexical answer does not require a client readiness round trip. If a source scan exceeds its resource bounds, the same request waits internally for the indexed route using the original deadline. Body compression remains local; a keep predicate needing indexed symbol names, an explicitly required graph capability, or an immutable base/ref/commit selector retains whole-view selection and waiting.

The session CWD selects an automatically discovered checkout overlay. Do not call track for an ordinary worktree: explicit tracking means the user requested a dedicated logical graph. Overall is one coherent view—the selected overlay plus its designated primary—not a union of branches. Overlay data only wins for duplicate logical identities; tombstones hide deleted base identities.

A readback_exact:true acknowledgement means continue without polling. Check graph_freshness and complete (not fresh alone) before acting on callers, usages, impact, or a rename plan. For post-edit symbol checks with change.detect and before rename, delete, or signature changes, use require_fresh:true with freshness_scope:"relations" and a future RFC3339 wait_deadline, and verify that graph_freshness is "fresh" (and complete is not false). An answer with complete:false never reports fresh:true; fresh_reason names the cause (such as graph_pending). A symbol whose file is pending must not be treated as dead. Watched primary checkouts wait for the requested file, relations, or derived tier; immutable ref/commit views cannot advance.

With require_fresh, noncompact canonical graph reads report graph_freshness:"fresh" only when the selected tier's accepted sources remain current throughout the read. Unknown means that proof is unavailable; route-level fresh is true only when the route wait succeeded and the answer is complete. Compact output has no explicit positive graph-freshness contract.

Every response carries freshness metadata. ` + "`exact:false`" + ` means the requested view was not served, and every fallback is read-only. Set ` + "`require_exact:true`" + ` to reject fallback, ` + "`require_fresh:true`" + ` to wait for current filesystem state, and bound waiting with an absolute RFC3339 ` + "`wait_deadline`" + ` (a malformed or past deadline is refused).

` + "`require_fresh`" + ` on a routed checkout waits for the selected checkout's route to reach the working copy as the coordinator samples it now, and reports what the wait did: ` + "`fresh`" + `, ` + "`waited_ms`" + `, ` + "`wait_deadline`" + `, and ` + "`fresh_reason`" + ` when it is false. ` + "`fresh:true`" + ` is reported only when the answer is read through the very route the wait published — the same checkout, served exactly, at the same route epoch — and the answer is complete; anything else answers ` + "`fresh:false`" + `. The ` + "`fresh_reason`" + ` vocabulary is ` + "`deadline_exceeded`" + ` (your bound expired with the route still behind the working copy), ` + "`interrupted`" + ` (the request ended first), ` + "`refresh_admission_abandoned`" + ` (the coordinator gave up on a bound of its own before admitting any refresh, so a longer wait_deadline is not the fix), ` + "`coordinator_unavailable`" + ` (this server can publish no checkout generation at all), ` + "`checkout_root_changed`" + ` and ` + "`checkout_refresh_stopped`" + ` (this one checkout moved, or its coordinator stopped), ` + "`publication_failed`" + `, ` + "`route_withdrawn`" + ` (publication succeeded and something else answered: a base fallback, another checkout, or a route that moved again), ` + "`committed_base_advance_unimplemented`" + `, ` + "`wait_target_unavailable`" + ` (the route could not be resolved to wait on, or read back afterwards — a retry may succeed), ` + "`graph_<state>`" + ` (the route wait succeeded, but the answer is incomplete because the graph tier is still in a non-fresh state such as ` + "`graph_pending`" + ` or ` + "`graph_failed`" + `), and ` + "`incomplete_answer`" + ` (the answer reported ` + "`complete:false`" + ` without a more specific graph state).

Without ` + "`require_exact`" + `, every ` + "`fresh:false`" + ` outcome still answers, out of the read-only stale route, with the reason. With ` + "`require_exact:true`" + ` set as well, pre-read route-wait failures refuse instead: the pair means "a route that reflects the working copy, or nothing". Because refusal is decided before the read, an answer whose route wait succeeded but that is demoted afterwards (` + "`graph_<state>`" + ` or ` + "`incomplete_answer`" + `) comes back as a served answer with ` + "`complete:false`" + ` and ` + "`fresh:false`" + `.

On a watched dedicated checkout, use the checkout CWD or its ` + "`base`" + ` graph with ` + "`require_fresh:true`" + `, ` + "`require_exact:true`" + ` and ` + "`freshness_scope:relations`" + ` only for ` + strictRelationPublicOpsText + `. The server reconciles saved files, waits for relation publication and checks the graph and source files before returning. A changed or unverifiable answer is refused. Strict reads certify saved working-tree bytes only: unpublished editor-buffer overlays or projections refuse with ` + "`capability_unavailable`" + `. No linked worktree is needed. For an unsupported operation on a watched checkout, keep ` + "`require_fresh`" + ` and ` + "`wait_deadline`" + ` and drop ` + "`require_exact`" + `; reading the indexed graph as-is is optional (omit ` + "`require_fresh`" + ` and ` + "`wait_deadline`" + `). A ref, commit or other graph read without a working-copy proof still reports ` + "`committed_base_advance_unimplemented`" + ` and refuses the strict pair. A malformed or past ` + "`wait_deadline`" + ` is refused; a future deadline alone does not start a ` + "`require_fresh`" + ` wait. Ordinary relation waits are normal bounded scoped waits; explicit ` + "`require_fresh`" + ` waits to your deadline, and strict dedicated reads prove the whole reader they answer from, not only the scoped files.

Strict proof needs watcher authority: a degraded watcher (TierAuthority false) rejects strict reads, while a healthy watcher without the fast path uses full reconciliation and content-hash checks instead (strict_relation_fallback_reason in gortex daemon status, normal and JSON). Startup pending may name no files yet; an empty pending set alone proves neither authority nor freshness. Post-edit checks: send change.detect IDs with require_fresh:true, freshness_scope:"relations" and a future RFC3339 wait_deadline on the first call, then confirm graph_freshness is "fresh". CLI: gortex guide views prints this section; a strict CLI call passes the selector as view (see docs/cli.md), and the persistent --require-fresh flag adds the CLI exit-4 freshness policy on top of dispatch, whereas a raw require_fresh argument is dispatch only.

These controls are request-level arguments: send them at the top level, inside an ` + "`options`" + ` or ` + "`arguments`" + ` envelope, or inside ` + "`view`" + `. The exception is ` + "`session(operation:\"change\")`" + `, which runs its own wait and refuses them. The compact ` + "`tools/list`" + ` schemas omit them; ` + "`capabilities(detail:\"schema\")`" + ` lists the view fields and supported freshness controls in each operation schema. For per-kind selector rules, request ` + "`capabilities(domain:\"read\",operation:\"file\",detail:\"full_schema\")`" + ` with the desired domain and operation.

An existing session keeps its CWD when another worktree is created. To use the new worktree, select its absolute root on the daemon host: ` + "`view:{kind:\"worktree\",path:\"/absolute/path/to/worktree\"}`" + `. Automatic discovery may still be pending immediately after creation; retry the request once discovery completes. Do not track or restart the daemon to make the worktree visible.

For checkout IDs and discovery state, use ` + "`workspace(operation:\"checkouts\")`" + `. You can also select ` + "`view:{kind:\"worktree\",checkout_id:\"…\"}`" + `, where checkout_id is the opaque identifier from that inventory, not a filesystem path. Supply exactly one of path or checkout_id.

For an inactive ref, use ` + "`view:{kind:\"git_ref\",value:\"refs/heads/release\",graph_id:\"…\"}`" + `. Inactive ref/commit views have no working-copy LSP or edits. Exact ` + "`git_ref`" + ` views permit a bounded literal source scan with ` + "`search.text`" + `. Exact worktree edits are allowed only through the approved coordinator-backed path; fallback and ref/commit views are read-only.

Checkout administration previews destructive effects by default. Before primary closure, family forget, or set-primary, inspect the preview and obtain explicit user confirmation before sending confirm.`

// guideWorktreesSetup is the operational worktree pattern (model, setup,
// verify, recover), served as part of the worktrees topic. The full page
// lives at docs/worktrees.md.
const guideWorktreesSetup = `

### Setting up worktrees (operational pattern)

A family is every checkout sharing one Git common dir. Use the trunk (default-branch) checkout as the primary. Other linked worktrees in that family are automatic by default. ` + "`gortex track --as-worktree`" + ` explicitly requests a dedicated corpus.

With absolute paths for trunk and the destination, create the worktree with ` + "`git -C \"$trunk\" worktree add -b \"$branch\" \"$dest\"`" + `. Run ` + "`gortex repos reconcile \"$trunk\" --index \"$trunk\"`" + ` to reconcile the registered family, then ` + "`gortex repos explain-view \"$dest\" --index \"$trunk\"`" + ` to inspect the new checkout. A tracked trunk is an explicit daemon relay. Checkout commands can also relay from an unbound linked worktree through a tracked family member. Check the full explanation for ` + "`automatic/checkout_ready`" + `, the trunk corpus under ` + "`answers from`" + `, an active route with ` + "`ready=true`" + `, and ` + "`composed: true`" + `. If publication is pending, inspect the reason and retry once the route is ready.

If the wrong checkout is primary, use ` + "`gortex repos families --family \"$relay\" --index \"$relay\"`" + ` with a tracked family member as the relay. Verify that trunk owns a dedicated graph with ` + "`served=true`" + `. If trunk is automatic and has no corpus, run ` + "`gortex track --as-worktree --wait \"$trunk\"`" + ` and check again after indexing. Preview ` + "`gortex repos set-primary \"$trunk\" --index \"$relay\"`" + `. Review its effects and check for ` + "`ready: true`" + ` before rerunning with ` + "`--confirm`" + `.

To remove an unintended dedicated graph, use ` + "`gortex untrack <worktree>`" + `. It demotes the checkout into the automatic lane when the family can still serve it. If a session is refused after a mode change, start a new one in the intended checkout. See docs/worktrees.md for the full guide.`

// guideSection maps a topic keyword to its rendered section. Section bodies
// that need a live catalog (analyze / search_ast) are rendered from the same
// source functions that back kind:"help" / detector:"help", so the catalog
// has a single source of truth.
func guideSection(topic string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(topic)) {
	case "providers", "provider", "llm", "ask":
		return guideProviders, true
	case "capabilities", "capability", "features", "feature":
		return guideCapabilities, true
	case "tokens", "token", "economy", "compress", "compress_bodies":
		return guideTokens, true
	case "resources", "resource":
		return guideResources, true
	case "workflow", "session", "checklist", "session-start":
		return guideWorkflow, true
	case "views", "view", "worktrees", "branches":
		return guideViews + guideWorktreesSetup, true
	case "analyze", "analyzers", "kinds":
		// Point at the single-source catalog rather than re-inlining it: the
		// full per-kind reference lives in `analyze kind:"help"` and the
		// gortex://schema resource.
		return "## analyze\n\n" + analyzeGroupedSummary, true
	case "search_ast", "ast", "detectors":
		return "## search_ast\n\n" + buildSearchASTDescription() +
			"\n\nFull detector catalog: `search_ast detector:\"help\"` or the gortex://schema resource.", true
	default:
		return "", false
	}
}

// guideTopicOrder is the canonical section order for the full render and the
// topic list.
var guideTopicOrder = []string{"providers", "capabilities", "tokens", "views", "analyze", "search_ast", "resources", "workflow"}

// GuideTopics returns the addressable guide topic keywords, sorted.
func GuideTopics() []string {
	out := append([]string(nil), guideTopicOrder...)
	sort.Strings(out)
	return out
}

// GuideText renders the guide. An empty topic (or "all"/"index") returns the
// full document with a table of contents; a known topic returns just that
// section; an unknown topic returns the overview with the topic list so the
// caller can retry.
func GuideText(topic string) string {
	t := strings.ToLower(strings.TrimSpace(topic))
	if t != "" && t != "all" && t != "index" && t != "toc" {
		if sec, ok := guideSection(t); ok {
			return sec + "\n"
		}
		// Unknown topic: fall through to the overview so the reply is still
		// useful and names the valid topics.
	}

	var b strings.Builder
	b.WriteString("# Gortex Guide\n\n")
	b.WriteString("On-demand reference for Gortex. The mandatory graph-tools policy and the memory workflow live in the installed CLAUDE.md; everything below is reachable via the `gortex://guide` resource or `gortex guide [topic]`.\n\n")
	if t != "" && t != "all" && t != "index" && t != "toc" {
		b.WriteString("(Unknown topic \"" + topic + "\" — showing the full guide. Topics: " + strings.Join(guideTopicOrder, ", ") + ".)\n\n")
	} else {
		b.WriteString("Topics: " + strings.Join(guideTopicOrder, ", ") + ". Address one with `gortex guide <topic>` or `gortex://guide/<topic>`.\n\n")
	}
	for _, name := range guideTopicOrder {
		sec, _ := guideSection(name)
		b.WriteString(sec)
		b.WriteString("\n\n")
	}
	return b.String()
}
