package citest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func fakeJob(t *testing.T, runs []processResult) (*job, *[][]string) {
	t.Helper()
	calls := [][]string{}
	index := 0
	j := &job{ctx: t.Context(), root: t.TempDir(), scratch: t.TempDir(), env: os.Environ(), workers: 2, deadline: time.Now().Add(time.Minute), stdout: io.Discard, durations: map[string]float64{}}
	j.runOverride = func(args []string, _ int, _, _ string) (processResult, error) {
		calls = append(calls, append([]string{}, args...))
		if index >= len(runs) {
			t.Fatalf("unexpected extra execution: %v", args)
		}
		out := runs[index]
		index++
		return out, nil
	}
	t.Cleanup(func() {
		if index != len(runs) {
			t.Errorf("only %d/%d scripted executions happened", index, len(runs))
		}
	})
	return j, &calls
}

// runPatterns returns the -test.run pattern of each scripted execution.
func runPatterns(t *testing.T, calls [][]string) []*regexp.Regexp {
	t.Helper()
	out := []*regexp.Regexp{}
	for _, cmd := range calls {
		i := slices.Index(cmd, "-test.run")
		if i < 0 {
			t.Fatal(cmd)
		}
		out = append(out, regexp.MustCompile(cmd[i+1]))
	}
	return out
}

// A batch whose failures are all named tests reruns just those tests, each
// alone, once. The rest of the batch already passed and does not run again.
func TestRunnerBatchRerunsOnlyTheFailedTestsEachAlone(t *testing.T) {
	names := []string{"TestA", "TestB", "TestC", "TestD"}
	first := processResult{1, "--- PASS: TestA (0.10s)\n--- FAIL: TestB (0.20s)\n--- PASS: TestC (0.10s)\n--- FAIL: TestD (0.20s)\n"}
	for _, tc := range []struct {
		reruns      []processResult
		flaky, fail []string
	}{
		{[]processResult{{0, "--- PASS: TestB (0.1s)\n"}, {0, "--- PASS: TestD (0.1s)\n"}}, []string{"indexer:1/1 TestB TestD"}, nil},
		{[]processResult{{0, "--- PASS: TestB (0.1s)\n"}, {1, "--- FAIL: TestD (0.1s)\n"}}, []string{"indexer:1/1 TestB"}, []string{"indexer:1/1 TestD"}},
		{[]processResult{{1, "--- FAIL: TestB (0.1s)\n"}, {0, raceReport + "\n--- PASS: TestD (0.1s)\n"}}, nil, []string{"indexer:1/1 TestB", "indexer:1/1 [b-rerun-1]: exit 0 outside any test"}},
	} {
		j, calls := fakeJob(t, append([]processResult{first}, tc.reruns...))
		retry, err := j.runBatch("indexer:1/1", "fixture.test", ".", names, 0, "b")
		if err != nil || retry == nil {
			t.Fatalf("missing retry: %v", err)
		}
		if err := j.rerunBatches("indexer:1/1", "example.org/m/indexer", "fixture.test", ".", []*retryBatch{retry}); err != nil {
			t.Fatal(err)
		}
		if len(j.retries) != 2 {
			t.Fatalf("expected one retry per failed test: %+v", j.retries)
		}
		for i, name := range []string{"TestB", "TestD"} {
			a := j.retries[i]
			want := "fail"
			if len(tc.flaky) != 0 && strings.Contains(tc.flaky[0], name) {
				want = "pass"
			}
			if !a.started || a.scope != "test" || a.pkg != "example.org/m/indexer" || a.target != name || a.outcome != want {
				t.Fatalf("retry for %s: %+v, want %s", name, a, want)
			}
		}
		patterns := runPatterns(t, *calls)
		for i, want := range [][]string{names, {"TestB"}, {"TestD"}} {
			for _, name := range names {
				if patterns[i].MatchString(name) != slices.Contains(want, name) {
					t.Fatalf("execution %d: pattern %s, want exactly %v", i, patterns[i], want)
				}
			}
		}
		var flaky, failed []string
		for _, e := range j.flaky {
			flaky = append(flaky, e.Title)
			if e.Output != first.output {
				t.Fatalf("flaky evidence is not the first attempt: %q", e.Output)
			}
		}
		for _, e := range j.failures {
			failed = append(failed, e.Title)
		}
		if !slices.Equal(flaky, tc.flaky) || len(failed) != len(tc.fail) {
			t.Fatalf("flaky %v failed %v, want %v %v", flaky, failed, tc.flaky, tc.fail)
		}
		for i, prefix := range tc.fail {
			if !strings.HasPrefix(failed[i], prefix) {
				t.Fatalf("failed %v, want %v", failed, tc.fail)
			}
		}
	}
}

// More failed tests than maxSoloReruns in one batch point at a broken change:
// the whole batch reruns once instead of one process per failed test.
func TestRunnerManyFailuresRerunTheWholeBatchOnce(t *testing.T) {
	names := []string{}
	var first, rerun strings.Builder
	for i := 0; i <= maxSoloReruns; i++ {
		name := fmt.Sprintf("TestFail%d", i)
		names = append(names, name)
		fmt.Fprintf(&first, "--- FAIL: %s (0.10s)\n", name)
		fmt.Fprintf(&rerun, "--- PASS: %s (0.10s)\n", name)
	}
	j, calls := fakeJob(t, []processResult{{1, first.String()}, {0, rerun.String()}})
	retry, err := j.runBatch("indexer:1/1", "fixture.test", ".", names, 0, "b")
	if err != nil || retry == nil {
		t.Fatalf("missing retry: %v", err)
	}
	if err := j.rerunBatches("indexer:1/1", "example.org/m/indexer", "fixture.test", ".", []*retryBatch{retry}); err != nil {
		t.Fatal(err)
	}
	if len(j.retries) != 1 || j.retries[0].scope != "batch" || j.retries[0].target != "b" || j.retries[0].outcome != "pass" {
		t.Fatalf("whole batch must cost one process, not one per failed name: %+v", j.retries)
	}
	patterns := runPatterns(t, *calls)
	if len(patterns) != 2 {
		t.Fatalf("executions = %d, want the batch and one whole-batch rerun", len(patterns))
	}
	for _, name := range names {
		if !patterns[1].MatchString(name) {
			t.Fatalf("rerun pattern %s misses %s", patterns[1], name)
		}
	}
}

// A failure that no named test accounts for (a missing result, or a nonzero
// exit with every test passing) still reruns the whole batch alone.
func TestRunnerUnattributedBatchFailureRerunsWholeBatch(t *testing.T) {
	passed := processResult{0, "--- PASS: TestA (0.1s)\n--- PASS: TestB (0.1s)\n"}
	for _, initial := range []processResult{{1, "--- FAIL: TestA (0.10s)\nexit status 1\n"}, {1, "--- PASS: TestA (0.10s)\n--- PASS: TestB (0.10s)\nFAIL\n"}} {
		j, calls := fakeJob(t, []processResult{initial, passed})
		names := []string{"TestA", "TestB"}
		retry, err := j.runBatch("indexer:1/1", "fixture.test", ".", names, 0, "b")
		if err != nil || retry == nil {
			t.Fatalf("missing retry: %v", err)
		}
		if err := j.rerunBatches("indexer:1/1", "example.org/m/indexer", "fixture.test", ".", []*retryBatch{retry}); err != nil {
			t.Fatal(err)
		}
		if len(j.failures) != 0 || len(j.flaky) != 1 || j.flaky[0].Output != initial.output {
			t.Fatalf("lost first attempt: %+v %+v", j.failures, j.flaky)
		}
		for _, pattern := range runPatterns(t, *calls) {
			for _, name := range names {
				if !pattern.MatchString(name) {
					t.Fatal("rerun did not include complete original batch")
				}
			}
		}
	}
}
func TestRunnerBatchRetryFailureMissingResultOrContradictionFails(t *testing.T) {
	first := processResult{1, "--- PASS: TestA (0.1s)\n--- FAIL: TestB (0.1s)\n"}
	for _, second := range []processResult{{1, first.output}, {0, "--- PASS: TestA (0.1s)\n"}, {0, first.output}, {0, raceReport + "\n--- PASS: TestA (0.1s)\n--- PASS: TestB (0.1s)\n"}} {
		j, _ := fakeJob(t, []processResult{first, second})
		retry, err := j.runBatch("indexer:1/1", "fixture.test", ".", []string{"TestA", "TestB"}, 0, "b")
		if err != nil {
			t.Fatal(err)
		}
		if err := j.rerunBatches("indexer:1/1", "example.org/m/indexer", "fixture.test", ".", []*retryBatch{retry}); err != nil {
			t.Fatal(err)
		}
		if len(j.failures) == 0 || len(j.flaky) != 0 {
			t.Fatalf("bad retry accepted: %+v", j)
		}
	}
}
func TestRunnerHardBatchFailuresNeverRetryEvenExitZero(t *testing.T) {
	for _, report := range []string{raceReport, "panic: boom", "fatal error: concurrent map writes", "SIGSEGV: bad", timeoutReport, "Exception 0xc0000005 at pc"} {
		for _, code := range []int{0, 2} {
			j, _ := fakeJob(t, []processResult{{code, report + "\n--- FAIL: TestB (0.2s)\n--- PASS: TestA (0.1s)\n"}})
			retry, err := j.runBatch("indexer:1/1", "fixture.test", ".", []string{"TestA", "TestB"}, 0, "b")
			if err != nil || retry != nil || len(j.failures) == 0 || len(j.flaky) > 0 || len(j.retries) != 0 {
				t.Fatalf("hard failure retried or passed: %v", err)
			}
		}
	}
	j, _ := fakeJob(t, []processResult{{0, "--- PASS: TestA (0.1s)\n"}})
	retry, err := j.runBatch("indexer:1/1", "fixture.test", ".", []string{"TestA", "TestB"}, 0, "b")
	if err != nil || retry != nil || len(j.failures) != 1 || !strings.Contains(j.failures[0].Title, "never reported") {
		t.Fatal("missing result accepted")
	}
}
func jsonRun(t *testing.T, code int, events ...map[string]any) processResult {
	t.Helper()
	var b strings.Builder
	for _, event := range events {
		if event["Package"] == nil && event["Action"] != "build-output" {
			event["Package"] = "example.org/m/p"
		}
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	return processResult{code, b.String()}
}
func TestRunnerRestRetriesWholePackageAndRejectsTestMainContradiction(t *testing.T) {
	first := jsonRun(t, 1, map[string]any{"Action": "fail", "Test": "TestA"}, map[string]any{"Action": "run", "Test": "TestB"}, map[string]any{"Action": "fail"})
	passed := jsonRun(t, 0, map[string]any{"Action": "pass", "Test": "TestA"}, map[string]any{"Action": "pass", "Test": "TestB"}, map[string]any{"Action": "pass"})
	failed := jsonRun(t, 1, map[string]any{"Action": "pass", "Test": "TestA"}, map[string]any{"Action": "run", "Test": "TestB"}, map[string]any{"Action": "fail"})
	for _, second := range []processResult{passed, failed} {
		j, calls := fakeJob(t, []processResult{first, second})
		if err := j.runRest([]string{"example.org/m/p"}); err != nil {
			t.Fatal(err)
		}
		if second.code == 0 {
			if len(j.flaky) != 1 || len(j.failures) != 0 || j.flaky[0].Output != first.output {
				t.Fatalf("lost flaky evidence: %+v", j)
			}
		} else if len(j.failures) == 0 || len(j.flaky) != 0 {
			t.Fatal("failed rerun accepted")
		}
		retry := (*calls)[1]
		if !slices.Contains(retry, "-p=1") || retry[len(retry)-1] != "example.org/m/p" || slices.Contains(retry, "-run") {
			t.Fatal("rest rerun was not the whole package alone")
		}
	}
	contradiction := jsonRun(t, 0, map[string]any{"Action": "fail", "Test": "TestA"}, map[string]any{"Action": "pass"})
	j, _ := fakeJob(t, []processResult{contradiction})
	if err := j.runRest([]string{"example.org/m/p"}); err != nil {
		t.Fatal(err)
	}
	if len(j.failures) != 2 || len(j.flaky) > 0 {
		t.Fatal("TestMain contradiction accepted")
	}
}
func TestRunnerRestHardFailuresBuildFailuresAndMissingResultsNeverFlake(t *testing.T) {
	for _, text := range []string{raceReport + "\n", "panic: boom\n", "fatal error: bad\n", timeoutReport + "\n"} {
		r := jsonRun(t, 2, map[string]any{"Action": "output", "Output": text}, map[string]any{"Action": "fail"})
		j, _ := fakeJob(t, []processResult{r})
		if err := j.runRest([]string{"example.org/m/p"}); err != nil {
			t.Fatal(err)
		}
		if len(j.failures) == 0 || len(j.flaky) > 0 {
			t.Fatal("rest hard failure accepted")
		}
	}
	for _, r := range []processResult{jsonRun(t, 1, map[string]any{"Action": "build-output", "ImportPath": "example.org/dependency", "Output": "panic: build helper crashed\n"}, map[string]any{"Action": "fail"}), {1, "non-JSON build failure"}, jsonRun(t, 1, map[string]any{"Action": "pass"})} {
		j, _ := fakeJob(t, []processResult{r})
		if err := j.runRest([]string{"example.org/m/p"}); err != nil {
			t.Fatal(err)
		}
		if len(j.failures) == 0 || len(j.flaky) > 0 {
			t.Fatal("missing/outside result accepted")
		}
	}
}
func TestRunnerSettingsRejectBadRaceBeforeAnyGoCommand(t *testing.T) {
	for _, values := range []map[string]string{{"TEST_RACE": "False"}, {"TEST_WINDOWS": "true", "TEST_RACE": "true"}, {"TEST_WORKERS": "0"}} {
		var out bytes.Buffer
		err := RunTests(t.Context(), t.TempDir(), []string{"--partition", "rest"}, withEnv(os.Environ(), values), &out, &out)
		if err == nil || strings.Contains(err.Error(), "metadata command") {
			t.Fatalf("bad settings not rejected early: %v", err)
		}
	}
}
func fixtureEnv() []string {
	return withEnv(os.Environ(), map[string]string{"GITHUB_OUTPUT": "", "GITHUB_STEP_SUMMARY": ""})
}
func writeManifest(t *testing.T, f *fixture, m Manifest) string {
	t.Helper()
	path := filepath.Join(f.root, "selection.json")
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
func TestRunnerRealFullVersusAffectedExecutionAndCoverage(t *testing.T) {
	target := nativeTarget(t)
	f := newFixture(t)
	f.pkg("cmd/gortex", "func Value() int { return 42 }", "TestCLIFixture")
	f.pkg("bench/load", "func Value() int { return 42 }", "TestBenchFixture")
	head := f.change("leaf/value.go")
	// The label keeps the macOS rows, so a macOS host also runs the plan.
	affected := f.planWith(head, macOSLabel)
	requireAffected(t, affected)
	full, err := f.planner.Plan(t.Context(), Event{Name: "pull_request", Head: affected.Head, Base: f.base, Full: true})
	if err != nil {
		t.Fatal(err)
	}
	executed := map[string]set{}
	for _, manifest := range []Manifest{affected, full} {
		selection := writeManifest(t, f, manifest)
		seen := set{}
		for _, row := range manifest.Matrix.Include {
			if row.OS != target {
				continue
			}
			race := manifest.Mode == "affected" && runtime.GOOS != "windows"
			var out bytes.Buffer
			report, err := RunPartition(t.Context(), RunOptions{Root: f.root, Partition: row.Partition, SelectionFile: selection, Target: target, Race: race, Windows: runtime.GOOS == "windows", Workers: 2, Env: fixtureEnv(), Output: &out})
			if err != nil {
				t.Fatalf("%s %s: %v\n%s", manifest.Mode, row.Partition, err, &out)
			}
			for name := range report.Durations {
				fields := strings.Fields(name)
				seen.add(fields[len(fields)-1])
			}
			// Every target gives the CLI and bench packages a separate budget.
			splitJob := row.Partition == "rest-cli-bench"
			for _, owned := range []string{"gortex:1/1 TestCLIFixture", "load:1/1 TestBenchFixture"} {
				if _, ran := report.Durations[owned]; ran != splitJob {
					t.Fatalf("%s %s: %s has the wrong owner: %v", manifest.Mode, row.Partition, owned, report.Durations)
				}
			}
			files, err := os.ReadDir(filepath.Join(report.Scratch, "logs"))
			if err != nil || len(files) == 0 {
				t.Fatal("per-attempt logs missing")
			}
			if race {
				data, err := os.ReadFile(filepath.Join(f.root, "coverage.out"))
				if err != nil || !strings.HasPrefix(string(data), "mode: atomic\n") {
					t.Fatal("race coverage missing")
				}
			}
		}
		executed[manifest.Mode] = seen
	}
	for _, name := range []string{"TestLeaf", "TestConsumer", "TestIndirect", "TestExternalImport", "TestHelperImport", "TestMCP", "TestRaceConsumer", "TestCLIFixture", "TestBenchFixture", "TestGraphAudit", "TestLogAudit"} {
		if !executed["affected"].has(name) || !executed["full"].has(name) {
			t.Fatalf("planned test not executed: %s %v", name, executed)
		}
	}
	for _, name := range []string{"TestIndexer", "TestOtherIndexer", "TestStore"} {
		if executed["affected"].has(name) || !executed["full"].has(name) {
			t.Fatalf("wrong package filtering for %s", name)
		}
	}
}
func TestRunnerRetainsFailingTestConsumer(t *testing.T) {
	target := nativeTarget(t)
	f := newFixture(t)
	f.write("source/value.go", "package source\nfunc Value() int { return 42 }\n")
	f.pkg("reader", "func Value() int { return 42 }", "TestReader")
	f.write("reader/read_test.go", `package reader
import ("testing"; "example.org/fixture/source")
func TestReadsSource(t *testing.T) {
	if source.Value() != 42 { t.Fatal("source contract changed") }
}
`)
	f.pkg("client", "import _ \"example.org/fixture/reader\"\nfunc Value() int { return 42 }", "TestClient")
	f.base = f.commit()
	f.write("source/value.go", "package source\nfunc Value() int { return 41 }\n")
	m := f.planWith(f.commit(), macOSLabel)
	requireAffected(t, m)
	want := []string{"example.org/fixture/internal/daemon", "example.org/fixture/internal/graph", "example.org/fixture/reader", "example.org/fixture/source"}
	if !slices.Equal(m.Packages[target], want) {
		t.Fatalf("unexpected selection: %v", m.Packages[target])
	}
	report, err := RunPartition(t.Context(), RunOptions{
		Root: f.root, Partition: "rest", SelectionFile: writeManifest(t, f, m), Target: target,
		Windows: runtime.GOOS == "windows", Race: runtime.GOOS == "linux", Workers: 2, Env: fixtureEnv(), Output: io.Discard,
	})
	if !errors.Is(err, ErrTestsFailed) || !slices.ContainsFunc(report.Failures, func(e Evidence) bool {
		return strings.Contains(e.Title, "reader TestReadsSource") && strings.Contains(e.Output, "source contract changed")
	}) {
		t.Fatalf("lost the test consumer failure: %v, evidence: %+v", err, report.Failures)
	}
	if _, ok := report.Durations["rest example.org/fixture/reader TestReader"]; !ok {
		t.Fatal("an unrelated test in the selected package did not run")
	}
}

func TestRunnerRetainsCLIDocAuditAcrossTestImport(t *testing.T) {
	target := nativeTarget(t)
	f := newFixture(t)
	f.write("internal/agents/agentstest/harness.go", "package agentstest\n")
	f.pkg("adapter", "func Value() int { return 42 }", "TestAdapter")
	f.write("adapter/harness_test.go", "package adapter\nimport _ \"example.org/fixture/internal/agents/agentstest\"\n")
	f.pkg("cmd/gortex", "import _ \"example.org/fixture/adapter\"\nfunc Value() int { return 42 }", "TestCLI")
	f.write("cmd/gortex/counts_test.go", `package gortex
import ("os"; "testing")
func TestAdapterCount(t *testing.T) {
	data, err := os.ReadFile("../../docs/agents.md")
	if err != nil { t.Fatal(err) }
	if string(data) != "1 adapter" { t.Fatal("incorrect adapter count") }
}
`)
	f.write("docs/agents.md", "1 adapter")
	f.base = f.commit()
	f.write("docs/agents.md", "2 adapters")
	m := f.planWith(f.change("internal/agents/agentstest/harness.go"), macOSLabel)
	requireAffected(t, m)
	if !slices.Contains(m.Matrix.Include, MatrixRow{target, restCLIBenchPartition}) || !slices.Contains(m.Packages[target], "example.org/fixture/adapter") {
		t.Fatalf("mixed change lost the CLI audit or direct test consumer: %+v", m)
	}
	report, err := RunPartition(t.Context(), RunOptions{
		Root: f.root, Partition: restCLIBenchPartition, SelectionFile: writeManifest(t, f, m), Target: target,
		Windows: runtime.GOOS == "windows", Race: runtime.GOOS == "linux", Workers: 2, Env: fixtureEnv(), Output: io.Discard,
	})
	if !errors.Is(err, ErrTestsFailed) || !slices.ContainsFunc(report.Failures, func(e Evidence) bool {
		return strings.Contains(e.Title, "gortex:1/1 TestAdapterCount") && strings.Contains(e.Output, "incorrect adapter count")
	}) {
		t.Fatalf("lost the CLI documentation failure: %v, evidence: %+v", err, report.Failures)
	}
}

func TestRunnerTestOnlyEditRetainsFailingSibling(t *testing.T) {
	target := nativeTarget(t)
	f := newFixture(t)
	f.write("consumer/helper_test.go", "package consumer\nconst wantValue = 42\n")
	f.write("consumer/sibling_test.go", `package consumer
import "testing"
func TestSibling(t *testing.T) {
	if Value() != wantValue { t.Fatal("shared test expectation changed") }
}
`)
	f.base = f.commit()
	f.write("consumer/helper_test.go", "package consumer\nconst wantValue = 41\n")
	m := f.planWith(f.commit(), macOSLabel)
	requireAffected(t, m)
	report, err := RunPartition(t.Context(), RunOptions{
		Root: f.root, Partition: "rest", SelectionFile: writeManifest(t, f, m), Target: target,
		Windows: runtime.GOOS == "windows", Race: runtime.GOOS == "linux", Workers: 2, Env: fixtureEnv(), Output: io.Discard,
	})
	if !errors.Is(err, ErrTestsFailed) || !slices.ContainsFunc(report.Failures, func(e Evidence) bool {
		return strings.Contains(e.Title, "consumer TestSibling") && strings.Contains(e.Output, "shared test expectation changed")
	}) {
		t.Fatalf("lost the unchanged sibling's failure: %v, evidence: %+v", err, report.Failures)
	}
	if _, ok := report.Durations["rest example.org/fixture/indirect TestIndirect"]; ok {
		t.Fatal("an importer ran solely because its dependency's test changed")
	}
	if _, ok := report.Durations["rest example.org/fixture/internal/graph TestGraphAudit"]; !ok {
		t.Fatal("the source audit did not run")
	}
}

func TestRunnerCorruptManifestFailsBeforeTestExecution(t *testing.T) {
	f := newFixture(t)
	m := f.plan(f.change("leaf/value.go"))
	target := nativeTarget(t)
	m.Packages[target] = []string{}
	path := writeManifest(t, f, m)
	var out bytes.Buffer
	report, err := RunPartition(t.Context(), RunOptions{Root: f.root, Partition: "rest", SelectionFile: path, Target: target, Windows: runtime.GOOS == "windows", Workers: 2, Env: fixtureEnv(), Output: &out})
	if err == nil || !strings.Contains(err.Error(), "integrity") || report.Scratch != "" || strings.Contains(out.String(), "partition rest:") {
		t.Fatalf("corrupt manifest reached execution: %v %s", err, &out)
	}
}
func TestRunnerDarwinSelectedIndexerKeepsIndependentWatcherRace(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("native macOS watcher-race contract")
	}
	f := newFixture(t)
	m := f.planWith(f.change("internal/indexer/value.go"), macOSLabel)
	var out bytes.Buffer
	report, err := RunPartition(t.Context(), RunOptions{Root: f.root, Partition: "indexer-race", SelectionFile: writeManifest(t, f, m), Target: nativeTarget(t), Workers: 2, Env: fixtureEnv(), Output: &out})
	if err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if len(report.Durations) != 1 || !strings.Contains(out.String(), "indexer-race:1/1 TestWatchFixture") || strings.Contains(out.String(), "rest: done") {
		t.Fatal("watcher owner was lost or unrelated rest work ran")
	}
}

// The race job builds the indexer's file shards in turn, because one race build
// of every test file does not fit in the runner's memory. Every watcher test
// still runs once, wherever its file is.
func TestRunnerDarwinWatcherRaceRunsEveryFileShard(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("native macOS watcher-race contract")
	}
	f := newFixture(t)
	for _, k := range []int{1, 2} {
		f.write(fmt.Sprintf("internal/indexer/shard%d_test.go", k), fmt.Sprintf(
			"//go:build !gortex_indexer_sharded || gortex_indexer_shard%d\n\npackage indexer\n\nimport \"testing\"\n\nfunc TestStorm%d(t *testing.T) {}\n\nfunc TestOther%d(t *testing.T) {}\n", k, k, k))
	}
	m := f.planWith(f.commit(), macOSLabel)
	var out bytes.Buffer
	report, err := RunPartition(t.Context(), RunOptions{Root: f.root, Partition: "indexer-race", SelectionFile: writeManifest(t, f, m), Target: nativeTarget(t), Workers: 2, Env: fixtureEnv(), Output: &out})
	if err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	want := []string{"indexer-race:1/2 TestStorm1", "indexer-race:1/2 TestWatchFixture", "indexer-race:2/2 TestStorm2"}
	if got := slices.Sorted(maps.Keys(report.Durations)); !slices.Equal(got, want) {
		t.Fatalf("watcher tests that ran: %v, want %v", got, want)
	}
}

func TestRunnerCancellationReapsOwnedGoTestChildAndRetainsLogs(t *testing.T) {
	f := newFixture(t)
	f.pkg("hang", "func Value()int{return 42}", "TestValue")
	f.write("hang/heartbeat_test.go", "package hang\nimport(\"os\";\"testing\";\"time\")\nfunc TestHeartbeat(t *testing.T){for { _=os.WriteFile(os.Getenv(\"CI_HEARTBEAT\"),[]byte(time.Now().Format(time.RFC3339Nano)),0600);time.Sleep(10*time.Millisecond)}}\n")
	// Cancellation is independent of affected selection and its policy targets.
	heartbeat := filepath.Join(f.root, "heartbeat")
	env := withEnv(fixtureEnv(), map[string]string{"CI_HEARTBEAT": heartbeat})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type outcome struct {
		report Report
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		report, err := RunPartition(ctx, RunOptions{Root: f.root, Partition: "rest", Workers: 1, Windows: runtime.GOOS == "windows", Env: env, Output: io.Discard, Budget: 3 * time.Minute})
		done <- outcome{report, err}
	}()
	deadline := time.NewTimer(90 * time.Second)
	defer deadline.Stop()
	for {
		if _, err := os.Stat(heartbeat); err == nil {
			break
		}
		select {
		case result := <-done:
			t.Fatalf("test process exited before handshake: %v", result.err)
		case <-deadline.C:
			t.Fatal("owned Go test child did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	var result outcome
	select {
	case result = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("cancelled runner did not reap owned processes")
	}
	if result.err == nil || !errors.Is(result.err, context.Canceled) || len(result.report.Flaky) > 0 {
		t.Fatalf("cancellation became success/flaky: %v", result.err)
	}
	before, err := os.ReadFile(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	after, err := os.ReadFile(heartbeat)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("owned test child kept running after cancellation")
	}
	files, _ := filepath.Glob(filepath.Join(result.report.Scratch, "logs", "*.log"))
	hard := false
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		hard = hard || strings.Contains(string(data), timeoutReport)
	}
	if !hard {
		t.Fatal("cancellation failure evidence was lost")
	}
}
func TestRunnerWorkerIsolationPreservesGoCachesAndWindowsPaths(t *testing.T) {
	j := &job{scratch: t.TempDir(), env: withEnv(os.Environ(), map[string]string{"GOCACHE": "original-cache", "GOMODCACHE": "original-modules", "GOPATH": "original-path", "GOENV": "off"}), windows: true}
	a, err := j.workerEnv(0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := j.workerEnv(1)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"HOME", "TMPDIR", "TEMP", "USERPROFILE", "APPDATA", "LOCALAPPDATA"} {
		if envValue(a, key) == "" || envValue(a, key) == envValue(b, key) {
			t.Errorf("workers share %s", key)
		}
	}
	for _, key := range []string{"GOCACHE", "GOMODCACHE", "GOPATH", "GOENV"} {
		if envValue(a, key) != envValue(j.env, key) {
			t.Errorf("lost %s", key)
		}
	}
}
func TestRunnerWorkflowRowsSupportDynamicAndLegacyLayouts(t *testing.T) {
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"matrix: ${{ fromJSON(needs.plan.outputs.matrix) }}", "    os: [ubuntu-24.04, macos-latest, windows-latest]\n    partition: [\"indexer:1/2\", \"indexer:2/2\", \"mcp+store\", \"rest\"]\n    include: [{os: ubuntu-24.04, partition: tstypes}, {os: windows-latest, partition: tstypes}, {os: ubuntu-24.04, partition: rest-cli-bench}, {os: macos-latest, partition: rest-cli-bench}, {os: windows-latest, partition: rest-cli-bench}, {os: macos-latest, partition: indexer-race}]\n"} {
		rows, err := WorkflowRows(text, p)
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckLayout(rows, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := WorkflowRows("  exclude:\n", p); err == nil {
		t.Fatal("excluded layout accepted")
	}
}

func TestRunnerRerunSummaryCountsProcessTimeNotTestEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var packages []string
		var first []map[string]any
		var reruns []processResult
		for i := 1; i <= 11; i++ {
			pkg := fmt.Sprintf("example.org/p%d", i)
			packages = append(packages, pkg)
			for _, name := range []string{"TestA", "TestB", ""} {
				first = append(first, map[string]any{"Package": pkg, "Action": "fail", "Test": name})
			}
			reruns = append(reruns, jsonRun(t, 0,
				map[string]any{"Package": pkg, "Action": "pass", "Test": "TestA", "Elapsed": 99},
				map[string]any{"Package": pkg, "Action": "pass", "Test": "TestB", "Elapsed": 99},
				map[string]any{"Package": pkg, "Action": "pass", "Elapsed": 99}))
		}
		j, calls := fakeJob(t, append([]processResult{jsonRun(t, 1, first...)}, reruns...))
		j.partition = "rest-cli-bench"
		j.deadline = time.Now().Add(100 * time.Second)
		run := j.runOverride
		j.runOverride = func(args []string, slot int, tag, dir string) (processResult, error) {
			// First pass takes 10s; the eleven package reruns take 1s through 11s.
			seconds := len(*calls)
			if seconds == 0 {
				seconds = 10
			}
			time.Sleep(time.Duration(seconds) * time.Second)
			return run(args, slot, tag, dir)
		}
		var log bytes.Buffer
		j.stdout = &log
		path := filepath.Join(t.TempDir(), "summary")
		j.env = withEnv(j.env, map[string]string{"GITHUB_STEP_SUMMARY": path})
		if err := j.runRest(packages); err != nil {
			t.Fatal(err)
		}
		if err := j.report(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		summary := string(data)
		if !strings.Contains(summary, "Isolated reruns (rest-cli-bench): 66.000s, processes: 11, not started: 0") ||
			!strings.Contains(summary, "| 11.000 | 24.000 | package | `example.org/p11` | `rerun-10-p11` | pass |\n| 10.000 |") ||
			strings.Count(summary, "| package | `") != 10 || strings.Contains(summary, "rerun-0-p1") || !strings.Contains(log.String(), "rerun-0-p1: pass") {
			t.Fatalf("incorrect process totals, budget or ranking:\n%s\n%s", summary, &log)
		}
	})
}

func TestRunnerRerunBlockedBeforeLaunchCostsNothing(t *testing.T) {
	for _, reason := range []string{"budget exhausted", "cancelled"} {
		for _, scope := range []string{"test", "package"} {
			t.Run(scope+"/"+reason, func(t *testing.T) {
				first := processResult{1, "--- FAIL: TestA (1.0s)\n"}
				if scope == "package" {
					first = jsonRun(t, 1, map[string]any{"Action": "fail"})
				}
				j, _ := fakeJob(t, []processResult{first})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				j.ctx = ctx
				run := j.runOverride
				j.runOverride = func(args []string, slot int, tag, dir string) (processResult, error) {
					if reason == "cancelled" {
						cancel()
					} else {
						j.deadline = time.Now().Add(-time.Second)
					}
					return run(args, slot, tag, dir)
				}
				if scope == "package" {
					if err := j.runRest([]string{"example.org/m/p"}); err == nil {
						t.Fatal("package retry lost its budget or cancellation error")
					}
				} else {
					retry, err := j.runBatch("mcp", "fixture.test", ".", []string{"TestA"}, 0, "b")
					if err != nil {
						t.Fatal(err)
					}
					if err := j.rerunBatches("mcp", "example.org/m/p", "fixture.test", ".", []*retryBatch{retry}); err != nil || len(j.failures) != 1 || !strings.Contains(j.failures[0].Output, timeoutReport) {
						t.Fatalf("lost hard failure: %v %+v", err, j.failures)
					}
				}
				if len(j.retries) != 1 || j.retries[0].started || j.retries[0].elapsed != 0 || j.retries[0].outcome != reason || len(j.flaky) != 0 {
					t.Fatalf("charged an unstarted retry: %+v", j.retries)
				}
				var summary strings.Builder
				j.reportRetries(&summary)
				if !strings.Contains(summary.String(), "0.000s, processes: 0, not started: 1") || !strings.Contains(summary.String(), reason) {
					t.Fatalf("lost blocked retry: %s", summary.String())
				}
			})
		}
	}
}

func TestRunnerReportRetainsFirstFailureUnicodeAndSummary(t *testing.T) {
	var out bytes.Buffer
	summary := filepath.Join(t.TempDir(), "summary")
	j := &job{stdout: &out, env: withEnv(os.Environ(), map[string]string{"GITHUB_STEP_SUMMARY": summary}), durations: map[string]float64{}, flaky: []Evidence{{"first flaky", "first failure: ошибка\n"}}, failures: []Evidence{{"hard failure", raceReport + "\n"}}}
	for i := 0; i < 21; i++ {
		j.durations["group Test"+strconv.Itoa(i)] = float64(i)
	}
	if err := j.report(); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"first failure: ошибка", raceReport, "::warning title=Flaky test::", "::error title=Test failed::"} {
		if !strings.Contains(out.String(), text) {
			t.Errorf("report lost %q", text)
		}
	}
	data, err := os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "Isolated reruns") || bytes.Contains(data, []byte("Isolated reruns")) {
		t.Fatal("empty rerun section in log or summary")
	}
	if !strings.Contains(string(data), "### Flaky") || !strings.Contains(string(data), "### Failed") || strings.Contains(string(data), "`group Test0`") || !strings.Contains(string(data), "`group Test20`") {
		t.Fatal("summary lost failures/slowest20")
	}
}

func TestRunnerRestMixedPackagesKeepHardFailureAttributionAndOrdinaryRetry(t *testing.T) {
	first := jsonRun(t, 1,
		map[string]any{"Action": "pass", "Package": "example.org/a"},
		map[string]any{"Action": "output", "Package": "example.org/b", "Output": "panic: package B crashed\n"},
		map[string]any{"Action": "fail", "Package": "example.org/b"},
		map[string]any{"Action": "output", "Package": "example.org/c", "Test": "TestC", "Output": "ordinary failure C\n"},
		map[string]any{"Action": "fail", "Package": "example.org/c", "Test": "TestC"},
		map[string]any{"Action": "fail", "Package": "example.org/c"})
	second := jsonRun(t, 0, map[string]any{"Action": "pass", "Package": "example.org/c", "Test": "TestC"}, map[string]any{"Action": "pass", "Package": "example.org/c"})
	j, calls := fakeJob(t, []processResult{first, second})
	if err := j.runRest([]string{"example.org/a", "example.org/b", "example.org/c"}); err != nil {
		t.Fatal(err)
	}
	if len(j.failures) != 1 || j.failures[0].Title != "rest example.org/b" || !strings.Contains(j.failures[0].Output, "package B crashed") {
		t.Fatalf("hard failure misattributed: %+v", j.failures)
	}
	if len(j.flaky) != 1 || j.flaky[0].Title != "rest example.org/c TestC" || j.flaky[0].Output != "ordinary failure C\n" {
		t.Fatalf("ordinary retry evidence lost: %+v", j.flaky)
	}
	if cmd := (*calls)[1]; cmd[len(cmd)-1] != "example.org/c" || !slices.Contains(cmd, "-p=1") {
		t.Fatalf("retried wrong package: %v", cmd)
	}
	global := jsonRun(t, 0, map[string]any{"Action": "pass", "Package": "example.org/a"})
	global.output += "panic: unattributed helper\n"
	j, _ = fakeJob(t, []processResult{global})
	if err := j.runRest([]string{"example.org/a"}); err != nil {
		t.Fatal(err)
	}
	if len(j.failures) != 1 || j.failures[0].Title != "rest unattributed hard failure" {
		t.Fatalf("unattributed panic was hidden or spread: %+v", j.failures)
	}
}

// The two indexer shards, each planning from the same census and the
// checked-in duration table, run every compiled test exactly once.
func TestRunnerIndexerShardsRunEachCensusTestOnce(t *testing.T) {
	w, err := weightsFor("indexer")
	if err != nil {
		t.Fatal(err)
	}
	census := slices.Sorted(maps.Keys(w.ms))
	census = append(census[:min(len(census), 300)], "TestAddedSinceTheTableWasMade", "ExampleNotInTheTable")
	var mu sync.Mutex // fakeJob runs two workers
	seen := map[string]int{}
	for shard := 0; shard < 2; shard++ {
		j, _ := fakeJob(t, nil)
		j.runOverride = func(args []string, _ int, _, _ string) (processResult, error) {
			if slices.Contains(args, "-c") {
				return processResult{0, ""}, nil
			}
			if slices.Contains(args, "-test.list") {
				return processResult{0, strings.Join(census, "\n") + "\n"}, nil
			}
			re := regexp.MustCompile(args[slices.Index(args, "-test.run")+1])
			var out strings.Builder
			for _, name := range census {
				if re.MatchString(name) {
					mu.Lock()
					seen[name]++
					mu.Unlock()
					fmt.Fprintf(&out, "--- PASS: %s (0.01s)\n", name)
				}
			}
			return processResult{0, out.String()}, nil
		}
		if err := j.runPackage("indexer", "example.org/gortex/internal/indexer", Partition{Group: "indexer", Shard: shard, Count: 2}, ".", false, nil); err != nil {
			t.Fatal(err)
		}
		if len(j.failures) != 0 {
			t.Fatalf("shard %d failed: %+v", shard, j.failures)
		}
	}
	for _, name := range census {
		if seen[name] != 1 {
			t.Fatalf("%s ran %d times across the two shards", name, seen[name])
		}
	}
}

// shardFile is a test file for file shard k of the mcp group.
func shardFile(k int, body string) string {
	return fmt.Sprintf("//go:build !gortex_mcp_sharded || gortex_mcp_shard%d\n\npackage mcp\n\n%s", k, body)
}

func writeTestFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The scan finds the group's shard tags, counts the untagged test files this
// platform compiles, and lists their top-level funcs. Another group's tags
// are untagged files, and shards must be numbered from 1 without gaps.
func TestReadFileShardsFindsTheShardsAndTheUntaggedTests(t *testing.T) {
	files := map[string]string{
		"helpers_shared_test.go": "package mcp\n\nfunc TestUntagged(t *testing.T) {}\n\nfunc helper() {}\n\ntype fixture struct{}\n\nfunc (fixture) TestMethod() {}\n",
		"external_test.go":       "package mcp_test\n\nfunc TestExternal(t *testing.T) {}\n",
		"ignored_test.go":        "//go:build ignore\n\npackage mcp\n\nfunc TestIgnored(t *testing.T) {}\n",
		"one_test.go":            shardFile(1, "func TestOne(t *testing.T) {}\n"),
		"two_test.go":            "// A comment before the constraint.\n\n" + shardFile(2, "func TestTwo(t *testing.T) {}\n"),
	}
	dir := writeTestFiles(t, files)
	layout, err := readFileShards(dir, "mcp")
	if err != nil {
		t.Fatal(err)
	}
	names := slices.Sorted(maps.Keys(layout.names))
	if layout.count != 2 || layout.untagged != 2 || !slices.Equal(names, []string{"TestExternal", "TestIgnored", "TestUntagged", "helper"}) {
		t.Fatalf("got count=%d untagged=%d names=%v", layout.count, layout.untagged, names)
	}
	if layout, err := readFileShards(dir, "indexer"); err != nil || layout.count != 0 || !layout.names["TestOne"] {
		t.Fatalf("another group's shard files are untagged files: %+v %v", layout, err)
	}
	for _, shards := range [][]int{{2}, {1, 3}} {
		files := map[string]string{"helpers_shared_test.go": files["helpers_shared_test.go"]}
		for _, k := range shards {
			files[fmt.Sprintf("s%d_test.go", k)] = shardFile(k, "")
		}
		if _, err := readFileShards(writeTestFiles(t, files), "mcp"); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("split for shards %v, not 1..N", shards)) {
			t.Fatalf("shards %v: %v", shards, err)
		}
	}
	j, _ := fakeJob(t, nil)
	if err := j.runPackage("mcp", "example.org/gortex/internal/mcp", Partition{Group: "mcp", Shard: 0, Count: 3}, dir, false, nil); err == nil || !strings.Contains(err.Error(), "split into 2 shards, which a 3-way partition cannot share evenly") || len(j.failures) != 1 {
		t.Fatalf("two file shards under a 3-way partition: %v %+v", err, j.failures)
	}
}

// Each file shard builds with its own tags, race flags included, into its own
// binary, and runs every test that binary has, except that the second shard
// leaves the untagged files' tests to the first. Every test runs once, both
// when each shard is its own partition and when a single-shard partition runs
// the file shards in turn.
func TestRunnerFileShardsRunEachCompiledTestOnce(t *testing.T) {
	dir := writeTestFiles(t, map[string]string{
		"helpers_shared_test.go": "package mcp\n\nfunc TestUntagged(t *testing.T) {}\n",
		"one_test.go":            shardFile(1, "func TestOne(t *testing.T) {}\n"),
		"two_test.go":            shardFile(2, "func TestTwo(t *testing.T) {}\n\nfunc TestTwoMore(t *testing.T) {}\n"),
	})
	compiled := map[string][]string{"gortex_mcp_shard1": {"TestOne", "TestUntagged"}, "gortex_mcp_shard2": {"TestTwo", "TestTwoMore", "TestUntagged"}}
	for _, parts := range [][]Partition{{{Group: "mcp", Shard: 0, Count: 2}, {Group: "mcp", Shard: 1, Count: 2}}, {{Group: "mcp", Count: 1}}} {
		seen := map[string]int{}
		binaries := []string{}
		var mu sync.Mutex // fakeJob runs two workers
		for _, part := range parts {
			j, _ := fakeJob(t, nil)
			census, logs := []string{}, map[string]bool{} // one job's logs

			j.runOverride = func(args []string, _ int, tag, _ string) (processResult, error) {
				mu.Lock()
				defer mu.Unlock()
				if logs[tag] {
					t.Errorf("log %s written twice", tag)
				}
				logs[tag] = true
				if slices.Contains(args, "-c") {
					binaries = append(binaries, args[slices.Index(args, "-o")+1])
					shard := fmt.Sprintf("gortex_mcp_shard%d", len(binaries))
					for _, flag := range append([]string{"-tags=gortex_mcp_sharded," + shard}, raceFlags...) {
						if !slices.Contains(args, flag) {
							t.Errorf("build %d lost %s: %v", len(binaries), flag, args)
						}
					}
					census = compiled[shard]
					return processResult{0, ""}, nil
				}
				if slices.Contains(args, "-test.list") {
					return processResult{0, strings.Join(census, "\n") + "\nBenchmarkNotRun\n"}, nil
				}
				re := regexp.MustCompile(args[slices.Index(args, "-test.run")+1])
				var out strings.Builder
				for _, name := range census {
					if re.MatchString(name) {
						seen[name]++
						fmt.Fprintf(&out, "--- PASS: %s (0.01s)\n", name)
					}
				}
				return processResult{0, out.String()}, nil
			}
			if err := j.runPackage("mcp", "example.org/gortex/internal/mcp", part, dir, true, nil); err != nil {
				t.Fatal(err)
			}
			if len(j.failures) != 0 {
				t.Fatalf("%+v failed: %+v", part, j.failures)
			}
		}
		if !maps.Equal(seen, map[string]int{"TestOne": 1, "TestTwo": 1, "TestTwoMore": 1, "TestUntagged": 1}) {
			t.Fatalf("%v: tests ran %v", parts, seen)
		}
		if len(binaries) != 2 || filepath.Base(binaries[0]) == filepath.Base(binaries[1]) {
			t.Fatalf("%v: shard binaries %v", parts, binaries)
		}
	}
}

func TestSplitBatchedRunsSlowRestPackagesAsBatches(t *testing.T) {
	const module = "example.com/m"
	rest, batched := splitBatched([]string{module + "/a", module + "/internal/semantic/tstypes", module + "/internal/semantic/tstypes/sub", module + "/z"}, restBatched, module)
	if !slices.Equal(rest, []string{module + "/a", module + "/internal/semantic/tstypes/sub", module + "/z"}) {
		t.Fatalf("rest = %v", rest)
	}
	if !slices.Equal(batched, []string{module + "/internal/semantic/tstypes"}) {
		t.Fatalf("batched = %v", batched)
	}
	if rest, batched := splitBatched([]string{module + "/a"}, restBatched, module); len(batched) != 0 || len(rest) != 1 {
		t.Fatalf("no batched package expected: rest=%v batched=%v", rest, batched)
	}
}

// The CLI and the load client each held one of the job's CPUs for nearly all of
// its time. They run in batches, each in its own process and worker home.
func TestCLIBenchJobSplitsItsTwoSlowPackagesAcrossTheWorkers(t *testing.T) {
	const module = "example.com/m"
	small, batched := splitBatched([]string{module + "/bench/load", module + "/bench/perf", module + "/cmd/gortex", module + "/cmd/gortex/sub"}, cliBenchBatched, module)
	if !slices.Equal(small, []string{module + "/bench/perf", module + "/cmd/gortex/sub"}) {
		t.Fatalf("small = %v", small)
	}
	if !slices.Equal(batched, []string{module + "/bench/load", module + "/cmd/gortex"}) {
		t.Fatalf("batched = %v", batched)
	}
}

// The retry tests of the CLI package fail beside other test processes, so they
// run once, in the last batch, after every other batch has finished.
func TestRunnerRunsTheCLIRetryTestsAlone(t *testing.T) {
	census := []string{"TestA", "TestB", "TestC", "TestD", "TestFailedRepoRetryOne", "TestFailedRepoRetryTwo"}
	j, _ := fakeJob(t, nil)
	var mu sync.Mutex
	running, seen := 0, map[string]int{}
	j.runOverride = func(args []string, _ int, _, _ string) (processResult, error) {
		if slices.Contains(args, "-c") {
			return processResult{0, ""}, nil
		}
		if slices.Contains(args, "-test.list") {
			return processResult{0, strings.Join(census, "\n") + "\n"}, nil
		}
		re := regexp.MustCompile(args[slices.Index(args, "-test.run")+1])
		mu.Lock()
		running++
		var out strings.Builder
		for _, name := range census {
			if !re.MatchString(name) {
				continue
			}
			seen[name]++
			if strings.HasPrefix(name, "TestFailedRepoRetry") && (running != 1 || seen["TestA"]+seen["TestB"]+seen["TestC"]+seen["TestD"] != 4) {
				t.Errorf("%s ran beside or before other tests: %d running, %v", name, running, seen)
			}
			fmt.Fprintf(&out, "--- PASS: %s (0.01s)\n", name)
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return processResult{0, out.String()}, nil
	}
	if err := j.runPackage("gortex", "example.org/gortex/cmd/gortex", Partition{Group: "gortex", Count: 1}, t.TempDir(), false, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range census {
		if seen[name] != 1 {
			t.Errorf("%s ran %d times", name, seen[name])
		}
	}
	if len(j.failures) != 0 {
		t.Fatal(j.failures)
	}
}

// More jobs than file shards: each job builds one file shard, and the jobs that
// build the same one divide its tests. Every test still runs exactly once, and
// an untagged file's tests only in jobs of the first file shard.
func TestRunnerJobsShareAFileShardAndRunEachTestOnce(t *testing.T) {
	dir := writeTestFiles(t, map[string]string{
		"helpers_shared_test.go": "package mcp\n\nfunc TestUntagged(t *testing.T) {}\n",
		"one_test.go":            shardFile(1, "func TestOne(t *testing.T) {}\n\nfunc TestOneMore(t *testing.T) {}\n"),
		"two_test.go":            shardFile(2, "func TestTwo(t *testing.T) {}\n\nfunc TestTwoMore(t *testing.T) {}\n"),
	})
	compiled := map[string][]string{"gortex_mcp_shard1": {"TestOne", "TestOneMore", "TestUntagged"}, "gortex_mcp_shard2": {"TestTwo", "TestTwoMore", "TestUntagged"}}
	seen, builds := map[string][]int{}, map[string]int{}
	var mu sync.Mutex
	for shard := range 4 {
		j, _ := fakeJob(t, nil)
		var census []string
		j.runOverride = func(args []string, _ int, _, _ string) (processResult, error) {
			mu.Lock()
			defer mu.Unlock()
			if slices.Contains(args, "-c") {
				for tag, names := range compiled {
					if slices.Contains(args, "-tags=gortex_mcp_sharded,"+tag) {
						census = names
						builds[tag]++
					}
				}
				return processResult{0, ""}, nil
			}
			if slices.Contains(args, "-test.list") {
				return processResult{0, strings.Join(census, "\n") + "\n"}, nil
			}
			re := regexp.MustCompile(args[slices.Index(args, "-test.run")+1])
			var out strings.Builder
			for _, name := range census {
				if re.MatchString(name) {
					seen[name] = append(seen[name], shard)
					fmt.Fprintf(&out, "--- PASS: %s (0.01s)\n", name)
				}
			}
			return processResult{0, out.String()}, nil
		}
		if err := j.runPackage("mcp", "example.org/gortex/internal/mcp", Partition{Group: "mcp", Shard: shard, Count: 4}, dir, false, nil); err != nil {
			t.Fatal(err)
		}
		if len(j.failures) != 0 {
			t.Fatalf("job %d failed: %+v", shard, j.failures)
		}
	}
	if !maps.Equal(builds, map[string]int{"gortex_mcp_shard1": 2, "gortex_mcp_shard2": 2}) {
		t.Fatalf("file shard builds: %v", builds)
	}
	for _, name := range []string{"TestOne", "TestOneMore", "TestTwo", "TestTwoMore", "TestUntagged"} {
		if len(seen[name]) != 1 {
			t.Fatalf("%s ran in jobs %v, want one", name, seen[name])
		}
	}
	if seen["TestUntagged"][0]%2 != 0 {
		t.Fatalf("an untagged test ran outside the first file shard: %v", seen)
	}
}
