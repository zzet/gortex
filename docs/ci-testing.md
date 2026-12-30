# CI test selection

Pull requests normally run every test in each affected Go package. Selection
follows ordinary imports from changed production packages back to all
transitive consumers. It also runs packages whose internal or external tests
import anything in that set. Verified test-only edits select the complete
owning package without making it a changed library. Changing both kinds of
files keeps the full production selection.

For example, if B's tests import A and C imports B, changing A runs A and B
but does not by itself select C. If B also depends on A in production, C runs
too. Every Go change selects `internal/graph` on targets with selected packages:
`TestSchemaParityAudit` scans all Go sources, including test files in packages
with no importers. When selection stops at a test import it also keeps the
`internal/daemon` source audit. Neither audit propagates to further importers.
If either audit package is missing from a target that needs it, the planner
requests full testing and names the missing package and target.

Two CLI tests also read files outside their package. Changes to non-test
`internal/agents/*/*.go` files select `cmd/gortex` for the doctor registration
check. Changes to `docs/agents.md` or `docs/skills.md` select it for the adapter
count check, even on docs-only PRs. For either document alone, the default test
matrix runs `rest-cli-bench` on Linux and Windows. The manifest lists the CLI
as eligible on macOS too, but only the final matrix schedules jobs; `ci:macos`
adds the macOS row. These checks do not propagate to further importers.
On mixed PRs, audits only supplement targets with selected packages
so a macOS-only change still gets a macOS job.

Pushes to `main`, the nightly run and manual `workflow_dispatch`
runs use the full cross-platform suite; see [Deep runs](#deep-runs) for the two
pieces a plain push leaves to the nightly run. Manual runs also retain the
extended parser stress gate.
Pull requests run no macOS jobs unless they ask for them; see
[macOS test partitions on pull requests](#macos-test-partitions-on-pull-requests).

## Deep runs

A full plan is either **deep** or not. Every full plan is deep except a plain
push to `main`, which leaves out two pieces:

- the macOS `indexer-race` job. Its watcher tests still run natively on macOS
  in the indexer shards, and under the race detector on Linux;
- the bench harness packages under `bench/`. `cmd/gortex` still runs in
  `rest-cli-bench`.

These run in the **nightly** scheduled run (03:17 UTC on `main`), in manual
`workflow_dispatch` runs, on PRs labelled **`ci:full`**, and whenever
`CI_FULL_TESTS=true`. A pull request whose affected packages include `bench/`
or the indexer still runs them as before. `test-selection.json` records the
decision as `deep`, and the job summary says whether the deep-only work ran.

Deep runs also set `GORTEX_TEST_DEEP=1` in the test step. The heaviest tests
read it through `testenv.Deep` (`internal/testenv`). Without it, they run a
reduced workload that still checks the same invariant: a race-detector-sized
fixture scale, a small fixed seed set, a pairwise subset of a sweep, or fewer
worktrees. With it, they run at full scale. Local runs default to the reduced
scale; set `GORTEX_TEST_DEEP=1` to reproduce a deep run.

On plain pushes and affected PRs, the Linux `rest` job also skips
`internal/citest` and `scripts/ci-result`, because the plan job runs both before
any test job starts. Deep runs keep them in Linux `rest`, so they still run with
the race detector and count toward coverage. macOS and Windows always run them
in `rest`.

## Force the full suite

- Add the **`ci:full`** label to a PR. Adding or removing it starts a new CI run;
  the usual opened, synchronize and reopened events remain enabled. It also
  runs the macOS test partitions and the macOS build.
- Set the repository Actions variable **`CI_FULL_TESTS`** to **`true`** to roll
  all PRs back to full testing. The default when absent is selective PR testing.
  Remove it or set it to `false` to resume the trial.

These overrides take precedence over package selection. Dependabot PRs always
run the full suite, using the PR author's `dependabot[bot]` identity rather than
who triggers a rerun. Dependency changes also independently trigger full mode:
`go.mod`, `go.sum`, `go.work`, `go.work.sum`, nested module manifests, dependency
configuration, and workflow/action version bumps are non-Go inputs.

Changes to the variable affect subsequent planning. **Rerun the entire workflow**
to regenerate an existing run's plan; rerunning only failed jobs reuses the old
plan. A selective job that detects a changed runner context fails closed; use a
full override and rerun the entire workflow while the target policy is updated.
No repository protection or security rules are changed by this trial.

## macOS test partitions on pull requests

macOS runners are the scarcest in the pool, so a pull request runs no macOS
job, neither the test partitions nor the macOS `build-native` build, unless
it asks for them or changes something no other system can check:

- The PR has the **`ci:macos`** label. Adding or removing it starts a new CI run.
- The PR asks for the full suite: the **`ci:full`** label or
  `CI_FULL_TESTS=true`.
- **Only macOS can check the build of a changed file**, on the old or the new
  side. The planner evaluates the file name and build constraint for the three
  runners. It selects macOS when the file builds only there (`foo_darwin.go`,
  `//go:build darwin`), everywhere except there (`!darwin`), or when the change
  adds an existing file to the macOS build or removes it. A file that can't be
  read counts too.
- A selected package builds only on macOS, even if the same PR also changes
  portable packages. This works on affected plans, not on full ones.
- The changed paths can't be determined, except on Dependabot updates.

Nothing else selects macOS on a pull request. A PR that falls back to the full
suite (a workflow, module or CI planner change, or a Dependabot update) runs the full Linux and Windows suite
without macOS. Such a PR never waits for a macOS runner, and the **CI result**
gate passes without macOS rows.

Pushes to `main`, the nightly run and manual runs always run the macOS test
partitions and the macOS build; a plain push leaves out only the deep-only
`indexer-race` job (see [Deep runs](#deep-runs)). A macOS regression merged
without the label shows up on `main`.

The plan still checks a pull request's changed paths for macOS-sensitive ones
and lists them in the job summary with a hint to add `ci:macos`. Apart from
the cases above, they do not select macOS on their own. A path is macOS-sensitive when it is:

- a Go file with a darwin file suffix (`_darwin.go`, `_darwin_arm64.go`,
  `_darwin_test.go`);
- a Go file whose build constraint names `darwin`, or builds on macOS but not
  on Linux (`unix && !linux`), read from the file's header so new files are
  covered without a list. A change that removes a file from the darwin build
  also counts: a rename such as `foo.go` to `foo_linux.go`, or a constraint
  narrowed from `darwin || linux` to `linux`, judged on both the old and new
  side the way `go/build` reads them (block-comment headers included);
- a Go file with a `"darwin"` runtime check or with `import "C"`;
- C, C++ and Objective-C sources outside `testdata/`;
- `internal/platform/`, `internal/pathkey/`, `internal/pathguard/` and
  `internal/mcp/view_paths.go` (path identity, case folding and the macOS
  `/tmp` and `/var` canonicalisation),
  the file watcher (watcher, storm, realtime and poller sources in
  `internal/indexer`), and the
  daemon start, launch, lifecycle, socket and process-identity sources in
  `internal/daemon` and `cmd/gortex` (including `ensure_daemon*`, `cli_daemon*`,
  `daemon_stop_target*` and `runtime_state*`);
- `go.mod`, `go.sum`, `go.work` and `go.work.sum` at any depth;
- `.github/workflows/`, `scripts/ci-*/` and `internal/citest/`.

The file rules can't see every macOS build break: portable code can call a
function that only the Linux and Windows files define. The Linux `lint` job
therefore runs `go run ./scripts/ci-darwin-types`, which type-checks every
package and test as the macOS runner builds them, on every run that has a lint
job, Dependabot updates included. It leaves C names unchecked and doesn't cover
C sources, assembly or linking.

Code can still behave differently on macOS, such as a `runtime.GOOS` check or a
`darwin || linux` file. That stays advice: use the `ci:macos` label, or `main`
finds it after the merge.

`test-selection.json` records the decision as
`macos: {selected, reason, label, matched_paths}`, and the job summary lists the
matched paths. The **CI result** gate gets the decision as a plan output: an
unselected macOS partition is not required, a selected one that fails fails the
gate, and a run on any other event must have selected macOS. The
`build-native` job waits for the plan and builds macOS only when it selected
macOS.

Labels other than `ci:macos` and `ci:full` still start a workflow run, because
GitHub cannot filter label events by name. That run uses its own concurrency
group, so it does not cancel the PR's CI, and every job in it skips. Its gate
job is named `CI label event (no work)` rather than `CI result`, so it cannot
stand in for the result of the PR's real run.

## Conservative boundaries

The selector optimizes ordinary added or modified `.go` inputs whose owning
package appears in supported build metadata. Added or modified Markdown under
`docs/` may be omitted from the Go closure only after qualification: canonical
paths, ordinary tracked file modes, regular UTF-8 text without symlink ancestors,
and no embedded, containing-package or nested-module input ownership. Unknown
ownership remains full. Except for the two adapter-count documents above,
qualified Markdown under `docs/` adds no packages to a mixed change. Changes
only to such documentation can skip product jobs under the narrower rule below.

An added or modified `bench/<package>/README.md` in an audited benchmark
package (for example, `bench/load`) **selects that package** and its reverse
dependents, even when only the README changes. The summary names the owner.
The tracked text and ancestor checks still apply. The containing directory must
have one root-module owner across all supported OS and race builds, and no
production, test or external-test embed may use the README. A new benchmark
directory needs a check for readers outside the import graph before it can
qualify. Other Markdown under `bench/` and unknown inputs such as a schema
still force full testing. To recover from a missed reader, use `ci:full` and
rerun the whole workflow, then remove the directory from eligibility.

The `_test.go` suffix alone is not enough. An added or modified regular tracked
file must appear in `TestGoFiles` or `XTestGoFiles` with one consistent owner
in the supported builds that include it. Unsupported, ambiguous, generated or
embedded files and changes to shared fixtures still request full testing.
Ordinary Go files in test helper packages still propagate to their consumers.

The selector requests the full suite for:

- Deleted/renamed/copied files, including both old and new paths. It does not
  infer old dependencies from a head-only graph.
- Other non-Go files, including unqualified documentation, fixtures, embeds, C/C++ inputs,
  generators, CI scripts and configuration. This intentionally makes changes to
  the selector itself run the existing full cross-platform suite. Go files under
  `scripts/`, `.github/`, and `internal/citest/` also always request full mode.
- Changed cgo/generated/embed/generate inputs, unknown ownership, nested module
  inputs outside the root package census, or unsupported build constraints.
- Missing comparison revisions, missing Git objects, failed/incomplete Go
  metadata, unsupported Go flags/workspaces/experiments, or differing normal and
  race-tagged package censuses.

### When documentation can skip product jobs

The plan publishes a sealed `scope` and reason in `test-selection.json` and
reports both in the job summary. The default is `standard`. Only a verified,
**nonempty** PR diff made entirely of qualifying Markdown under `docs/` can
receive `docs-only`. No packages or test rows may be selected. The CLI reads
`docs/agents.md` and `docs/skills.md` to check adapter counts, so either file
keeps standard checks. Root and package READMEs do not qualify. Neither do
empty comparisons, mixed changes, incomplete PR metadata, Dependabot updates,
`ci:macos`, `ci:full` or `CI_FULL_TESTS=true`.

For `docs-only`, the plan still runs the selector, runner and result-gate
fixtures and publishes the manifest. **CI result** requires that plan to
succeed and the product jobs to be explicitly skipped: package tests, runtime
smoke, native, static and tagged builds, lint, edit-loop seeds, and
microbenchmarks. Independent security and performance workflows keep their
own triggers. For standard changes the product jobs wait for the plan, then run
under the usual event and test-selection rules.

Use `ci:full` and rerun the entire workflow if a document has an unrecognized
consumer. To roll back the exemption, restore standard scheduling and its
result-gate requirements together; do not remove package selection.

### Standalone load client changes

A verified PR can receive `bench-only`
only if every change is an added or modified ordinary Go input to the
`bench/load` command. The same client must own the files and have tests in
all supported builds, with and without race detection. The only other allowed
package is the repository-wide `internal/graph` schema audit. When selected,
it requires both native `rest` rows. A change to graph itself never qualifies.

This scope keeps the complete client tests in `rest-cli-bench` on Linux
(with race detection) and Windows. Lint, formatting, module checks, edit-loop
seeds and the separate security and performance workflows are unchanged.
The product builds, CLI wiring smoke and unrelated parser/query/graph
microbenchmarks are skipped. A green run does not certify performance or a
change to scoring methodology.

Report writers are inputs to `bench/check-budgets` without a Go import, so
filenames containing `report` retain standard checks. The same applies to
platform-specific or build-tagged files, fixtures, schemas, seeds, golden files,
package READMEs, other benchmarks, product changes and platform or full-suite
requests. Uncertain discovery still falls
back to full testing. The scope and reason are sealed in `test-selection.json`
and reported in the job summary. The result gate requires both native rows,
successful tests and lint, and the exact skips. Use `ci:full` and rerun the
whole workflow if an input was missed. To remove the exemption, restore
standard scheduling and gate requirements together, leaving selection intact.

### PR microbenchmarks

The `benchmark` job runs one iteration of every benchmark in
`internal/parser/languages`, `internal/query` and `internal/graph` together.
Run it locally with `go run ./scripts/ci-test --benchmark`. It is not a
performance measurement or a release gate.

On a standard affected PR, CI can omit this job only for verified test-only
edits outside those packages. The Linux package census must cover every
benchmark package. The graph schema audit still runs in the test matrix;
it is not itself a benchmark input. Changes to graph's own tests, any other
benchmark package, shared code or test helpers keep the whole command.

Query benchmarks index the checkout itself, not just imported packages.
Even unrelated production Go and Markdown can change their input. The
audited `.gortex.yaml` excludes `**/*_test.go`; recheck that exclusion and
any overriding includes before accepting a new configuration for skips.
An unrecognized configuration, changed build constraints, an empty diff,
macOS selection or a full PR keeps the job. The `docs-only` and `bench-only`
exemptions above take precedence. Non-PR events still omit the job.

The summary and sealed manifest record the decision and reason. **CI result**
requires exactly success or an authorized skip. If in doubt, use `ci:full`
and rerun the whole workflow. To roll back, restore the standard PR job and
the corresponding result requirement together.

### Comparison and package discovery

`scripts/ci-select` (using the shared `internal/citest` package) selects changes
relative to the first parent of the verified PR merge checkout. It verifies the
`refs/pull/<number>/merge` event identity, the exact checkout revision, two merge
parents, the second parent's match to the event's PR head, and ancestry from the
event's base to the tested first parent. An older event base therefore does not
include unrelated changes subsequently merged to `main`. Missing, malformed or
inconsistent event/merge metadata requests the full suite.

Dependency discovery and manifest validation stay on the actual tested merge:
new imports or test dependents introduced on `main` still participate in
selection. The manifest records that tested merge as its head and the verified
first parent as its comparison base. NUL-delimited Git status records preserve
unusual path names and rename pairs. It obtains `go list -json` metadata without `-test` for
Linux amd64, macOS arm64 and Windows amd64, all with cgo enabled. Normal and race
metadata are conservatively unioned. Ordinary dependencies of test helpers,
including local replacement modules, participate in the production traversal
before direct test consumers are added. Discovery uses `-mod=readonly` and
disposable copies of the module and
checksum files, preserving relative replacements without modifying module inputs.
It does not compile the dependency grammars for discovery.

The planner publishes its full/affected reason, selected packages and job counts
in the job summary and uploads the manifest. Native jobs verify manifest
integrity/completeness, exact checkout revision, toolchain, native
GOOS/GOARCH/CGO context and package census before filtering. Planning uncertainty
produces an explicit full plan; an unexpected planner failure blocks CI. A
legitimate zero-package plan is explicit. It still gets builds, lint and runtime
smoke checks unless its scope is `docs-only`. It cannot substitute for a failed
plan.

## Go caches

In `ci.yml`, pull requests (including forks) and manual runs restore caches
but never save them. A miss runs the same commands from scratch. Only pushes
and scheduled runs on `main` can populate caches. Other workflows have their
own policies.

- `plan` saves a small `go-plan-` cache, separate from product builds. The
  final `CI result` tool uses no cache.
- `build-native` saves `go-build-` on Windows and macOS. `build-linux-static`
  saves it on Linux, where lint, tagged builds and microbenchmarks also
  restore it. Build tags share one archive; Go checks individual build inputs.
- Both keys include OS, architecture, the running Go version and a hash of
  `go.mod` and `go.sum`. Only a successful producer saves on a miss. The
  linter's own cache uses its action's refresh interval and the same trusted
  runs; the PR formatting pass does not manage a second cache.

The race smoke, edit-loop seed and manual parser stress jobs read the Linux
`go-test-` cache without refreshing it.

Test jobs restore one Go build and module cache per OS. Only `main` saves it:
the `mcp` job, which compiles the most test code on every OS, saves a new entry
on the first push or nightly run of each day (key: OS, architecture, Go
version, `go.sum` hash and UTC date). A run that was cancelled or never reached
the test step does not save. Pull requests restore it and never save their own,
so these jobs do not compete with `main` for cache space.

If cold builds regress, revert the affected cache steps in `ci.yml` and
their policy check. A full test selection does not change cache behavior.

## Test partitions

Linux and Windows run `indexer:1/4` to `indexer:4/4`, `mcp:1/2`, `mcp:2/2`,
`store`, `tstypes` (`internal/semantic/tstypes`) and `rest`. macOS runs `indexer:1/2`, `indexer:2/2`, `mcp`, `store` and
`rest`: an account runs at most five macOS jobs at a time, so more of them would
only wait for each other. A package group without a job on a target runs in that
target's `rest` job, as `tstypes` does on macOS. `internal/citest/policy.json` holds both lists.
The default is a 45-minute internal test budget inside a 55-minute job limit. On
GitHub's slower Linux machines an indexer shard alone takes up to 35 minutes.
The two native macOS indexer shards, `indexer-race`, and `mcp` get 55 minutes
internally and 65 minutes overall. Cold compilation can exhaust the default
budget before watcher test discovery or leave too little time for MCP retries.
On every target, `rest-cli-bench` gives `cmd/gortex` and every package under
`bench/` a budget separate from `rest`. On Windows, `cmd/gortex` alone takes
about seven minutes and the rest of `rest` about 26, so sharing one budget left
almost no room for a rerun. The job splits `cmd/gortex` and `bench/load` into
batches across its workers, because each of them otherwise runs for ten minutes
on one CPU. Every batch is its own process with its worker's home and temp
directories, so the CLI's check for writes outside its sandbox still holds.
The `TestFailedRepoRetry` tests fail beside other test processes, so the runner
runs them last, in a batch of their own with nothing beside it.
macOS `indexer-race` has its own budget for watcher race tests. The deep
layout is 27 test jobs; a plain push to `main` runs 26 (no `indexer-race`),
and a pull request without `ci:macos` or `ci:full` runs at most 20.
`go run ./scripts/ci-test --check-workflow .github/workflows/ci.yml` checks that
each target covers every group exactly once.

## Test file shards

Compiling `internal/indexer` or `internal/mcp` together with all of its
in-package tests peaks at about 5.6 GB in one compiler process, which swaps on
the 7 GB macOS runners. Their test files are therefore split into two file
shards, and each shard build compiles only its own half: about 4.4 GB for the
indexer and 4.6 GB for MCP. A file for shard k of group `<group>`
(`indexer` or `mcp`) starts with:

```go
//go:build !gortex_<group>_sharded || gortex_<group>_shard<k>
```

A shard build uses `-tags gortex_<group>_sharded,gortex_<group>_shard<k>`: the
package, every untagged test file and the files tagged for shard k. It runs
every test in that binary, except that shards after the first skip the tests
defined in untagged files, which shard 1 runs. A build without the tags, such
as a plain `go test ./internal/mcp`, still compiles and runs every test.

- A package can have more jobs than file shards. Job k of n builds file shard k
  modulo their count, and the jobs that build the same file shard divide its
  tests by measured time. `indexer:1/4` and `indexer:3/4` both build shard 1.
- With as many jobs as file shards (`mcp:<k>/2`, and `indexer:<k>/2` on macOS),
  each job builds and runs its own shard.
- `mcp` on macOS stays one job. It builds and runs shard 1, then shard 2, each
  with its own binary and its own `mcp:<k>/2` log label. The job's budget and
  reruns cover both.
- The macOS `indexer-race` job works the same way, with the log labels
  `indexer-race:<k>/2`. One race build of every indexer test file does not fit
  in the runner's memory and took up to 54 minutes.

Each shard's log line ends with `file shard K, N untagged test files in every
shard`. Shards that are not numbered from 1 without gaps, or a partition count
that is not a multiple of the number of file shards, fail the job before it
builds.

- A new test file works untagged: it compiles into every shard and its tests
  run in shard 1. Tag it for one shard to keep the shards lean.
- A declaration that another test file uses must live in an untagged file,
  normally `<base>_shared_test.go` next to `<base>_test.go`. The same holds for
  `init`, `TestMain` and package variables initialized by a call, which every
  shard needs. Otherwise another shard's build fails with `undefined: <name>`.
  Check each shard with
  `go vet -tags gortex_<group>_sharded,gortex_<group>_shard<k> ./internal/<group>`.
- Files with their own build constraint (`linux`, `windows`, `race`,
  `performance` and so on) or a GOOS/GOARCH file name suffix stay untagged.

Files were assigned to shards greedily by test duration: the indexer's by the
duration table below, MCP's by the times of a local run made before the table
had its `mcp` group. Packages without file shards split their tests by name
instead.

## Shard balance

Jobs that divide tests by name plan the same split by measured time, not by test count.
`internal/citest/durations.json` holds each indexer and mcp test's measured seconds
(the median of the CI observations the table was made from). The runner deals
the tests longest first, each to the shard with the least time so far, then
splits each shard into batches the same way and hands the longest batch out
first. The split uses whole milliseconds and the same checked-in table on
every OS, so on each target the shards run every compiled test exactly once.
Jobs that build the same file shard divide its tests this way; the file shards
themselves do not depend on the table. A test the table does not know, such as one added since the table was
made, weighs the table's mean for its package. Packages the table does not
cover (`store`) keep batches of equal test count. Each job log prints
the shard's planned time: `runs N tests (Ss by the duration table)`.

Regenerate the table when the shards' `done in` times drift apart by more
than a few minutes, or after large test changes. A failed or cancelled test job
uploads its per-batch `-test.v` logs as the `test-logs-<os>-<n>` artifact,
kept for 7 days:

```bash
mkdir -p /tmp/ci-logs
gh run list --workflow ci.yml --status failure --limit 30 --json databaseId -q '.[].databaseId' |
  while read -r id; do gh run download "$id" --pattern 'test-logs-*' --dir "/tmp/ci-logs/$id" || true; done
go run ./scripts/ci-durations -o internal/citest/durations.json /tmp/ci-logs
```

The command reads every `<group>-<n>.log` batch log under the given paths. It
skips reruns, the `indexer-race` job, and the runner's own small test fixtures
that the artifacts also carry. Any other file is read as a job log
(`gh run view <id> --log`), whose "Slowest tests" table adds each job's slowest
tests. It writes each test's median and prints the planned two-shard split of
the measured tests by count and by time. `-groups store` also
measures the unsharded package, which then get batches of equal time too.

## Reruns

A batch that fails without a race report, panic, crash or timeout gets one
rerun after the worker pool drains. When every test in the batch reported a
result and named tests failed, each failed test reruns alone. One that passes
alone is reported as flaky with the first attempt's output; one that fails
again is a failure. When no named test accounts for the failure (a test never
reported a result, or the process exited nonzero with every test passing), the
whole batch reruns alone, as it also does when more than five tests of one
batch failed. A race report, panic, crash or timeout is never rerun. The `rest`
partitions rerun a failed package alone.

A test that fails only after another test in the same process ran (shared
globals, environment or files) passes when it reruns alone, so it shows up as
flaky rather than as a failure. Treat a recurring flaky title as a bug: its
first-attempt output names the batch it failed in.

The **Isolated reruns** section appears only when a partition attempts a
retry, even if it cannot start. It shows the total number of rerun processes,
elapsed time and the ten most expensive attempts. The job log lists every
attempt. Each row identifies a single test, a whole batch by its
original log tag, or a whole package by its rerun log tag. Time includes process
startup and, for a package, any build work in `go test`. The budget left is
measured when the process finishes. A cancelled process counts up to its exit;
an attempt blocked before launch costs zero. Neither first attempts nor the
individual test durations inside a rerun are added to the total.

Use these costs to prioritize investigation. Passing alone does not establish
whether the defect is in the test or the product. Reverting the reporting change
leaves retry policy, deadlines and the CI result gate unchanged.

The job log line `runs N tests (Xs by the duration table; M tests not in it)`
says how many tests the table does not know yet; regenerate the table when M
grows.

## Outdated runs

A new push to a pull request cancels the unfinished runs for its older commits,
in every workflow. When a pull request is merged or closed, `cancel-closed.yml`
cancels what is left of its runs. On `main` a run that has started always
finishes; a newer push replaces only a run that is still waiting.

A workflow with a `pull_request` trigger needs one concurrency group per pull
request, and `cancel-closed.yml` has to list that group. A test in
`scripts/ci-result` checks both.

## What stays enabled

The dynamic matrix omits test partitions with no selected packages. Selected
packages retain all their tests, examples and fuzz seeds, the existing census,
batching, race/panic/crash handling, rerun rules and failure logs. Linux retains
race detection and coverage. macOS/Windows retain native execution; whenever the
indexer is selected on a pull request that runs macOS, or in any deep run, the
independent macOS `indexer-race` job runs the watcher tests under race
detection.

For standard affected PRs, a small Linux race smoke uses the existing production wiring tests
`TestDaemon_EndToEnd_ToolHandlerCanReturnItsDispatchSlot` and
`TestComposeWiresTheLeaseManagerIntoTheRESTSurface` to supplement imports with
runtime handler/transport coverage. Standard CI retains all-OS default builds
(Linux in `build-onnx`), static/tagged builds, complete lint, module tidiness,
CGO flag checks and [input-dependent PR microbenchmarks](#pr-microbenchmarks).

Only full-suite Linux coverage goes to Codecov. Affected-run coverage is kept in
explicitly named `affected-coverage-*` artifacts and is never presented as
whole-repository coverage. The stable **CI result** job checks the planner,
scope and expected job outcomes. It rejects missing or contradictory decisions,
failed, cancelled, or unexpectedly skipped work. It does not replace separate security
checks or change administrative rulesets.

The job doesn't run in a cancelled run. The next run of a pull request starts only
when the cancelled one has ended, so a last job that waits for a machine would hold
it back.

One exception: when a `test` or `build-native` macOS row never ran because
GitHub could not give it a runner, the gate does not count it as a failure.
GitHub reports these rows as "The job was not acquired by Runner of type
hosted" during macOS capacity shortages. The gate lists the run's jobs and
accepts the need only when every row that did not succeed is a macOS row that
was cancelled with no runner and no steps. It then prints a warning naming
those rows. A macOS row that started and then failed or was cancelled still
fails the gate, as does a row on any other OS or any other job. If the job list
cannot be read, the gate stays strict.

## Validation and expected scope

The gate and its workflow-policy tests live in the standalone Go tool
`scripts/ci-result` (`go test ./scripts/ci-result`). Tests exercise the actual CLI
input/output path, valid and rejected receipts, malformed input, and workflow
wiring with LF/CRLF checkouts. The CI test-selection/partitioning path requires
Go and Git; unrelated repository Python tools are unchanged.

The policy, selector and runner are Go code in `internal/citest`, with small
commands under `scripts/ci-select` and `scripts/ci-test`. Their Go tests create
isolated Git/Go modules and exercise reverse imports,
test-only/race/platform imports, local replacement bridges, additions,
deletes/renames, resource and metadata fallbacks, explicit overrides, and stale
or malformed manifests. A fixture also runs the real partition runner in full
and affected modes and compares the executed tests. Additional fixtures verify
first-failure evidence, retry scope, cancellation and owned-child cleanup.
Run these tests with `go test ./internal/citest ./scripts/ci-result`.

### Checking for tests outside the import graph

When changing selection or adding a cross-package check, search Go tests and
helpers for module-root lookups, tree walks, globs, parent-relative reads and
source parsing. Trace the paths back to the actual inputs; exclude temporary
fixtures and distinguish benchmarks from tests run in CI. Compare each input's
ordinary import closure and direct test consumers with the package that reads
it. For example, the MCP hook-registration check reads hook sources, but MCP
already tests against hooks directly. Repository-wide schema, staging-store and
session-log checks have no such guarantee. Keep unrepresented readers in the
selection and exercise the missing edge with a failing fixture. A source search
cannot prove that every dynamic file dependency is covered.

Historical selections before test-only edits were separated from production
changes (203 root Go packages per target, when the full layout had 12 jobs)
are shown below. These counts describe planned work, not measured speedups;
setup and compilation costs remain.

| Changed input | Packages per OS | Test jobs / full 12 |
| --- | ---: | ---: |
| `cmd/gortex/affected_test.go` | 1 | 3 |
| `internal/mcp/outline_retention_test.go` | 10 | 6 |
| `internal/lint/lint.go` | 11 | 6 |
| `internal/graph/store_sqlite/wal_shrink.go` | 96 | 12 |
| CI, dependency, or other non-Go input | full | 12 |

A broad change may still need every partition while reducing the packages in
rest. If misses are observed, use `CI_FULL_TESTS=true` and retain the selection
reports to guide a later revision.
