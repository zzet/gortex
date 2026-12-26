# Daemon load profiles

For isolated **new linked-checkout admission** (equal HEAD, divergent commit, and
a HEAD switch during the initial build), see
[the worktree-startup benchmark](worktree-startup.md). It uses generated fixtures,
retains every readiness probe and can capture profiles from its private daemon.

This Go command measures a **new private daemon**, using its public socket
protocol. It never attaches to an existing daemon. A manifest's source roots
are read-only inputs: each scenario clones the pinned commits into fresh owned
directories. Configuration, HOME/XDG directories, store, socket, and process
group are private. Edit scenarios use public MCP operations; acknowledgement
latency and subsequent indexed visibility are separate samples. For simultaneous
guarded text batches, see [Guarded batch admission](#guarded-batch-admission).

The harness and its synthetic fixtures are checked in. Corpora, daemon binaries,
runtime state, measurements and profiles belong outside the repository.

```sh
go test -race ./bench/load/...
go run ./bench/load run --binary /private/bin/gortex \
  --manifest /private/corpus.json --scratch /private/load-artifacts \
  --profile agent --scenario read --agents 8 --duration 60s --host native
go run ./bench/load delta /private/tag.json /private/main.json
go run ./bench/load consumer-census --out /private/census.json /private/report.json
go run ./bench/load schema
```

`--git-sha` supplies a full revision only when the binary lacks Go VCS metadata;
it cannot contradict embedded metadata or override a modified-source build.
The emitted schema and representative **synthetic** report are locked by the
goldens in `testdata/`. Schema version 1 uses `null` with a reason for unavailable
metrics. An unavailable counter is never reported as an observed zero.

## Corpus contract

Supply a JSON array with neutral labels, full commit SHAs, repo-relative file
and symbol IDs, and meaningful search terms. For example (synthetic paths and
revision; replace with real values):

```json
[
  {
    "label": "sample",
    "source": "/private/read-only-source",
    "commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "file": "sample.go",
    "symbol": "sample.go::Example",
    "query": "Example",
    "proposed_signature": "func Example() int",
    "edit_anchor": "package sample\n",
    "edit_template": "\nfunc {{marker}}() {}\n"
  }
]
```

The source target must exist in the pinned checkout. `ext::` source targets are
rejected before dispatch. The daemon's actual repo prefix is obtained from its
readiness receipt, rather than guessed from a filesystem path. File targets
must resolve inside an owned clone; symlink escapes and scratch paths inside
source roots are rejected.

Editing requires an anchor that occurs once and remains after insertion, plus
a language-valid template containing exactly one `{{marker}}`. The template
must declare that identifier as an indexed source symbol. Concurrent requests
use the same stable insertion anchor without a harness lock around the edit
RPC. Conflicts and parse errors remain errors; the client does not suppress or
rewrite them. Visibility requires an exact `name`/`id` in indexed search
results, not the echoed query or freshly read disk content.

## Scenarios and offered load

`--scenario` selects `read`, `edit`, `many`, `many-edit`, `worktrees`, `cold`,
`restart`, `sweep`, or `all`. Read/edit/cold/restart/sweep use the first manifest
entry. Many-repository scenarios require at least two entries and load all of
them into one store. Worktrees use one private primary and `--worktrees` linked
checkouts. Only the primary is an indexed base corpus; each linked CWD must
produce an exact automatic-worktree view receipt before measurement.

The default `agent` profile waits 2–5 seconds before each step, then issues
3–5 parallel reading calls. `--agents` counts **pure readers**; `--edit-agents`
counts combined agents that edit, observe indexed visibility, and then issue the
reading burst. Both defaults are 4. For exactly N combined edit/readback agents,
use `--scenario edit --agents 0 --edit-agents N` (also supported by `many-edit`
and native paired edit scenarios). This adds no hidden reader population.
`--agents 4 --edit-agents 4` is the separate four-pure-reader/four-editor tail
workload. The counts remain explicit in the report and workload hash.

A workload `get_file_summary` success whose node list is present and empty (or
null), as a busy store can answer under heavy write load, is marked
`read_summary_empty` on its attempt. The `read.summary` tool row counts them in
`empty_summaries`: zero when summaries were read and none was empty, absent for
other tools and older reports. The mark never changes the RPC outcome or retries.

Worktree cells (`worktrees`, and `edit-and-probe` with `--worktrees`) also split
their latency by checkout role. `tools_by_checkout_role.primary` and
`.worktree` repeat the workload tool rows for attempts whose session CWD is the
primary checkout or a linked worktree. A routed linked-worktree edit-and-probe
report adds `summary_by_checkout_role` with the same two keys: the edit summary
for the primary route's records and for the linked routes' records.

The PR smoke entry uses a versioned offered-window/drain profile. Read drains
retain version 1. Explicit edit drains (`--pr-smoke-drain-version 2`, with
`--pr-smoke-drain 2m`) offer work for 20 seconds, then stop new logical edits and
reads. Already admitted edits retain their original 120-second call/visibility
budgets, including required visibility probes. The finite drain ends no later
than 140 seconds after phase start; an earlier parent cancellation still wins.
Reports retain admission times, distinct edit/read identities, every attempt,
visibility follow-ups, and the full elapsed drain time. Expired or canceled work
remains a failure. This opt-in changes the workload hash; ordinary runs and the
frozen reference profile retain their existing phase-clipping behavior.

An explicit corpus `edit_tool: "edit.write"` selects whole-file write intent for
the same narrow Go, TypeScript or Python intrafile-call fixture. It additionally
requires `edit_initial_content` containing the exact pinned initial file bytes.
Before opening probe sessions, the client compares those bytes with its clone.
The complete offered requests are precomputed: write number N contains the
initial file plus additions 0 through N. The client does not reread or regenerate
content after another edit, serialize offered arrivals, or change retry intent.
Out-of-order overlapping writes can overwrite later changes; ordinary stale,
readback, refusal and evidence failures remain in the full denominator. The same
seven oracles, per-edit sessions, own-ACK readbacks and receipt accounting apply.
Write, symbol and batch receipts are not interchangeable. `edit.symbol` uses
an exact splice within an actual indexed declaration. The one-file `edit.batch`
adapter offers exact whole-file before/after strings and checks the durable
transaction, shared acknowledgement and per-file graph ticket separately.
Implementation controls and a one-edit diagnostic do not establish the
100-edit, reference, traffic-matrix or no-regression gates.

The optional `edit_kind` selects `append_leaf`, `rename`, `delete`,
`modify_body`, `modify_caller_body`, `change_signature`, `add_crossfile_call`
or the Go-only `relocate`; omission retains `add_intrafile_call`. These are explicit fixture cells, not arbitrary
source transformations. A leaf must be a numeric zero-argument function with
no incoming or outgoing calls in complete relation results. Rename/delete
fixtures precreate each unique `GortexEditProbe…Before` declaration in the
pinned `edit_initial_content`; offered splices target that exact declaration.
Whole-file write/batch requests retain the precomputed offered prefix, including
out-of-order or lost-write outcomes. No state is regenerated after dispatch.

Rename retains the seven positive new-symbol probes and adds a distinct
old-source absence probe/readback. Delete requires the exact scoped producer
`symbol not found` refusal, complete nontruncated graph/search collections and
a surviving declaration. The refusal is either the prose first line
`symbol not found: <scoped id>` (optionally with its `— did you mean` suffix,
and with at most one freshness tier line before or after it) or, for a source
read while the edit is still pending, the typed error: one text block on an
`isError` reply whose JSON body has `error_code: symbol_not_found`,
`message: symbol not found: <scoped id>`, `data.id` equal to the scoped id and
`data.reason: removed by pending edit`, with no `retriable` flag and no
guidance keys. Other `data` keys (the recovery hints) and a `freshness` key are
allowed. The older recoverable-guidance shape, which has `condition` instead of
`error_code`, does not count as absence here. A missing body, transport failure
or empty partial page cannot stand in for absence. The same bound prober proves
the original symbol exists during untimed setup; only replies sent after the
actual edit wire start can earn post-edit absence. Expected refusals retain
their own raw identity, endpoint and report count; they are not ordinary
successful RPCs.
These new operation cells require actual runtime evidence before acceptance;
other kinds and unsupported combinations fail explicitly.

Body/signature fixtures retain an adjacent following declaration. Their relative
start-line gap proves the changed body even when concurrent earlier edits shift
both declarations. Signature changes preserve valid zero-argument callers;
TypeScript/Python coarse signature metadata alone is not parameter proof.
Crossfile-call fixtures require two root files, exact imports where applicable,
and an independently admitted callee in the other file.

Go relocation uses `edit_tool: "refactor.move"` (also `move_symbol`) with
`edit_kind: "relocate"`, distinct root Go files in the same package, and pinned
`edit_destination` / `edit_destination_content`. The offered source declarations
already exist; no client-generated declaration is substituted for a real move.
The seven destination/call probes plus explicit old-source absence must all
succeed. Immediate own-ACK readbacks check the destination file, new symbol,
old-symbol refusal and surviving source file before timing queries begin.
Standalone move observations retain one shared RPC A and each file's actual
write and publication windows. A direct move reconcile and an independent
public-read repair keep separate route records and actual request causes; a
later direct no-op cannot supply an earlier reader's work. Exact coalesced
execution identities are evaluated once while retaining both route records;
conflicting windows refuse. Each measured window must partition its own actual
owner and endpoints. A reader window can begin before the move RPC, remains
non-additive with shared A, and must accept the original file bytes after that
file's writer return. Scheduled background is explicitly inapplicable, not a
measured zero; physical mutation and batch receipts cannot supply missing move
clocks. Baseline controls without observations can establish public
functional completion while graph receipt proof and phases remain unavailable.
Cleanup uses one public two-file batch only after completed outcomes, then
verifies both original byte strings. Unsupported language, package, path and
operation combinations refuse explicitly. These implementation controls do not
establish live relocation timing or the broader traffic/reference gates.

`edit_expect: "refusal"` turns a TypeScript or Python relocation fixture
(`edit_kind: "relocate"`, `edit_tool: "refactor.move"`, distinct root source and
destination files of one language) into a live refusal cell. The actual move is
sent, and the cell passes only on the producer's exact scoped refusal
(`unsupported language: move_symbol only supports Go files (got "<path>")`),
followed at most by the known session notes, with the same session's immediate
file readback unchanged, the original symbol's source present, and both files'
bytes unchanged on disk. Its latency is the `relocation_refusal` readback; the
record has no probes, receipt, phases or restore batch, and the post-window step
only rechecks the bytes. Go relocation is supported and is never offered as a
refusal.

`edit_output: "toon"` opts this fixture into TOON for the offered edit ACK,
visibility probes and immediate readbacks. Omission or `"json"` retains the
existing JSON plan and request identity. The decoder evaluates the requested
text; a valid structured JSON sibling, JSON fallback, malformed/truncated TOON
or unsafe numeric value cannot supply format credit. Unknown modes refuse, and
`"gcx"` refuses as unavailable (below).
Timing-status queries, initial presence/callee admissions and cleanup are
separate JSON controls, preserving exact generation/nanosecond arithmetic.

TOON traversal subgraphs expose `total` plus explicit truncation and emitted
rows; they omit the JSON `total_nodes` and untrimmed full `total_edges` fields.
The harness does not insert those missing producer fields. Complete-row checks
require the known producer operation, exact declared node total, explicit
nontruncation and actual emitted collections; missing, clipped or contradictory
rows remain failures. File summaries retain their full explicit counts, signature metadata and end lines.
Compact traversal rows omit signature/end-line metadata. The pointed TOON
`change_signature` fixture instead traverses its unchanged following caller and
checks the changed relative start-line gap plus actual call relation; full
summary and editing-context signature checks remain separate. Actual Go,
TypeScript and Python producer controls establish that wire shape. TOON source implementation and offline
controls do not establish live, reference, traffic or performance coverage.

`edit_output: "compact"` requests compact text (`output.compact`) only from the
four probes whose operation has a compact producer: file summary, symbol
search, callers and call chain. Source, editing-context and text probes,
readbacks, the edit ACK and timing controls stay JSON. Compact text is one
`<kind> <qualified name> <path>:<line>` row per symbol (symbol search may add
` (in <owner>)`), and subgraph answers may follow their rows with a truncation
line, one edge-count footer and concurrency notes; any other line, a missing
final newline or a JSON answer is a decode failure, and an empty answer is zero
rows. Because the rows carry no node IDs, edge rows, signatures or freshness
fields, compact proves presence only: the marker (or, from the marker's call
chain, the callee) as a top-level function row at its owned fixture path, with
a nonzero edge footer for relations. Truncated rows never prove absence. Plans
refuse compact for every kind except `add_intrafile_call` and
`add_crossfile_call`.

`edit_output: "cli"` sends every oracle request, with the same lowered facade
arguments, through one owned `gortex call <facade> --json <args> --format json
--index <clone> --quiet` process using the run's config and environment, in its
own process group that is killed at the probe deadline or phase end. The edit,
readbacks and receipt status stay MCP JSON. CLI stdout is credited only as one
JSON object whose numbers stay exact after the CLI's float64 re-encoding; the
`{"tool","format":"text","text"}` prose wrapper is refused, and a nonzero exit
is a probe error with its stdout kept as evidence only. Probe cadence is bounded
by process start, daemon dial and exit rather than 25 ms, and a probe's start is
its process start. Rename, delete and relocation are refused in CLI mode,
because their expected absence must be the exact scoped not-found refusal (the
prose line or the typed error described above), and paired runs refuse CLI
probes.

Each report's `output_modes` accounts every mode: `json`, `toon`, `compact`,
`cli` and `gcx`, each `selected`, `not_selected` or `unavailable` with a
reason, with probe answers and decode failures counted by the actual mode of
each probe request, claims fresh, stale answers claimed fresh after the ACK and
pre-commit mismatches. GCX is unavailable: there is no GCX decoder here, and
`read_file` answers a GCX request with TOON, so a GCX answer is never decoded or
credited as TOON. A mode without answers, or one whose payload cannot carry a
freshness claim (compact, GCX), reports its stale claimed-fresh count
unavailable rather than 0.

`--scenario edit-and-probe --profile agent --agents 0 --edit-agents 1
--worktrees 0` selects an initial `add_intrafile_call` / `edit.file` / JSON
accounting cell. Go retains its existing AST validation. The explicit `.ts`
fixture cell accepts only top-level `[export] function Name(): number`
declarations returning a decimal integer or a plain zero-argument call; its
template must make the unique marker return the selected intrafile callee.
`testdata/edit-probe/typescript/main.ts` provides ten initial symbols for the
ordinary warmup gate. Other TypeScript syntax is not supported by this fixture
cell. Its token checks discard comments/strings as proof and require the actual
producer symbol ID and file/path. TypeScript implementation does not constitute
a completed runtime or reference gate. The `.py` fixture cell similarly permits
only top-level `def Name():` definitions with one four-space-indented return of
a decimal integer or plain zero-argument call. Its fixture is
`testdata/edit-probe/python/main.py`; nested bodies, strings and comment-only
calls cannot provide source proof. Both new language cells are implementation
coverage only until their actual runtime checks pass. The finite plan contains 100 precomputed Poisson
arrivals (mean 15 seconds); `--edit-count 1` is an explicit diagnostic only.
Each edit has its own session opened before dispatch, with independent 25 ms
probes and immediate same-editing-session file/source readbacks. Session setup
is outside the edit window. Future arrivals do not wait for earlier ACKs or
probe replies. Canceled/unstarted edits remain in the offered denominator.

On a linked checkout the full ACK returns before the checkout's queued
publication (`reindex_pending: true`, `graph_status: pending`), and until the
checkout's route republishes a cwd-bound graph read on the same session is
answered from the labelled read-only base fallback. An immediate graph
readback (`source`, `old_source_absent`, `summary`, `search_visible`, `text`)
is therefore **pending**, not incorrect, when all of these hold: the edit's
route is the run's own admitted linked checkout; its ACK is applied,
committed, carries the step's `mutation_id`, reports `reindex_pending: true`
and `graph_status: pending`, names that checkout in its `freshness` view and is
not replayed; the reply's `_meta.freshness` rider requests that checkout's own
view (`worktree:<checkout_id>`), answers from another view with `exact: false`
and gives `fallback_reason` `view_building` or `discovery_pending`; and the
kind's oracle did not accept the reply. A pending row keeps `correct: false`
with `pending: true` and `pending_reason`, and adds no record error. LOAD
re-issues the identical request on the same session every 25 ms. The first
reply whose rider is exact for the requested view is scored by the kind's
oracle and recorded as a second row of the same kind with `reread: true`; a
wrong exact answer is the record error `<kind> readback incorrect after view
published`. A reply that names another view or reason, or carries no rider,
is the record error `<kind> readback left the pending contract`. A view that
never publishes before the edit's deadline makes the record a
`product_deadline` with `deadline_reason: immediate_readbacks_outstanding`.
Each re-read is an ordinary spool call with its own rows; pending re-reads are
not folded, so every call keeps its wire interval. The record's
`readback_pending.<kind>` gives `pending_reason`, `first_pending_ms` and
`first_exact_ms` (edit send to the first pending and the first exact reply),
`rereads` and `first_exact_correct`. A `file` or `source_file_after_move`
readback is served from disk and is never pending. A primary edit, a wrong
answer claimed exact, a fallback for `route_moved` or any other reason, and an
ACK that waited for its publication all stay incorrect.

`--edit-consumer-probes` adds opt-in dry-run rename, signature verification,
dead-code and unstaged-change probes. It requires one primary Go
`add_intrafile_call` / `edit.file` fixture with an unexported callee and an
explicit `proposed_signature` of `func <callee>(probe int) int`. Before any
edit, an actual complete JSON dead-code response must contain that callee;
exported targets, missing membership, pending baselines and truncated results
are refused. The fixture and reference population are never substituted.
Rename always uses `dry_run:true` and the new caller's actual/provisional site;
verification checks a typed caller mismatch for the deliberately incompatible
signature, and detection checks the actual changed file and symbol.

The report retains `consumer_baseline` with its raw evidence and per-edit
`relation_consumers` observations. Their post-ACK attempted/assessed/pending,
error and missing counts are separate from the seven first-correct gates.
A pending answer is not completion, and an empty dead-code list proves a
membership transition only after the actual pre-edit membership witness.
Unobserved, failed or unsupported silent-stale counts stay unavailable rather
than zero. Per-line rename rows that cannot identify the requested caller stay
unassessed with unavailable stale counts and incomplete coverage. Missing or
incorrect consumer observations fail the opt-in phase;
they do not alter the default ACK/accounting predicates. Calls keep the
original per-edit deadline and artifact limits. Compact consumers use versioned, tab-separated records with quoted strings,
actual row counts and bounded pending-file witnesses. Dry-run rename, verify,
dead-code and detect dispatch their real compact producers; rich JSON fallback,
unknown/omitted/capped rows and malformed scope evidence grant no coverage. No
idle freshness field is invented, and pending is never completion. This option
alone establishes no 1/8/32-agent runtime or all-mode acceptance.

With consumer probes, each gate-mode record keeps `consumer_own_ack`: whether
its own decoded ACK named the step's mutation, its receipt and commit sequence,
applied and committed. The report adds `consumer_ownership`, which binds every
planned ordinal to its planned fixed editor (one editor, or a multi-editor plan
that assigns ordinals in order and uses every editor), counts owned ACKs,
retained raw evidence and censored records, and lists unowned ordinals. It is
`complete` only when every planned ordinal has its own committed ACK and raw
evidence and none is censored. A consumer census from 8 or 32 editors can claim
an ordinal's answers only under that binding. The census changes no outcome,
error or consumer verdict.

The run keeps its strict consumer rule: an edit fails when any of its consumer
rows has an error, an unassessed answer or no assessed answer, and `load run`
then exits 1. That exit does not mean the cell has no result. The report is
written in full first, and `load consumer-census [--out census.json]
report.json` scores it offline. For every consumer and requested output mode
it counts the owned ordinals, the post-ACK answers that were assessed and how
many of those were silent stale. It discloses everything else: unassessed
answers, errors (including pre-ACK and unsent calls), the ordinals with no
assessed answer or with errors, unowned ordinals and any stale answer in them,
and how many edits failed the run's consumer rule. A compact answer that does
not show the subject has no freshness claim, so it is unassessed, never
silent stale or clean. The census reads only the report: the stale count is
the assessed answers that were neither pending nor showed the subject, and
counts that do not add up are refused. Its `state` is `clean`,
`errors_present` (no silent stale among the assessed answers, with errors or
unassessed answers disclosed), `silent_stale`, or `no_result`, with a reason,
when the report cannot be read, did not probe consumers, has no observed
pre-edit baseline or own-ACK binding (reports written before
`consumer_own_ack` existed), or has no owned, assessed answer. It exits 0 for
`clean` and `errors_present`, 1 for `silent_stale` and 2 for `no_result`.
A wrapper that scores consumer cells runs the census on the report instead of
reading the run's exit 1 as no result. `--out` never overwrites a file.

`--edit-mean DURATION` explicitly changes the per-editor offered Poisson mean
for `edit-and-probe`, including paired hot-file offers. The default (or `0`)
preserves the original 15-second plan and seeding. For example, `250ms` offers
four edits per second on average from each fixed editor. The plan records its
actual mean and due times; a changed offered rate is a separate measurement,
not evidence for an earlier frozen plan or an accepted performance gate.

`--edit-agents N` (1 to 32) defaults to N fixed editors against one
repository. Each editor offers its own open-loop Poisson stream with the same
15 second mean; editor 0 keeps the one-editor seeding, so `--edit-agents 1`
offers exactly the original plan. The streams merge by due time (ties by editor
index) and the merge order is the global ordinal, so markers and mutation IDs
stay keyed by ordinal and each ordinal is owned by one editor for the whole run.
Plan steps and edit records name that editor. An edit and its immediate
file/source readbacks go through its own editor's session; probes and receipt
status stay on the edit's separate prober session, and run-level status and
stats use editor 0. The singleton restore batch also uses editor 0. A blocked editor ACK does not delay another
editor's arrival. In a singleton cell, editors share one file. `edit.write` carries whole-file
content precomputed in ordinal order, so an out-of-order write would silently
drop another editor's marker until the next write restored it; it is refused
with more than one editor. An out-of-order `edit.batch` fails its `old_string`
precondition and stays a failed record, and `edit.file` anchor insertions do
not depend on order. The 1-edit diagnostic and
the default paired no-regression cell stay one editor. The explicit paired
own-ACK transaction method below admits four or eight editor streams.

Editor and prober sessions re-dial after the harness gives up a write. A frame
write that reaches its 10 second deadline, or whose call's context ends
mid-frame, may leave a partial frame, so that stream is closed. The next call
on the session then opens a new daemon session on the same socket and checkout
instead of failing at once with the closed stream's error. A session re-dials
at most four times; after that, its calls fail at once with the original error
followed by `session not re-opened: re-dial limit 4 reached`. The call that
gave up its write, and any call still waiting on that stream, keep their
original error (for example `i/o timeout`) in their attempts and raw evidence.
A stream the daemon closed or corrupted is never re-dialed. `session_redials`
lists each session that re-dialed: its role (`editor` or `prober`), its editor
number or the edit ordinal that opened it, its re-dials, the re-dials that
failed, and whether it reached the limit. The list is absent when no session
re-dialed. Re-dialing ends with the measured workload, so the restore batch
and the closing receipts run without it. A re-opened stream is a new daemon
session, so a subscription made on the old one is not renewed. Reader sessions,
sessions the restart cell reopens, and the sessions of other scenarios do not
re-dial: one given-up write closes them for good.

Re-dials are recorded per call. A call that re-opens its session, or waits
for another call's re-dial, carries `redialed: true` and its re-dial time
`redial_ns` in its attempt and in its raw `rpc` evidence row: the wait, the
old reader's exit, the dial, handshake and initialize, and any back-off after
a failed re-dial. That time is inside the call's `duration_ms`. `redial_ns` is
absent when it measured zero, which a re-dial quicker than the clock's
resolution can, so `redialed` alone says that a re-dial happened. An edit
record counts its calls that re-dialed in `redialed_calls` and sums their time
in `redial_ns`, which is inside its `t_ack_ms`, `t_readback_ms` and probe
timings, and each `session_redials` row counts the edit records it marked in
`affected_records`. A call on an open stream, and a call refused without a
re-dial, carries neither.

A full gate record may use outcome `proven_superseded` only in an admitted
shared physical worktree. Its optional `superseded_receipt` joins the latest
terminal receipt status (receipt, mutation, RPC, generation and publication
identity) to one exact owned daemon-log observation of a covered completion
without acceptance. Both raw evidence references and hashes remain in the
proof. The original accounting error, refusal and unavailable P/B windows stay
visible; no zero timing is substituted, and the outcome has its own count.
ACK and edit/read correctness, output modes, resources and the full offered
denominator remain required. Accepted attempts, separate checkouts and missing,
ambiguous or capped evidence keep their strict requirements. This additive
report/checker classification does not rewrite historical failed reports.

The `qualified_functional_unavailable_timings` outcome certifies functional
completion with explicitly unavailable original indexing timing. A later applied
generation qualifies only with the original edit's immutable returned,
no-accepted-witness refusal and affirmative absence of a winner, P/B and
read-assisted proof. The report preserves the original accounting state and
reasons. Settlement still requires each assigned post-ACK witness, all
functional and fresh-tier checks, and complete evidence within the capture cap.

Standalone `--edit-gate-modes` runs may opt into `--lossless-edit-probe-evidence`.
The `lossless-rpc-payload-v2` JSONL encodes response bytes with their original
length and SHA-256, using base64, gzip, exact backward references, or 16 KiB
dictionary chunks. Predecessors are scoped to one edit and bounded at 4 MiB
and 128 keys. All accepted events and metadata count toward the per-edit
encoded cap, which is 64 MiB in these lossless gate-mode runs and 16 MiB in
every other run. The legacy logical JSONL size is reported separately.
The live oracles still consume the original response bytes.

`--edit-probe-raw-limit-mib N` sets the per-edit cap explicitly for any
edit-and-probe run, from 16 to 256 MiB; it never lowers the 16 MiB default.
One encoded row is still bounded at 16 MiB under any cap. Each record reports
its cap as `evidence_limit_bytes` next to `evidence_bytes`. A spool that would
exceed its cap keeps the rows accepted before the refused one; the record
becomes `harness_evidence_incomplete` (counted in the summary outcomes), and
its error names the refused row and `limit_bytes`. A larger cap also means a
larger worst-case spool: 100 edits at 64 MiB can take 6.4 GB of scratch.

Outside gate mode, TOON deletion and signature-change probes share half the
per-edit encoded cap equally among their background oracles. An oracle that
reaches its share finishes the current poll and records
`oracle_budget_reached`. Its first-correct time stays unavailable if no prior
poll proved correctness. Other oracles and receipt collection can continue.

A native delete waiting for its paired create splits its oracle allowance
between calls before and after the delete. A probe that uses its pre-write
allowance records `oracle_budget_paused` and resumes after the native write
succeeds. Only calls sent after the delete can establish first-correct time
in these TOON cells.

In every standalone edit-and-probe run, once an oracle's first-correct time is
recorded and the receipt has reported the graph terminal, a background probe
whose one successful attempt returns exactly the bytes of that oracle's
previous correct answer is folded: instead of its `rpc`, `logical_call` and
`probe` rows the spool keeps one `repeat_fold` row per run of identical
answers, with the count, the answer's SHA-256 and size, its output mode and
freshness claim, and the first and last wire IDs and times. A run ends at the
first answer that differs, fails, is pending or is not correct, and that
answer is kept in full. `evidence_folded_repeat_calls` counts folded calls per
record. Immediate readbacks, the edit ACK, receipt status, CLI probes, relation
consumer probes and paired runs are never folded, and the record, attempts,
output-mode counts and stale checks still observe every call. Folding applies
under every per-edit cap; a long accounting wait after every oracle settled
no longer fills it with repeats.

`--edit-repos 6 --edit-agents 6 --agents 0 --worktrees 0` selects exactly
six distinct pinned repositories. Source checkouts that share one Git common
directory count as one repository. For linked views of one pinned primary,
use `--edit-repos 1 --worktrees 3 --edit-agents 4 --agents 0`; linked counts
3, 7 and 15 give 4, 8 and 16 total checkouts. These routed cells require 100
global offered edits, at least one fixed editor per checkout, and ordinary Go
`add_intrafile_call` / `edit.file` / JSON fixtures. Pure readers, native and
lifecycle senders, moves and other output/tool/language cells are explicitly
unsupported for routed runs; their existing singleton cells remain separate.

The plan pins every route's logical repository, checkout identity, commit,
file and callee. A fixed editor, its immediate readbacks, and each edit's
independent prober and receipt query stay on that checkout's cwd. Linked
checkouts require their own exact public view admission even though their
repository prefix is shared. Linked edit records retain that admitted checkout
ID; a missing or different receipt checkout ID cannot supply terminal graph
or accounting evidence. Each route restores its admitted original bytes
through its own editor and transaction after mutation outcomes settle. A
checkout whose bytes already equal its admitted original gets no write, and
its restore row records `"unchanged": true`. If the product refused every edit
on a route before admission, each record carrying `not_admitted` and no
receipt, yet the checkout's bytes moved, the byte-guarded rewrite still runs
and the row records `"not_admitted_but_changed": true`. That flag is recorded
evidence, not a failure. The source repositories stay read-only. Route steps
preserve the original merged editor arrival stream and global marker/mutation
IDs; a route with no offered ordinal is not silently given an extra edit.
Implementation and fixture tests do not establish a completed live or
reference campaign.

A linked full ACK returns before its checkout's queued publication, and its
receipt counts that wait as one not-applicable `reindex_wait` lap. The A check
credits that counted lap, as it does for a local ACK, only when the ACK still
reports `reindex_pending` and both its view and its receipt name the route's
admitted checkout, for the same mutation, receipt, commit and bytes. A primary
full ACK must still measure its wait.

`--edit-wait-cochange` adds one setup step to the six-repository,
six-editor cell, under either `--edit-ack` policy. The daemon's startup
co-change mine runs once per process and commits graph writes after
enrichment. After the first root's source preflight and before any analysis
gate, the run reads public `analyze` `co_change` for that root's pinned file.
The facade never starts a new mine. While the reply reports
`mining_in_progress`, the run waits five seconds and reads again inside the
warm budget. A wrong target, an invalid collection or mining status, a
failed mine or an expired budget fails setup before any offer. The last
bounded reply is kept as `<label>.cochange_setup` and the wait as the
`cochange_setup_seconds` metric. The choice is part of the workload identity.

The six-repository, six-editor report adds `physical_topology_gate_wait_ms`
and `physical_resolve_mutex_wait_ms` summary measures for accepted physical
patches bound to the offered receipts. A patch serving multiple receipts
contributes once. Phase metrics count edits without a physical binding and
the summary censors missing or conflicting waits for bound patches.
Resolve-mutex wait is part of the resolve lap and is never added to it.
The separate `foreign-impact` command records read-side impact waits.

A `product_deadline` record keeps its outcome and adds `deadline_reason`, what
the receipt loop still awaited when the edit's own context expired, from its
latest evaluated status: `immediate_readbacks_outstanding`,
`receipt_status_unobserved`, `graph_not_terminal`, `oracles_not_correct`,
`post_ack_coverage_outstanding`, `qualified_tiers_not_fresh`, or
`accounting_non_terminal` when the graph was terminal and fresh, every oracle
was first-correct and every assigned post-ACK witness was present, so only the
required accounting was outstanding. Unchanged accounting ends that wait
after eight status cycles (see the status-cycle bound below), so this
reason means the accounting was still changing, or the deadline came first.
Relocation and batch cells have no reason. An edit that ended on a typed
checkout refusal it could not re-send in time has the refusal code instead
(see below). `t_graph_terminal_ms` is the
client time from edit send to the first own status reply that reported the
graph terminal. `busy_refusals` counts
dispatcher busy refusals (`-32002`) by call purpose (`oracle:<name>`, `status`,
`readback:<kind>`, `edit`). The summary adds `deadline_reasons` and
`busy_refusals` totals. None of these changes an outcome, an error or a client
time.

An edit refused before admission while its linked checkout is still routing,
or because the checkout's selected route moved, is re-sent with the same
mutation id. Only two product texts qualify: `view_building: checkout "<id>"
is not fully routed yet`, and the `view_read_only` admission refusal
(`checkout mutation was not admitted; no files were changed: ...`) whose cause
is the selected route moving. Any other wording, a second content item, or
another JSON-RPC code stays terminal, and so does the admission refusal for a
checkout whose disk changed. The product waits for the route before it
refuses, so one refusal can take most of its tool deadline. A re-send is made
only when the time left before the call's deadline exceeds the refused
attempt's own time plus the longest backoff wait. Otherwise the call ends on
the product's refusal: the phase attempt stays an error with that text, and
the record ends as `product_deadline` with the refusal code (`view_building`
or `view_read_only`) as `deadline_reason`. There is no other per-record retry
cap. The post-run restore batch follows the same rule within its own
deadline. `edit_refusal_retries` counts the edit call's re-sends after a
retryable typed refusal, by code: the wire `error_code` (such as
`repo_loading`), else the code that leads a plain-text tool error. Busy
re-sends stay in `busy_refusals`, and other calls' re-sends are not counted.
`resent_edit_replayed: true` marks a re-sent edit whose acknowledgement said
`replayed: true`: the mutation ledger answered from an earlier attempt that
committed, although that attempt's reply refused the edit. It changes no
outcome.

An edit record adds `not_admitted` when its logical call ended without the
product admitting any attempt. It names the refusal that ended the call:
- `view_read_only`: the checkout or byte admission refusal, whose text states
  that no files were changed;
- `view_building`: the session checkout gate's refusal of a checkout that is
  not fully routed yet, which comes before any handler runs;
- `server_busy`, or a retryable refusal's code such as `repo_loading`: the
  deadline ended during the backoff after that refusal, with no further
  request sent.

Every earlier attempt must be a busy or retryable refusal, which LOAD already
re-sends as not admitted. The exact texts are in
`edit_probe_refusal_text.go`; any other wording leaves the field absent. So do
a request still without a reply at the deadline, a tool deadline that
abandoned running work, and a busy reply whose delivery is unknown: each may
hide a write. The field does not change an outcome, an error or a client time.

`edit_sender` selects a native or lifecycle traffic cell; without it every plan
is unchanged, and paired runs refuse it. A native write goes around MCP, so its
record has no ACK, receipt, phases or derived time (each unavailable with its
reason) and accounting `not_applicable_native_write`. It keeps its own write
window and the file's size, mtime and inode before and after. Its immediate file
readback gates `t_readback_ms`, graph-backed readbacks are kept as
`observation_only`, and it completes once every probe is first-correct inside
the deadline. The daemon learns of a native write only through its watcher, so
a fresh claim after one is counted unassessed rather than stale. Native writes
touch only the registered fixture file, or the step's own created file.

- `shell_after_tool` (100 edits, one editor, `edit.file` call addition): even
  ordinals are MCP edits; odd ordinals insert their own marker with an in-place
  truncate-and-write at their due time or the preceding tool edit's own ACK,
  whichever is later. A tool edit without its own ACK makes the shell write an
  explicit dependency failure, and nothing is written.
- `editor_save` (one editor, rename fixture through `edit.file`): the fixture
  predeclares placeholders `GortexEditProbe<seed>P<ordinal>`, exactly the
  marker's length. Each save writes same-size bytes to a temporary file beside
  the fixture and renames it over the file; the placeholder must become absent.
- `create_delete` (100 edits, root-level Go fixture with pinned
  `edit_initial_content`, JSON or TOON): even ordinals create
  `gortex_edit_probe_<marker>.go` in the fixture's package, calling the
  fixture's callee; odd ordinals delete that file once every probe of its create
  was first-correct. A delete's probes start at its own activation, so an
  absence answer sent before its create completed is not applicable to it.
  Deletion is proved by the exact scoped not-found refusal and complete
  search, text and caller collections; a missing file's summary, editing
  context and call chain have no pinned contract and are not probed.
  Created files still present are removed by one timed restore batch.
  TypeScript and Python create/delete are not implemented: a gap, not an
  inapplicable cell.
- `hot_file` (100 edits, `--edit-agents 2`, `edit.file` call addition): MCP
  traffic in which both editors send each pair of edits to the one file at the
  same due time, taken from the single-editor stream. A lost write leaves its
  marker invisible and is a measured failure.
- `restart` (`--edit-count 1`, one editor, no readers, JSON `edit.file` call
  addition): the edit ACK waits for its graph receipt, so the cell does not
  wait for it. While the ACK is outstanding, the edit's status is polled by its
  `mutation_id` every 5 ms; once the bytes are committed and the receipt is not
  yet terminal, the harness stops waiting for the ACK and kills the owned
  daemon. `t_ack_ms` is then unavailable and the abandoned call is counted
  censored, not as an error. An ACK that returns first leaves one status read
  just before the kill to decide: a receipt already terminal there qualifies
  the record `receipt terminal before kill` and it fails. The daemon is
  restarted on the same store and awaited until ready, and the editor and
  prober sessions are reopened. Probes pause during the downtime. First-correct
  times come only from the restarted daemon, from send and from ready, and
  answers before the kill are kept apart. The status after the restart is
  recorded verbatim, the committed marker must be on disk, and the interrupted
  receipt reports no phases, accounting or derived time. The run-level receipt
  after the workload is taken on the reopened editor. Process counters cover
  the pre-kill daemon only.

Each edit-and-probe report names its `role`. A standalone run is the candidate
unless `--edit-probe-role baseline` is given; the paired command assigns roles
by build order and refuses the flag. A candidate still fails any record whose
accounting does not reach a terminal state; a typed terminal unavailable state
(`terminal_unavailable_background`, `terminal_partial_physical`,
`terminal_unavailable_shared_owner`) is disclosed in the summary censuses and
does not fail the record. Only required accounting that never became terminal
(the status-cycle bound, a deadline or a malformed receipt) is the record error
`A/P/B accounting not terminal: <reasons>`. A record that ended
`terminal_unavailable_background` carries `accounting.background_refusal`
(the receipt's typed `reason`, `binding_predicate`, `background_stage`,
`accepted_attempt_stage`, `requested_generation` and
`last_observed_generation`); `summary.accounting_states` counts records per
accounting state and `summary.accounting_unavailable` counts those refusals per
`reason|binding_predicate`. The coalesced, functional-unavailable and
superseded qualifiers still rewrite a record whose only shortfall is its
accounting to their own outcome, and never one with any other error. Every record carries `phases_ms` for each ACK and
patch lap the daemon names, taken from the record's own latest receipt status
(the per-file observation status for batches). A build without `phases_ms`
reports each lap unavailable with that reason, a producer null keeps the
producer's phase state as its reason, and a relocation keeps its per-file move
accounting instead. Missing laps are never zero.

Records also carry client times from edit send: `t_readback_ms` (the agent has
its edit back once every required immediate readback kind has answered exactly
and correctly on its own session; for a pending linked kind that is its first
exact correct reply, otherwise the immediate reply itself), `t_file_graph_ms` (source, summary, editing
context and old-source absence), `t_relations_ms` (callers and call chain) and
`t_search_ms` (symbol and text search). A group time is its slowest member's
first-correct time; any member that never answered correctly leaves the group
unavailable. `t_derived_ms` is daemon-clock time from receipt origin to
`patch_derived_finished` in the record's own terminal publication timeline,
because no probe observes the derived step; it is not additive with client
times and stays unavailable for coalesced receipts and relocations.

Beside the client times, each record carries `tier_after_commit_ms`, copied
from the last receipt status the record observed: the daemon's milliseconds
from the disk commit to the `file_graph`, `relations` and `derived`
publication, on its monotonic clock. A tier the daemon had not published by
that status is `null`. The key is absent when the daemon or the receipt reports
no figure, and on records that do not run the single-receipt loop: native
writes, batches, relocations, `edit_expect: "refusal"` cells, the restart cell,
and the `--search-readback-acceptance` and `--edit-ack-readback-only` profiles,
which end each edit after its immediate readbacks. A malformed figure on the
last decoded status is a record error. The client times keep their meaning:
`t_relations_ms` is still the client relation time, and the daemon figure is
reported beside it, not instead of it.

Each immediate readback also carries a typed `disposition` that explains its
result without changing it: `answer` (the reply's freshness state, reason and
completeness, and its node count, when the reply has them), `typed_refusal`
(the structured `error_code`, `retriable`, `retry_scope` and `reason`),
`untyped_tool_error`, `rpc_error` (numeric code, with the dispatcher's outcome
and retryable flag when present), `deadline`, `transport_error`,
`undecodable_answer` or `expected_absence`. Every disposition, tool errors
included, also carries the reply's `_meta.freshness` rider when the product
sent one: `requested_view`, `actual_view`, `exact`, `fallback_reason` and
`freshness_scope`; an absent rider field stays absent. A typed read-only
`projection_superseded` summary refusal adds the daemon's bounded projection
predicate, which the daemon emits only under its refusal-evidence opt-in;
otherwise the predicate is `unavailable`. `concurrent_same_file_commits` lists
the other edits of the same file whose edit RPC overlapped the readback's wire
window, with their ACK `commit_seq`, receipt and whether that ACK returned
inside the window; `none_observed` and `unavailable` stay distinct. Neither
field changes `correct`: a truthful pending reply without the edited
definition and wrong content both remain incorrect, but they are no longer
indistinguishable. Only the linked pending rule above reads the rider to keep
a labelled fallback reply from being a record error.

The report `summary` covers the complete offered denominator: outcome counts
and, for every per-record time, each readback, each `phases_ms` lap and each
oracle's first-correct time, nearest-rank p50/p95/p99/max with percentile
bootstrap 95% intervals (2000 resamples, seeded from the plan seed and the
measure name). A value missing from a record that did not complete (deadline,
run end or failure) is `censored`: the record ranks above every observed value,
so a quantile or interval bound whose nearest rank falls among censored records
is unavailable rather than understated. A value missing from a completed record
(a native write's ACK, a coalesced receipt's derived time), or a measure the
record does not carry, is `not_applicable`. When any record carries
`tier_after_commit_ms`, the summary adds `tier_after_commit_ms.file_graph`,
`.relations` and `.derived` beside the client measures. A tier that is `null`
on a record's final status had not been published yet, so it is censored even
for a completed edit; a completed record without the figure does not apply.
An interval needs at least 2, 20 or 100 ranked records for p50, p95 or p99 and
is unavailable below that. Nothing is sampled as zero. `readback_ms.<kind>` is
the immediate attempt's latency; a pending kind's exact re-read row is not
ranked there. `summary.readback_pending.<kind>`, present when any record had a
pending linked readback, counts those records (`count`) and their `rereads`
and ranks `first_exact_ms` the same way; a pending record that never answered
exactly is censored.

Beside `stats_before` and `stats_after`, every edit-and-probe report carries
`projection_before` and `projection_after`: the live
`pending_projection.projection_divergence` counter from `gortex://index-health`,
with the raw `pending_projection` section, the wire ID and the observation
time. Each bookend is one five-second `resources/read` on the run-level editor
connection, before the edit origin and after every edit has ended, never
between an ACK and its immediate readbacks. A daemon that has not yet done any
projection work omits the section, so a missing or null section, a missing or
malformed count, or a failed call stays unavailable with its reason; it is
never reported as zero. A report written before this field existed has no
bookends, which is also unavailable evidence.

`--agents R` (0 to 32) adds pure readers on their own sessions, running the
ordinary reading plan with agent pacing. With readers, the phase opens with a
30 second no-edit window before the edit origin; the offered edit schedule,
relative to that origin, is unchanged, and the run budget includes the window.
Each read is classed when it is issued: `no_edit_baseline` before the origin,
`under_edit` while any sent edit's receipt is pending, otherwise
`between_edits`. A sent edit is pending until the harness first observes its
receipt terminal; an edit without one to observe (a failed edit, or a native
write) stays pending until its loop ends. An edit sent while a read is in
flight does not reclass it, so a read can straddle an edit's start by up to its
own latency. The report's `reads` table gives, per operation and
class, calls, busy refusals, errors, censored calls and the latency quantiles
of successful calls, in which calls cut off by their deadline or the run end
rank as censored; busy and failed calls are not applicable. Paired runs refuse
readers.

The report retains raw call identities, independent ACK/physical/requested
background accounting, and missing evidence. RPC return timestamps delimit
latency; raw JSONL persistence runs on owned per-edit writers with separately
reported encoding/write overhead. The raw budget is 16 MiB per edit by default
(64 MiB in lossless gate-mode runs, see above), shared by accepted pending and
in-flight bytes. One wake signal
coalesces small-row bursts without a separate message-count refusal. Exhaustion or persistence failure is
`harness_evidence_incomplete`, never product failure or a successful check.
Reference inputs require a reviewed evidence budget before execution. One timed
public batch restores the file after the measurement window; unknown/pending
mutations prevent that cleanup rewrite. A record with `not_admitted` and no
receipt is a known no-mutation outcome and does not block it. When the source
bytes, and a move's destination bytes, already equal their originals, no write
is sent, since the product refuses a rewrite of identical bytes; the restore
records `{"status":"unchanged","write_sent":false}`. The native paired path
uses the same cell machinery; other cells and reference acceptance remain
separate gates.
An owner-matching immutable physical return with explicitly missing or invalid
deep laps ends that edit as failed coverage once its graph and read evidence
have arrived. Receipt terminality alone still waits for late physical evidence.
A complete native duplicate P keeps collecting until independent publisher R
and requested-background B arrive; absent late evidence is not terminal proof
of missing work. A validated immutable R phase failure can end failed coverage.
An original-publication-bound `requested_background_unavailable` is also
terminal failed coverage, not a measured zero or a successful accounting check.
Unknown or foreign diagnostics do not stop late-evidence collection.

The single-edit receipt loop and the one-file and multi-file `edit.batch`
collectors bound all of these waits. Once the graph is fresh, every
first-correct time is measured and any assigned post-ACK coverage is in, each
stops after eight consecutive status cycles with unchanged accounting, about
0.25 to 0.5 s. The bound applies to any accounting that is not yet terminal:
a native duplicate P without its publisher R, late P or B evidence, and
unknown or foreign diagnostics. The accounting stays unavailable, with a
reason naming the stop, and the record keeps its evidence instead of filling
the per-edit cap. Evidence that would arrive later is not awaited, so that
edit reports an accounting gap, never a passing check. A change in the
accounting restarts the count; a missing first-correct time, a graph that is
not yet fresh, outstanding post-ACK coverage, or a qualified functional
candidate waiting for its live tiers resets it; a cycle whose status read
fails neither counts nor resets it. That includes a multi-file cycle in which
one member's status read fails; the member is still recorded as missing.

Before that cleanup rewrite, the restore reads once more each receipt that was
not graph-terminal when its edit's deadline ended (batch, move, native-write
and restart records keep their own evidence). The reads run concurrently, each
on its edit's fixed editor session (on a routed run, the session the restore
writes that checkout through), inside the restore's deadline and the 20 s
per-read budget (never longer than `--deadline`). The prober session is not
reused: a probe canceled mid-write when its edit ended closes that session.
The record keeps the answer as `post_workload_receipt`: `state` (`terminal`,
`pending` or `unavailable`), `reason`, `graph_status`, `mutation_tiers`,
`attempts` and `poll_ms`. A terminal answer that names the edit's own
mutation, and on a linked route its admitted checkout, lets the restore past
that record. A pending answer, one for another checkout or mutation, one that
is not a JSON object, an RPC error, or no answer before the restore deadline
keeps the rewrite blocked as unknown. The answer is post-workload evidence: the
record's outcome, errors, `graph_terminal`, `mutation_tiers` and client times
keep what the workload observed.

Requested B supports ordered native timer handoffs only when each previous
timer's actual `Stop` succeeds before its callback starts. Watcher, path and
actual generation bind each handoff; generation gaps never infer event counts.
Repeated native arm, quiet, stop and coalescing-control intervals accumulate
into fixed named scalars, without interval history. A callback that already ran,
an observed successor or retry/backoff remains unsupported, with its first
actual immutable invalidation reason retained. Later events cannot erase an
already accepted historical B window. Such a diagnostic may end collection
before other late evidence arrives; it does not prove that evidence stays
unavailable forever.

`mutation_status` can separately expose `read_assisted_publication` when an
already-needed read repair executes for the exact pending committed bytes.
Its monotonic window covers the actual coordinator execution, with that
drain's owner generation and bounded reader admission causes. A reused wire ID
is not a unique publisher identity. This window can overlap the original
receipt's quiet wait; it is not added to A, B or a later no-op watcher P.
Its own `phase_accounting` measures the actual gate, parse, apply, search,
resolve, mtimes, derived and optional analysis operations, with an online
`repair_control` interval around them. The harness validates that independent
integer partition before accepting it as publisher deep coverage; the no-op
P's unexecuted deep values remain null, never retroactively filled from R.
R's internal `requested_receipt` matches the original `publication_phases.key`
and requested ticket, not the public commit `receipt`, caller `mutation_id` or
coalesced physical winner. The relationship to additive requested-background
accounting remains unavailable. Missing, failed, broad, evicted, rebound or content-mismatched
observations do not supply that evidence. Fresh same-byte inert validation
does not claim the publication performed by an earlier operation. One observed
independent partition does not establish the 100-edit accounting, paired
no-regression, reference or larger language/tool/native acceptance gates.
R is retained only by the existing bounded mutation ledger. Evicting the
original publication recorder's index entry does not erase an accepted ledger
observation or make canonical P/B available; ledger eviction clears R, and a
freshness rebind refuses the old relation. Earlier returned snapshots remain
immutable.

Edit scenarios require at least one editor; zero total or negative counts are
rejected. Zero pure readers are allowed only for `edit`/`many-edit`; `all` needs
both populations, and other scenarios need at least one reader. Inactive editor
counts may be zero outside edit scenarios. The floor still permits at most four
total active agents (for example, zero readers plus four combined editors, or
two plus two). `saturation` is an explicit closed-loop opt-in. Both profiles back
off on busy refusal `-32002`: 50, 100, 200, 400, 800 ms, then at most 1 second.
Busy refusals never cause an immediate retry loop. Edit-probe calls use the
same schedule plus up to half again as jitter, also before re-sending after a
retryable typed refusal (see `edit_refusal_retries`).

Sustained reading uses ten operations: search symbols/text; read source/file/
editing_context/summary; relations callers/usages; explore context; change
impact. It omits terminal localization and mutually exclusive audits. Each
load agent owns its session. The sweep instead preopens one independent session
per operation, before timing, so one terminal localization cannot invalidate
another tool's probe. Its two expensive analyses also occupy different bursts.
Both the actual operation subset and session model are recorded and compared.
The sweep defaults to 15 repetitions per operation and a separate explicit
10-minute `--sweep-duration` budget. `--sweep-repetitions 1` is available for
short wire smoke tests. Each localization repetition starts a new logical task;
session creation is excluded from call timing. Every failed/censored repetition
is retained, and the repetition count/budget are part of the workload hash.

The typed workload records scenario, reader/editor counts, linked checkouts,
duration, product deadline, seed, profile and normalized operation plans.
Absolute clone paths and binary revisions are excluded from its hash. Attempts
retain agent/step/burst slot/request hashes, errors, refusals, and censoring.
Retries contribute to logical successful-call latency, including backoff;
think time contributes to the phase throughput denominator.

The 21-operation benchmark contract is:

| Domain | Operations |
| --- | --- |
| search | symbols, text, files |
| read | source, file, editing_context, summary |
| relations | callers, usages, dependents, implementations |
| explore | context, outline, localize |
| change | impact, verify, tests, detect |
| trace | call_chain |
| analyze | hotspots, dead_code |

The sweep inventories advertised operations, marks other operations
`outside_scope`, and records missing benchmark operations explicitly. It does
not claim to exercise every administrative, provider, forge or mutation API.
`relations.dependents` carries a symbol selector. `change.verify` carries the
source-backed symbol ID plus the manifest's proposed signature in canonical
`source.changes`; these handlers do not accept ignored file/symbol selectors.
The two mutually exclusive analyses run in different deterministic sweep bursts.
The ordinary concurrent reading workload retains analysis refusals as errors.
Missing, unsupported or failed benchmark operations prevent a complete sweep.

Steady phases require both queryable and enriched readiness, source-backed
per-root target checks, and a current analysis consumer followed by the public
`gortex://communities` durable-generation receipt. Enrichment is not analysis
publication. Cold startup polls readiness while the boot-time configured repos
index; queryability and enrichment are separate observed upper bounds with a
recorded polling interval. Older daemons without `loaded_roots` retain their
legacy receipt and must still pass source-backed per-root checks.

## Guarded batch admission

`batch-admission` measures one public `edit.batch` per MCP session on real
linked worktrees. It has its own report, not an agent-loop or edit-probe score.
It needs no manifest. Build the harness **once** from a clean, pinned revision.
Use that executable with two unmodified product builds: A (the approved recovery
base, or its landed revision) and B (the candidate). The harness records both
executables' SHA-256, Git revision, Go version and CGO setting. Use `--git-sha`
(product) or `--harness-sha` only to supply a missing VCS stamp. Dirty stamps
and contradictory revisions are rejected.

Example on Linux, with the two products already in `/private/bin`:

```sh
go build -trimpath -buildvcs=true -o /private/bin/load ./bench/load
scratch=/private/batch-results
mkdir -p "$scratch"
batch() {
  product=$1; shift
  /private/bin/load batch-admission --binary "/private/bin/$product" \
    --scratch "$scratch" --hardware "$(lscpu | grep 'Model name'); $(grep MemTotal /proc/meminfo); $(findmnt -no SOURCE -T "$scratch")" \
    --filesystem "$(findmnt -no FSTYPE,SOURCE -T "$scratch")" \
    --affinity "$(grep Cpus_allowed_list /proc/self/status)" \
    --edit-ack local --setup-timeout 2m --deadline 45s --call-timeout 12s --poll 25ms "$@"
}
# Warm the host cache for each arm. Discard these two reports.
for product in gortex-A gortex-B; do
  batch "$product" --agents 1 --files 1 --topology independent --state first
done
# Alternate ABBA and BAAB. Each invocation prints its report path on stderr.
for product in gortex-A gortex-B gortex-B gortex-A gortex-B gortex-A gortex-A gortex-B; do
  batch "$product"
done
```

Run the same blocks with `batch "$product" --routed` to explicitly require
`graph.syntax` (routed v1 control). Keep the primary `run --scenario edit`,
linked read `worktree-startup` and single-file `agent-loop --edit-step file`
controls separate. Repeat blocks with the same hardware, affinity, storage,
ACK policy (`local` or `full`) and deadlines. Pool individual observations by
product, matrix cell and observed starting route, retaining failures and
reporting sample counts. Don't take percentiles of run means. With nearest-rank
percentiles, p95 is the maximum below 20 samples and p99 below 100. Label tmpfs
separately. Also run native Windows disk-backed blocks for the no-stamp path;
for example, in PowerShell with clean native binaries on C: and NTFS scratch:

```powershell
$cpu = (Get-CimInstance Win32_Processor).Name
$ram = (Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory
$mask = (Get-Process -Id $PID).ProcessorAffinity
function Invoke-Batch($arm) {
  C:\private\bin\load.exe batch-admission --binary "C:\private\bin\gortex-$arm.exe" `
    --scratch C:\private\batch-results --filesystem 'NTFS disk C:' `
    --hardware "$cpu; $ram bytes RAM; disk C:" --affinity "mask $mask" `
    --edit-ack local --setup-timeout 2m --deadline 45s --call-timeout 12s --poll 25ms @args
}
# Discard the warm-ups, then alternate ABBA and BAAB.
foreach ($arm in 'A','B') {
  Invoke-Batch $arm --agents 1 --files 1 --topology independent --state first
}
foreach ($arm in 'A','B','B','A','B','A','A','B') { Invoke-Batch $arm }
```

Each state (`--state first|active|both`) has 12 cells: 1 or 10 equal-size Go
files × 1, 8 or 32 agents × `shared` or `independent`. Every cell starts a new
private daemon with just the primary, eager activation and a 32-coordinator
limit. Sessions initialize there before worktree creation. After the initial
inventory, the harness samples the registry gauge, adds one link or a separate
link per agent, and waits for the full gauge increase **and** distinct live
checkout IDs at the expected roots. It targets those IDs explicitly. Every
agent owns disjoint files and unique markers even in a shared checkout.
Score edit latency with one worktree per agent. Cells with multiple agents in
a shared checkout have `stress: true`; keep them out of the scored population.

Creation through registration is a separate observed upper bound. First edit
uses no linked graph warmup. The catalog observation immediately before the
burst, its age at each wire send, and already-active misses are recorded; a
route can still change in that gap. Active cells require a published dirty
generation on every link. A failed setup is a cell error, not a zero-latency
sample. There is no publication gate.

`report.json` (schema 2) includes raw status and catalog evidence, the burst's
change in route-wait counters, and summaries by observed starting route. Each cell's
`agent-NN.json` retains requests, replies, wire times and errors. The report
keeps the offered denominator, first-try confirmed commits, refusal reasons,
resends, ambiguous outcomes and timeouts, final failures, unresolved observations
and verified completions. A new cause inside a recognized no-write admission
refusal counts as `unclassified`. The trial keeps the original text in
`unclassified_messages` and backs off before resending within the same deadline.
A physical proof conflict is terminal. Native permission is counted separately;
the harness never uses a native writer. Unknown delivery goes to status, not a
resend. Missing admission permits no write. Only prepared/unknown or
committed/untracked status for the original checkout permits an identical
same-ID replay. There is no restore edit. An explicit `graph_status: superseded`
ends polling. The disk confirmation still counts, but the publication counts
as `superseded_publications`, not a verified completion, timeout or failure.

Use `first_send_to_confirmation` for edit latency: it includes refused attempts,
backoff and status reconciliation. `successful_rpc_to_disk_ack` measures only
the final successful edit RPC. After confirmation, source reads and publication
probes run independently. Report the first exact
source declaration per target separately from ACK to a fresh shared ticket
and an exact indexed marker set. Status-only confirmations do not invent ACK
latencies. Poll times are upper bounds, not daemon completion timestamps.
Verify the after-images and unchanged primary, preserve raw artifacts, and
inspect the status counters for lock waits, hold times and Git activity plus
shared ticket IDs before attributing a regression. The command exits nonzero
on setup errors, incomplete work or failed evidence checks.

Each cell's `burst_metrics` brackets the agents and any concurrent neighbour
edit, excluding setup, idle edits and shutdown. Store and WAL sizes are reported
at both endpoints (`start_store_bytes`, `end_store_bytes`, `start_wal_bytes`,
`end_wal_bytes`) and as peaks over those samples and 500 ms polls. In first-edit
cells, indexing the new worktrees can still contribute writes during the burst.
Daemon write deltas are process-wide, not just database writes: Linux reports
`diskio_written_bytes` and `syscall_written_bytes`, macOS reports
`diskio_written_bytes` and `logical_written_bytes`. Unavailable metrics have a
null value and a reason.

The cell’s `burst_requests` counts agent attempts by kind, including `status`,
`read.source`, `search_symbols` and the optional `lane.status` watcher. It
separates unsent MCP attempts, dispatcher busy or tool refusals, other call
failures and successful source answers that didn't match yet (`not_exact`).
These are request counts, not evidence that an edit is safe to repeat.

`--neighbour` adds one more linked checkout with one agent that makes
single-file edits (`edit.file`) while the batches run, each after the last one
is in the index, and five more on the idle daemon afterwards. The cell's
`neighbour` block has the disk ACK, exact read-back and publication times of
both phases. Its own `burst_requests` and `idle_requests` keep neighbour traffic
separate from the batch agents. Its markers start with `Neighbour`.
The lane watcher uses `--poll` (default 25 ms), like status and read-back
polling. For each observed build-lane hold, `held_ms` is the last value seen
and `at_most_ms` adds the time to the next sample. The extra checkout needs a
coordinator slot, so 32
independent agents can't have a neighbour. The sampling and the extra edits are
load of their own; don't pool these cells with runs without the option.

## Agent development loop

```sh
go run -trimpath ./bench/load agent-loop --binary /private/bin/gortex --scratch /private/results
```

Each cell starts a private daemon and one linked checkout. **1, 4, 8 and 32**
concurrent MCP sessions edit distinct files, first in independent Go packages,
then with a shared pricing helper and caller. Use `--agents 4 --topology shared
--loops 2` for a smaller run. `--edit-step symbol` makes each loop's edit through
`edit.symbol` instead of `edit.file`, and `--edit-ack local|full` sets the
private daemon's `edit.ack` policy (omitted, the product default applies). Fixture generation, boot and exact worktree admission
are outside the measured workflow. All cells retain their repositories, stores,
logs and raw replies under `--scratch`.

Each agent explores once, then repeats editing context → impact → guarded edit →
immediate symbol source → unstaged change detection → affected tests → diff review.
`gortex_only_percent` counts offered loops that finish all required steps without
native tools. Impact must prove the expected direct callers, and test discovery
must find the fixture test. Change detection checks symbol membership in the
cumulative unstaged diff, not which edit introduced it. Source and diff review
must show the entire updated declaration, even in a capped diff. A partial risk
walk (`review.diff_context` with `complete: false`) does not invalidate it.

When the checkout advances during a graph read, the reply can name the right
worktree but still be inexact. For editing context, impact, change detection,
affected tests and diff review, the loop polls within the original deadline
when both the envelope and body mark that checkout pending with
`view_building`. On these five steps, `source_state: pending` alone does not
trigger a poll. The loop checks graph status and answer freshness instead.
After a pending graph reply or publication refusal, recovery requires exact
evidence in both records and a correct answer. If either record supplies a
checkout incarnation, both must agree. The first observed incarnation must
match on recovery; generations may advance. This never authorizes another edit.

This changes when the loop uses native fallback and thus which later requests
it makes. Compare product builds with the **same agent-loop harness revision**;
do not pool or directly compare scores across this change.

First-response accuracy counts only the first try of each logical step.
An otherwise correct first reply scores `wrong_view` if only one record
supplies `checkout_incarnation` or the two values disagree.

A checkout still routing or a route moved before admission permits resending
the same edit. Dispatcher busy replies permit resending a read or edit only
with explicit non-delivery. Resends use bounded backoff within the original
`--deadline`; an edit stops if another attempt as slow as the refusal plus
backoff would not fit. Only a confirmed no-write refusal permits a native
edit against the verified predecessor. Ambiguous writes are reconciled on
disk, never replayed. A failed fallback leaves the loop incomplete. Product
misses remain in the report; setup, cancellation, daemon crashes, forced
shutdown and artifact failures fail the command.

`report.json` and stdout contain per-cell metrics and per-loop outcomes.
`attempts.jsonl` retains individual attempts. `route_moved_refusals` counts
replies; `edits_with_route_moved`, `route_moved_edits_resent` and
`route_moved_edits_recovered` count distinct edits. Recovery means an ACK
after resending, not necessarily Gortex-only completion of the whole loop.

ACK latency ends at the first correct `read.source` response, including exact
projected source while relationships are pending. It includes RPC time and
retry waits (`--poll` defaults to 50 ms for pending or stale reads). Each
acknowledged edit reports source tries, RPC time and wait time. Percentiles
exclude ACKs without a usable read; `ack_to_semantic_censored` counts them.

Token counts cover MCP response text including retries and notes, not prompts
or native tools. `tokens_per_completed_loop` includes recovered loops;
`tokens_per_gortex_only_loop` excludes them. Unrelated publication time is a
lower bound: reported barrier waits and actual retry delays when the complete
pending list identifies only independent peers. In independent cells it also
counts `view_building` retry delays between an exact view and the next local
edit when a peer acknowledged pending publication after that exact view and
before the blocked request. Missing measurements are not zeros.

## Primary contract freshness

`--scenario contract-freshness` (never part of `all`) measures how long a
contract change in the primary checkout takes to read back fresh. It requires
`--contract-freshness-edits N` (1–200), `--edit-agents 1`, `--worktrees 0` and
one repository; `--agents` (0–16) adds pure readers on the primary checkout
that stop when the witness finishes. The manifest must hold exactly one entry
(a longer one is refused), a Go file whose `edit_template` inserts a top-level
function after its `edit_anchor`.

```sh
go run ./bench/load run --binary /private/bin/gortex \
  --manifest /private/corpus.json --scratch /private/load-artifacts \
  --scenario contract-freshness --agents 0 --edit-agents 1 --worktrees 0 \
  --contract-freshness-edits 40 --duration 900s --deadline 120s
```

Each witness edit `N` sends `edit.file` with the anchor plus one function,
`GortexContractWitnessEN`, that calls
`http.HandleFunc("GET /gortex-contract-witness/GortexContractWitnessEN", ...)`.
That registration mints the provider contract ID
`http::GET::/gortex-contract-witness/GortexContractWitnessEN`, which exists
nowhere else. The reads are `analyze` with `kind: "contracts"`,
`action: "list"`, `type: "http"`, `role: "provider"`, limit 10000 and the
primary repository's actual prefix as `repo`. Both operations are on the
compact surface that published releases also advertise, so a release and a
candidate run identical requests.

Before the first witness edit, inside the warm budget and untimed, the
listing must answer complete: an incomplete-capability refusal or an answer the
product marks pending is retried every 250 ms, and any other refusal fails the
run. That gate is the primary checkout's first contract initialization; its
read count and elapsed time are kept as `gate.contract_freshness_warm`, never
as a witness edit's freshness time.

One read before each edit must lack the ID; a listed ID ends the run as
`identity_preexisting`. After the acknowledgement, reads repeat 250 ms apart
until one lists the ID as a contract `id` (an echo in any other field does not
count) or the `--deadline` budget from the edit's dispatch passes. Each read is
`fresh`, `absent`, `absent_flagged` (the product's own `contract_analysis`
reports it not fresh or not complete), `truncated`, `unparsed`, `error` or
`deadline`. Releases without that self-report only produce `absent`.

`phases[].contract_freshness` keeps every observation and distributions of:

- `fresh_ms`: edit dispatch to the return of the first fresh read. This is the
  comparable figure. A release whose acknowledgement waits for the contract
  refresh and a build whose read waits for it instead spend the same work in
  different calls.
- `fresh_after_ack_ms` and `fresh_read_ms`: the part after the
  acknowledgement, and the fresh read's own latency.
- `acknowledged_ms`: the edit call itself.

`fresh_not_before_ms` is when the last read that still lacked the ID began
(0 when the first read after the acknowledgement was fresh), so the answer
turned fresh between it and `fresh_ms`. A complete phase needs every witness
edit read back fresh. `load delta` compares these distributions like any other
timing row, and prints `contract_outcomes.<outcome>` for every outcome
(`fresh`, `never_fresh`, `phase_censored`, `edit_error`, `baseline_error`,
`identity_preexisting`), zero included, so both arms show the same rows.

## Startup admission

`--scenario startup` (never part of `all`) measures what agents see while a
daemon starts. Every manifest repository is configured; `--worktrees` linked
checkouts of the first one are discovered through it. Probing starts before
the first daemon start, so the window before the socket exists is observed
too. `--seed-store <file>` copies a store (for example one written by an
older schema) into the private run first, which makes the initial boot an
upgrade; the source is only read. `--restarts N` adds N warm restarts. Each
boot lasts until every configured repository is ready and enriched, plus
`--duration`.

Linked worktrees are populated by default. The startup-only
`--startup-no-checkout` option uses real `git worktree add --detach
--no-checkout` worktrees: their Git metadata and pinned HEAD exist, but their
tracked files are absent. Probes still run from the linked cwd; its Read hook
keeps the genuinely absent linked target. The `startup_probe` receipt
records `no_checkout: true` and `linked_hook_file_scope:
"absent_tracked_path_no_indexed_file_coverage"`. Raw hook decisions and
counters remain observations of that absent path and do not prove the
indexed-file hook criterion. This option does not create a coordinator
transition cohort or establish the 24-checkout liveness criterion.

Every second, from the primary, the first linked worktree, and a directory
whose `.gortex.yaml` names a workspace that a private `servers.toml` roster
claims, the probe opens fresh sessions: `initialize` (the instructions
variant is recorded), `search_symbols` and `resources/read
gortex://index-health` on the legacy surface, and `workspace(operation:
"index")` on the compact one. The roster's only server never listens, so a
routed call falls back to the daemon itself. From the same directories it
asks the PreToolUse hook about a native Read every second, and runs `gortex
call search_symbols` through a pipe (from the start) and through a pty
(`script(1)`, once the socket answers), each until its first success in that
boot. Every answer keeps `error_code`, `retryable`, phase, percent, latency,
exit code, and whether any refusal text advises `gortex track` or
`gortex repos reconcile`. A watcher polls the readiness probe every 100 ms
and, for 2 s after the primary registers, the checkout coordinator count.

`startup-probe.jsonl` holds every answer. The phase gate `startup_probe`
counts answers per surface and directory in three windows (no socket,
loading, ready) and records each boot's time to ready and time to first
success. Headline metrics include `startup_repo_not_tracked_before_ready`,
`startup_nonconforming_loading_refusals`, the track-advice and hook-deny
counts, `startup_restart_ready_to_first_ok_p95_ms`,
`startup_restart_time_to_ready_p95_ms`, `startup_initial_time_to_ready_ms`,
`startup_initial_first_ok_ms` and `startup_coordinators_within_2s_min`.
Restart figures are unavailable unless every restart produced them, and
`delta` compares two startup reports like any other.

## Worktree admission during startup

`go run ./bench/load startup-admission` is a separate command, not a
`--scenario`. `--scenario startup` above watches what agents see while a whole
daemon starts. This command asks a narrower question: does a new linked
worktree of a family whose base is already published get exact answers while
an unrelated, larger family is still warming up?

Each trial builds two synthetic families in a fresh temporary directory under
`--scratch`: a small family A and a large family B. It boots a private daemon
and records t0, the later of boot start and A's own base becoming servable. The
trial measures t0 to the first exact answer for A's worktree. That answer must
be a search response bound to the worktree's catalog checkout ID that also
contains the fixture marker. It must arrive before B's base publishes and
before the global build gate opens. Right after it, the trial checks that B is
still unpublished and the gate still closed. After the gate opens, a fresh
worktree is discovered as the settled control.

Two modes cover how A's base comes to exist:

- `--prepare` (the default): an unmeasured preparation boot publishes A's base
  from a separate checkout and must shut down cleanly. The measured boot then
  discovers the worktree fresh, and t0 is boot start.
- `--prepare=false`: A's base is published during the measured boot, and t0 is
  its adoption, read from the catalog.

| Flag | Default | Meaning |
|---|---|---|
| `--binary` | required | Daemon binary under test |
| `--scratch` | required | Artifact root, outside every fixture source |
| `--repeats` | 10 | Isolated trials |
| `--a-files` / `--b-files` | 24 / 6000 | Family A and family B corpus sizes |
| `--functions` / `--calls` | 6 / 3 | Functions per file, callee edges per function |
| `--timeout` | 600s | Wall-clock bound per trial |
| `--hold-min` | 60s | Minimum time B must keep holding startup past t0 |
| `--budget` | 10s | Maximum t0 to first exact answer |
| `--prepare` | true | Publish A's base in a preparation boot |
| `--keep-state` | false | Keep each trial's directory, including the fixtures |

To reproduce the 9,000-file during-startup measurement, run from the repo root
with the daemon binary to test at `./gortex`:

```sh
go run ./bench/load startup-admission --binary "$PWD/gortex" \
  --scratch "$PWD/.scratch/admission-during" --repeats 10 \
  --a-files 24 --b-files 9000 --prepare=false \
  --timeout 600s --hold-min 60s --budget 10s
```

For the prepared measurement, use `--prepare=true`. For the baseline, change
`--binary`. Use a separate scratch root for each run. The 600s timeout covers
fixture creation and waiting for the gate to open; the first exact answer
still has a 10s budget from t0.

The JSON report goes to stdout, with one line per trial on stderr. Each trial
records `t0_to_first_exact_ms`, `t0_to_b_base_ready_ms`, `t0_to_gate_open_ms`,
`boot_to_gate_open_ms` (to compare warmup length between binaries regardless of
t0) and `settled_control_exact_ms`. Its `outcome` is `ready` or the first
failure found: `error`, `no_own_base`, `no_exact`, `over_budget`,
`no_gate_open`, `no_hold_witness`, `not_during_hold`, `hold_too_short` or
`no_settled_control`. Any trial that is not `ready` fails the command.

## Measurements and artifacts

One JSON file contains per-operation successful p50/p95/p99/max, successful
calls/s, busy attempts, errors and incomplete samples. Workload and visibility /
readiness probes have separate denominators. A call clipped by an earlier
phase deadline is `phase_censored`, including when its return is delayed beyond
both deadlines. That is not a product timeout. An acknowledged edit not seen
before the actual product visibility deadline is `never_visible`; a clipped
visibility wait is recorded separately.

Daemon CPU and write counters use process endpoints. macOS records CPU,
resident size, `phys_footprint`, `ri_logical_writes` and disk I/O writes
separately. On macOS, `ri_logical_writes` reads the internal-volume ledger;
external-volume writes use a separate ledger that this API field does not
include. Use internal-volume source/store/HOME for comparisons that require
this logical-write meter, and record runtime and cache volume placement.
Mixed-volume activity is not a whole-process logical-write total. Physical
disk I/O writes remain a separate meter and must not replace logical writes.
Linux records procfs CPU, RSS, PSS, RssAnon and disk/syscall writes;
the latter is not relabeled as macOS logical writes. Phase memory/store/WAL
peaks are sampled at 500 ms. The post-workload memory sample is explicitly
labeled after a 2-second settle period, not proof that background work is idle.
Whole-client CPU is a conservative upper bound on refusal-handling CPU, not
overlapping per-request CPU attribution.

Linux also records the daemon's major page faults over the phase
(`daemon_major_faults`, from procfs `majflt`) and pressure stall information
for cpu, memory and io, both `some` and `full`: host-wide from `/proc/pressure`
(`host_psi_*`) and for the run's cgroup v2 group (`cgroup_psi_*`). Each has
`_stall_us`, the delta of the cumulative stall total over the phase, and
`_peak_avg10_pct`, the highest ten-second average seen by the 500 ms samples.
macOS, a kernel without pressure files, a missing `full` line and a run
without a cgroup keep these measures unavailable with a reason, never zero.

Status and `gortex://stats` receipts preserve view-build counters, WAL pending
frames, checkpoint estimates, reclaim counters, graph size and runtime heap.
Daemon stdout/stderr and available daemon/crash logs are copied after stop,
including failed runs. Panic, SIGABRT and OOM log-line counts remain distinct
from authoritative cgroup OOM-kill counters.

`gate.patch_write_intervals` collects only exact top-level JSON
`graph patch complete` records from the copied logs. It retains source file,
kind, delta class, logged end and inferred start (log timestamp minus duration),
WAL-reset flag, WAL/main bytes, total/per-table rows, transactions and incident
edges. Nested phase logs are excluded. The duration is captured before final handling
and counter capture; its inferred start is not the exact counter-start time.
Log timestamp formatting adds skew too. Window/boundary classifications are
therefore inferred and cannot establish exact counter-window attribution.
Inferred outside/boundary events stay in the report but are excluded from totals. Duplicate copies of
one log record in different sinks are counted once. Overlapping contained
intervals are counted explicitly: each is process-wide activity and can include
the same writes or background work, so their sum is **not exclusive edit cost**.
Zap sampling and log rotation can also omit records; these totals describe
observed intervals, not a complete accounting assertion.

The same evidence records successful edit acknowledgements and indexed-visible
edits separately, with amortized interval-counter totals per acknowledged edit.
Missing older-version counters, invalid records and WAL resets remain
unavailable rather than zero. The raw events permit inspection when an
aggregate is unavailable. `gate.process_counter_window` records the independent
process meter endpoints; the phase timestamps and paired group window identify
the workload interval. Whole-process meters include writes outside observed
patch intervals and deferred I/O, while overlapping intervals can overcount:
the two must not be forced to reconcile. Both macOS logical and physical disk
write meters are retained for comparison.

One session per loaded root opts into public graph invalidations before the
workload. Subscription availability/response is recorded explicitly; an older
build without support is not treated as having zero invalidations. Received
notifications retain client timestamps and raw payloads, with a 1,000-record
per-session cap and an explicit dropped count. Notifications supplement the
public readiness/publication gates rather than replacing them.

Standalone `run` and fixed `smoke` accept `--retain-read-source-failures` for
private diagnosis. It defaults off. When enabled, selected `read.source` calls
observe their actual transport frames; only failed attempts retain a
`failure_rpc` envelope. The first eight failures per report can retain exact
base64 request/response bytes, including line framing, with a combined 64-KiB
limit per envelope. Oversize, missing, partial, unsupported and cap-exhausted
observations have explicit statuses and never claim exact bytes. Offered
handshake options and response-observed facade metadata are separate fields.
Raw frames may contain source or private paths: keep these reports private.
Enabled healthy calls incur transient observation work; failure encoding occurs
after the measured return timestamp. This option adds no RPC or retry and does
not change request-plan identity, deadlines, pacing or success criteria.

Standalone `run` also accepts `--retain-response-bodies`, for offline
re-scoring of a recorded cell: listing the empty answers a run served, reading
what an error body said, or picking requests to replay on an idle daemon. It
defaults off and is for diagnosis only: a run with it on is never a gate run.
When enabled, every workload `tools/call` attempt writes one JSON line to
`<out>.bodies.jsonl` (the run JSON path with `.json` replaced). A line carries
`seq` (also the attempt's `response_body_seq`), the JSON-RPC `wire_id` when the
socket transport supplies it, the attempt's tool, role, `request_sha256`,
agent, step, slot, retry, timing, outcome and code, the call's `arguments`,
and the `result` with `result_bytes` and `result_sha256` of the bytes as
received (the embedded JSON is compacted). A call without a result keeps its
JSON-RPC error as `rpc_error`. A result is kept whole or not at all: one over
1 MiB has status `oversize`, and one that is not valid JSON `invalid_json`;
both keep only the byte count and hash. Arguments over 1 MiB are omitted the
same way. `--response-body-limit-mib` (1..1024, default 64) caps the file;
once a record would pass the cap, that record and every later one are counted
as `cap_exhausted` and not written, so the file is always a whole prefix of
the run. The report's `response_body_capture` block records the path, limits
and counts, and a write failure makes the run incomplete. The record is built
after the attempt's return time and outcome are fixed and adds no RPC, retry
or request-plan change. Control and diagnostic calls (status, gauges, catalog
probes) and the `smoke` and paired commands are not covered.

The bodies file holds tool arguments and results, which can include source
code and private paths. It is created owner-only (mode 0600 on POSIX), is
refused rather than overwritten if it already exists, stays on the measuring
host, and must never be attached to an issue or committed. Example, the empty
successful `search_symbols` answers with the arguments to replay them:

```sh
jq -c 'select(.tool == "search.symbols" and .outcome == "success" and .status == "exact")
  | select((.result.content[0].text | fromjson? | .total) == 0)
  | {seq, arguments}' run.bodies.jsonl
```

Completed private stores/clones are removed by default while JSON, logs and
profiles remain. This prevents earlier scenarios' retained stores from using
the next scenario's disk budget. `--keep-state` is only available for native
diagnostics. A forced stop kills only the invocation's owned process group;
the JSON records its duration and `force_killed` flag.

## Host profiles and reproducibility

`native` means **native/uncapped diagnostic**, never reference or floor evidence.
The harness validates existing host limits and never provisions or restarts a
container, VM or global service.

Reference requires Linux cgroup v2 with effective 8-CPU/16-GiB limits and actual
host capacity at least that large. Limits are minima through all visible
ancestors, not just a nominal child configuration. Scratch must be on the
intended 60-GiB benchmark filesystem: 57–60 GiB capacity allows up to 5% format
overhead and rejects an accidental 30-GiB OS disk. Free space and declared quota
values are not proof. Floor requires effective 4-CPU/8-GiB limits and one corpus
with at most 1,000 tracked files, four total agents and four total checkouts
(including the primary). Its `all` omits many-repository scenarios explicitly.
Use a separate pinned floor manifest, rather than trimming the reference corpus.

Record the kernel, cgroup limits and actual page size. `memory.swap.current`
is current swap occupancy, **not** swap I/O. When available, `memory.stat`
`pswpin`/`pswpout` page-count deltas are multiplied by actual page size.
Unavailable per-cgroup swap I/O stays unavailable; host-global `/proc/vmstat`
is never substituted. OOM kills come from `memory.events`. Whole-scenario
cgroup counters include startup and stop; workload-only endpoints are separate.

## Coupled native comparisons

On a noisy native host, start two or three private builds together with `paired`:

```sh
go run ./bench/load paired --build tag=/private/bin/tag \
  --build main=/private/bin/main --manifest /private/corpus.json \
  --scratch /private/paired-artifacts --host native --scenario edit \
  --agents 4 --edit-agents 4 --duration 60s --out /private/paired.json
```

An optional third `--build candidate=/private/bin/candidate` uses the same
protocol. Each build must have clean embedded Go VCS metadata; archive builds
without that metadata can use standalone `run --git-sha` instead. All private
builds pass their own readiness/publication/target gates before the shared
workload barrier. Failure or cancellation before the barrier cancels and cleans
up every owned daemon; no partial startup becomes a measured successful group.

For each logical request, every build receives the same normalized request and
corpus identity back-to-back. The first build rotates independently within each
tool/role category. The report retains tuple hashes, dispatch/completion times,
all failures and matched latency ratios; the summary uses the **median of
matched per-request ratios**, never a ratio of raw percentile summaries. Failed,
censored or mismatched pairs remain explicit exclusions. Workload and probe
categories are separate. These are coupled comparisons, not independently
measured saturation throughput or reference/floor capacity. Explicit
`--host reference` uses the same host-profile admission as standalone `run`;
the daemons share those validated limits, so the comparison remains coupled.
Paired mode rejects saturation, floor, cold/restart and CPU-profile options;
use standalone runs for those measurements.

Edits apply the same logical marker to each build's independent clone. Each
build has its own acknowledgement and visibility deadline. Visibility ends at
that build's first successful indexed probe completion, before waiting for any
later build's probe. Further paired probes for already-visible builds remain
probe-only evidence and cannot change completed visibility observations.

Process counters bracket one common group window with each actual snapshot
endpoint retained. Client CPU and shared cgroup counters are reported once at
group scope, rather than attributed repeatedly to every daemon. Preserve raw
reports and failures, repeat on the same host before p95 repeatability claims,
and balance standalone build order per scenario. Coupled ratios do not replace
independent scaling measurements.

The initial Go `add_intrafile_call` / `edit.file` / JSON accounting cell can use
the same dispatcher with exactly two builds, baseline first and candidate
second:

```sh
go run ./bench/load paired --build main=/private/bin/main \
  --build candidate=/private/bin/candidate --manifest /private/corpus.json \
  --scratch /private/paired-artifacts --host native --scenario edit-and-probe \
  --agents 0 --edit-agents 1 --worktrees 0 --edit-count 100 --seed 42 \
  --out /private/paired.json
```

Both daemons run concurrently with independent clones, stores and sockets. They
share the exact precomputed offered Poisson schedule. Edits and all seven oracle
requests use the existing rotating back-to-back dispatch and matched per-request
median ratios. Each build retains one separately opened prober session per edit;
setup precedes the measurement window. A blocked ACK or probe does not serialize
later offered edits. Actual lateness, errors and canceled/unstarted entries remain
in the full offered denominator.

Each build starts its immediate file/source readbacks after its own ACK, without
waiting for its partner. Those readbacks, receipt polling and stats are build-local
and **unpaired**; their latencies are excluded from matched ratios. First-correct
times are coupled paired-probe observations: waiting for the partner response can
delay the next probe, so these are not independent 25 ms freshness-budget results.
Missing baseline phase instrumentation stays unavailable, while candidate A/P/B
and applicable independent R accounting remain required. Evidence loss cancels
that edit's paired probes and is a failed/censored observation, never a product
deadline or a successful pair. This initial cell does not establish reference
capacity, the larger tool/language/native matrix, or a no-regression verdict
without the actual qualified paired run.

For the approved four/eight-editor own-ACK comparison, opt in with
`--paired-own-ack-transactions --edit-agents 4` (or `8`) on that same two-build
`edit-and-probe` command. It requires the plain `edit.file` / `add_intrafile_call`
plan, zero readers, and the existing file-then-source readbacks. The first build
finishes edit → its own ACK → immediate file read → source read before the
partner receives that logical edit. Build order rotates at this whole
transaction boundary. Other editor streams and the existing seven oracle
probes remain concurrent; receipt/status controls remain build-local.

The report and workload identify `edit_own_ack_file_source_v1`. Original ACK
records remain separate. Transaction records retain ACK and individual RPC
timestamps/latencies, own-ACK-to-file dispatch delay, and whole-transaction
latency. Additional file/source pairs use their transaction's identity and build
order. Logical ACK/read latencies include supported retries and backoff; final
attempt timings remain separate. The dispatch gap uses the first actual file
wire write, including when that attempt is busy. Every error, refusal, deadline and phase censor remains visible with
explicit matched exclusions. A transaction population containing failed or
censored entries has no success-only aggregate p95. This opt-in changes neither
deadlines nor correctness, retries, no-regression limits or capacity claims.

`delta` rejects incompatible workload/corpus/target/host-limit identities rather
than printing an unqualified verdict. It lists every comparable timing metric
more than 15% slower, without introducing budgets or CI pass/fail lanes.

`--cpu-profile 60s` records an owned loopback pprof capture during an eligible
8-reader, or primary-plus-4 or primary-plus-8-linked-worktree, phase (duration
must fit the phase).
Inspect artifacts with `go tool pprof -top -nodecount=30 profile.cpu.pprof` and
retain the exact run JSON alongside them. Real reference/floor baselines,
repeatability, throughput scaling, and CPU-cause attribution require measured
evidence; fixture tests or native diagnostics do not satisfy those gates.

## Memory diagnosis

`--gauges` (standalone runs only) subscribes one extra session to the daemon's
`daemon_health` channel at a 10-second cadence for each measured phase, from
the moment the daemon reports ready to the end of the phase, so the series also
covers the warmup gates and the level after enrichment before any load. Every
push becomes a row of `gate.gauge_series`: the daemon's own gauges (Go heap,
`sys`, released heap, resident and proportional set or macOS footprint, SQLite
page cache, live checkout coordinators) next to the harness's external sample
of the daemon process taken as the push arrived. On Linux the sample adds
`children_pss_bytes`, the proportional set of every descendant of the daemon
(language servers and other helpers, found through each thread's
`/proc/<pid>/task/<tid>/children`), and in a cgroup it adds the group's
`memory.current`, which charges those children too, with its anonymous and
file-backed parts from `memory.stat` (`cgroup_anon_bytes`,
`cgroup_file_bytes`). The daemon runs its health ticker only while a session is
subscribed, so the gauges cost nothing in runs that do not ask, and a
`--gauges` run compared with the same run without it measures what the gauges
cost. `--heap-profiles` (with `--gauges`) also saves two heap profiles per load
window: one at load start and one at the highest footprint the series sampled
during the load (or at its end, when that is higher). The peak captures run
inside the measured window, so leave the option off when latency is being
compared. If the OS/build has no process-footprint reader, the peak profile is
unavailable with a reason in the phase gate or worktree step, and no peak
artifact is advertised. Load-start and collected idle profiles remain available.
Heap profiles are taken as of the daemon's last GC; no collection is forced
during load.

Live gauges and heap profiles are refused for `startup-probe`, which records
its own boot observations without a gauge series, for `idle-stop`, whose
measured interval requires every MCP session closed, and for the edit-and-probe
`edit_sender: restart` cell, which replaces the process during its measured
phase. Ordinary `--scenario restart` is supported: its series starts only
after the replacement daemon is ready. `all` keeps independent per-scenario
series; steady read/edit runs and worktree-step measurements remain supported.

`--worktree-steps 0,1,2,4` (worktrees scenario, ending at `--worktrees`)
measures what each linked worktree costs. One daemon starts with the first
count of linked worktrees and grows through the rest. At each count it serves
the reading agents for `--duration` from fresh sessions spread over every
checkout, then sits idle for `--duration`; a session stays parked in each
linked checkout throughout. Each idle window opens with one forced collection
and a heap profile taken right after it, so every idle level follows a load of
its own count and holds what the checkouts retain rather than the load's
garbage. `gate.worktree_steps` records each count's load and idle windows,
load-window process peaks, per-tool latency and heap profile paths, and the
gauge series spans the whole run. The phase session model names the counts
(`per_agent_per_worktree_step:0,1,2,4`), so `delta` refuses to compare a step
run with an ordinary worktrees run or with a step run over other counts.
Inspect a profile with
`go tool pprof -sample_index=inuse_space -top worktrees.step3.heap-load-peak.pprof`,
and what one more worktree retains with
`go tool pprof -sample_index=inuse_space -top -base worktrees.step2.heap-idle.pprof worktrees.step3.heap-idle.pprof`.

`--worktree-churn N` (worktrees scenario, without `--worktree-steps`) measures
what removed linked worktrees leave behind. The readers (and editors) work the
primary throughout, two sessions stay parked on it and one more repeats a
dead-code analysis. Over that load the run links N worktrees one at a time,
keeping at most `--worktrees` alive: when that many are live, the oldest is
closed and removed first. Each new one is detached at one of four commits of
the corpus history (the pinned commit and its 8th, 16th and 24th
first-parent ancestors) and gets a session and `--churn-edits` edits.
`--churn-advance K` commits a one-line change on the primary every K
cycles, so the committed base moves under live worktrees (it requires
`--edit-agents 0`, since an editor's edit races the commit). `--churn-pin-wal` holds one read transaction on the store
from the first cycle to the live census, standing in for a long reader that
keeps the WAL from resetting. After the last cycle the run takes a status
receipt (`gate.live_status.0`) and a read-only store census (`live_census_*`:
file and freelist bytes, node rows per node id, generations and their stored
bytes by state and kind, linked checkouts by state and those whose directory
is gone), removes every worktree, idles for `--churn-idle` and repeats the
census (`census_*`). The retirement and build-lane counters of the first and
last status receipts are reported as deltas (`counter.*`).
`--reconcile-interval` passes `GORTEX_RECONCILE_INTERVAL` to the owned daemon.

### Live checkout discovery containment

`--scenario worktree-discovery` starts with the first two pinned repositories
in the manifest. It keeps their reading/editing sessions open while adding
`--worktrees` detached checkouts alternating the two repositories during the offered
window. Each added checkout gets separate root and subdirectory query sessions.
Use `--agents 0 --edit-agents 8` for eight combined edit/readback agents, or
`--agents 8 --edit-agents 0` for a read-only control. Editing requires the same
validated edit fixtures as the ordinary edit scenarios.

`phase.gate.checkout_discovery` records every added root, first request, first
observed exact worktree view, and the resulting visibility lag. That lag is an
upper bound on catalog identity allocation; it does not claim an unobserved
earlier allocation time. Each cwd has its class, call/error/refusal counts,
complete-call read latency distribution and separately counted censored reads.
Attempts retain the actual session cwd and structured RPC `error_data`, including
the refused root, family, reason and retryability when supplied by the daemon.
A refusal or completed error outside a currently pending checkout fails the run.

Run an otherwise identical `--worktrees 0` control to compare primary read p95.
Keep both reports and all refused/censored attempts. Zero refusals without any
`pending_refusals` is not evidence of fault containment under a stuck discovery.
A hung-discovery fixture, upgraded-store fixture and the reference-host runs
remain separate acceptance cells; this scenario does not manufacture them.
All measurements require an isolated host window and fresh owned clones/stores.


Discovery additions alternate the primary and unrelated control families. Each
new root keeps its own family query and prefix for the exact-view witness;
foreign-family capacity refusals fail the containment gate even while that
new root is pending. `--discovery-stall-first` installs a daemon-only Git shim
for the first new primary-family checkout. Its child ignores TERM and retains
stdout until explicit release or a 60-second bound. The harness releases it
before daemon shutdown and retains child/root/operation events. A missing
stall or pending-refusal observation fails this cell.

For upgraded fixtures, `--discovery-prepare <descriptor.json>` prepares owned
roots without opening a store or launching a daemon. Add
`--discovery-existing-worktrees 20 --discovery-existing-nested 5` to create five
in-repository and fifteen sibling checkouts of the first family. The unrelated
control is retained, so descriptor counts are two primaries plus twenty linked
checkouts; selected-family counts are one plus twenty. The descriptor records
actual paths, Git common directories, commits, source and configuration hashes,
and a random owner token. Preparation requires a separate exclusive fixture
producer to populate and upgrade the store at those exact paths.

For a lapsed topology, combine `--discovery-prepare` with
`--discovery-topology <declaration.json>`. This preparation-only opt-in accepts
`{"mode":"literal_lapsed_v1","roots":[...]}`. Each root declares an `id`,
`role`, `corpus_kind`, and `family`; primary and dedicated roots also select a
manifest entry with `corpus_label`. IDs are unique path components. Linked
roots may set `nested: true`. Entry order does not determine ownership.

The declaration must contain three primaries (one code repository, one PDF
repository, and one SQL dump repository), twenty code-family linked roots,
four additional dedicated worktrees (two Go, one PDF, and one SQL), and two
stale code-family checkouts. Use `corpus_kind: "gortex"` for the code primary
and its linked/stale roots. Each dedicated worktree has an isolated Git family
with an explicitly recorded, unconfigured support clone without a checkout.
The descriptor records 27 live roots, two stale registrations to capture, and
four nonlive support roots. Pinned HEADs may repeat across independent families.
Git checkout kind is separate from served graph view: configured dedicated
worktrees serve their indexed base graph, while automatic linked roots serve
worktree views.
Graph owner IDs remain null until observed by the separate fixture producer.
Preparation opens no store, does not remove stale roots, and does not extend
the existing two-family discovery resume workload. Broader manifests without
the explicit opt-in are refused.

`--discovery-resume <lineage.json>` consumes that prepared root once. Lineage
must bind the descriptor, old and upgrade binary/source pins, schema-44 main
and WAL hashes, and structured normal-stop/catalog-identity receipts. Unknown,
live, changed or relocated identities are refused. The stopped immutable
snapshot remains inside the owned root; the destination store must be absent.
The existing seed copier copies only main/WAL files, then both source and
copied hashes are checked again. There is no SQL or catalog path rewriting.
These discovery-only flags preserve the startup scenario's `--seed-store`
contract. A copied fixture or synthetic parser control is not upgrade acceptance.
