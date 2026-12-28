package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/citest"
)

// This is one concrete, valid affected-PR receipt. Other scenarios alter the
// receipt and invoke the production CLI path, rather than reimplement its rules.
// The PR touches nothing macOS-sensitive, so its plan leaves macOS out.
func affectedPRNeeds() map[string]ciNeed {
	return map[string]ciNeed{
		"plan": {Result: "success", Outputs: map[string]string{
			"mode": "affected", "has_tests": "true", "empty_ok": "false", "macos": "false",
			"scope": "standard", "reason_json": `"changed packages"`, "deep": "false",
			"benchmark": "run", "benchmark_reason": citest.BenchmarkRequiredReason,
			"matrix": `{"include":[{"os":"ubuntu-24.04","partition":"rest"}]}`,
		}},
		"test":               {Result: "success"},
		"smoke":              {Result: "success"},
		"build-native":       {Result: "success"},
		"lint":               {Result: "success"},
		"edit-loop":          {Result: "success"},
		"build-linux-static": {Result: "success"},
		"build-onnx":         {Result: "success"},
		"benchmark":          {Result: "success"},
		"parser-stress":      {Result: "skipped"},
	}
}

func runCIGate(t *testing.T, event string, needs map[string]ciNeed, wantError string) {
	t.Helper()
	payload, err := json.Marshal(needs)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run(string(payload), event, &stdout, &stderr)
	if wantError == "" {
		if code != 0 || !strings.Contains(stdout.String(), "All required CI checks passed") || stderr.Len() != 0 {
			t.Fatalf("gate rejected a valid receipt: exit=%d\nstdout=%s\nstderr=%s", code, &stdout, &stderr)
		}
		return
	}
	if code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "CI result: "+wantError) {
		t.Fatalf("gate must reject for %q: exit=%d\nstdout=%s\nstderr=%s", wantError, code, &stdout, &stderr)
	}
}

func TestCIResultGateAcceptsValidReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, event string
		outputs     map[string]string
		results     map[string]string
	}{
		{name: "affected PR without macOS", event: "pull_request"},
		{name: "unverified query corpus", event: "pull_request", outputs: map[string]string{"benchmark_reason": citest.BenchmarkConfigReason}},
		{name: "affected PR with macOS", event: "pull_request", outputs: map[string]string{"macos": "true"}},
		{name: "explicit empty PR", event: "pull_request",
			outputs: map[string]string{"has_tests": "false", "empty_ok": "true", "matrix": `{"include":[]}`},
			results: map[string]string{"test": "skipped"}},
		// A full PR (a workflow or module change, for one) has no macOS
		// rows unless it asks for them.
		{name: "full PR without macOS", event: "pull_request", outputs: map[string]string{"mode": "full", "deep": "true"},
			results: map[string]string{"smoke": "skipped"}},
		{name: "full main", event: "push", outputs: map[string]string{"mode": "full", "macos": "true", "benchmark": "skip", "benchmark_reason": citest.BenchmarkNonPRReason},
			results: map[string]string{"smoke": "skipped", "benchmark": "skipped"}},
		{name: "full manual", event: "workflow_dispatch", outputs: map[string]string{"mode": "full", "macos": "true", "deep": "true", "benchmark": "skip", "benchmark_reason": citest.BenchmarkNonPRReason},
			results: map[string]string{"smoke": "skipped", "benchmark": "skipped", "parser-stress": "success"}},
		{name: "full nightly", event: "schedule", outputs: map[string]string{"mode": "full", "macos": "true", "deep": "true", "benchmark": "skip", "benchmark_reason": citest.BenchmarkNonPRReason},
			results: map[string]string{"smoke": "skipped", "benchmark": "skipped"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			needs := affectedPRNeeds()
			for key, value := range tc.outputs {
				needs["plan"].Outputs[key] = value
			}
			for job, result := range tc.results {
				needs[job] = ciNeed{Result: result}
			}
			runCIGate(t, tc.event, needs, "")
		})
	}
}

func documentationNeeds() map[string]ciNeed {
	needs := affectedPRNeeds()
	for name := range needs {
		if name != "plan" {
			needs[name] = ciNeed{Result: "skipped"}
		}
	}
	out := needs["plan"].Outputs
	reason, _ := json.Marshal(citest.DocsOnlyReason)
	out["scope"], out["reason_json"] = citest.ScopeDocsOnly, string(reason)
	out["benchmark"], out["benchmark_reason"] = "skip", citest.BenchmarkScopeReason
	out["has_tests"], out["empty_ok"], out["matrix"] = "false", "true", `{"include":[]}`
	return needs
}

func TestCIResultRequiresExactDocsOnlyReceipt(t *testing.T) {
	runCIGate(t, "pull_request", documentationNeeds(), "")
	for key := range documentationNeeds()["plan"].Outputs {
		needs := documentationNeeds()
		delete(needs["plan"].Outputs, key)
		if err := checkCIResult(needs, "pull_request", nil, io.Discard); err == nil {
			t.Fatalf("accepted invalid %s in docs-only receipt", key)
		}
	}
	for key, value := range map[string]string{
		"scope": "unknown", "mode": "full", "deep": "true", "macos": "true", "has_tests": "true", "empty_ok": "false",
		"reason_json": `"no changed files"`, "matrix": `{"include":[{"os":"ubuntu-24.04","partition":"rest"}]}`,
	} {
		t.Run(key, func(t *testing.T) {
			needs := documentationNeeds()
			needs["plan"].Outputs[key] = value
			if err := checkCIResult(needs, "pull_request", nil, io.Discard); err == nil {
				t.Fatalf("accepted invalid %s in docs-only receipt", key)
			}
		})
	}
	// Empty diffs also have zero rows. Changing just the scope must not
	// convert their standard receipt into permission to skip product jobs.
	empty := documentationNeeds()
	empty["plan"].Outputs["reason_json"] = `"explicit empty package selection; standard CI checks still required"`
	runCIGate(t, "pull_request", empty, "invalid test selection scope")
	for _, event := range []string{"push", "schedule", "workflow_dispatch"} {
		runCIGate(t, event, documentationNeeds(), "macOS test partitions must run")
	}
	for job := range documentationNeeds() {
		needs := documentationNeeds()
		delete(needs, job)
		runCIGate(t, "pull_request", needs, job+" must be ")
		for _, result := range []string{"failure", "cancelled", "success", "skipped"} {
			needs := documentationNeeds()
			if result == needs[job].Result {
				continue
			}
			needs[job] = ciNeed{Result: result}
			runCIGate(t, "pull_request", needs, job+" must be ")
		}
	}
}

func benchOnlyNeeds() map[string]ciNeed {
	needs := affectedPRNeeds()
	out := needs["plan"].Outputs
	reason, _ := json.Marshal(citest.BenchOnlyReason)
	out["scope"], out["reason_json"] = citest.ScopeBenchOnly, string(reason)
	out["benchmark"], out["benchmark_reason"] = "skip", citest.BenchmarkScopeReason
	out["matrix"] = `{"include":[{"os":"ubuntu-24.04","partition":"rest-cli-bench"},{"os":"windows-latest","partition":"rest-cli-bench"}]}`
	for _, job := range []string{"smoke", "benchmark", "build-native", "build-linux-static", "build-onnx"} {
		needs[job] = ciNeed{Result: "skipped"}
	}
	return needs
}

func TestCIResultRequiresBenchTestsAndLint(t *testing.T) {
	runCIGate(t, "pull_request", benchOnlyNeeds(), "")
	for job, original := range benchOnlyNeeds() {
		needs := benchOnlyNeeds()
		delete(needs, job)
		runCIGate(t, "pull_request", needs, job+" must be ")
		for _, result := range []string{"failure", "cancelled", "skipped", "success"} {
			if result == original.Result {
				continue
			}
			needs := benchOnlyNeeds()
			needs[job] = ciNeed{Result: result}
			runCIGate(t, "pull_request", needs, job+" must be ")
		}
	}
}

func TestCIResultRequiresBothSchemaAuditRowsWhenPlanned(t *testing.T) {
	needs := benchOnlyNeeds()
	out := needs["plan"].Outputs
	reason, _ := json.Marshal(citest.BenchAuditReason)
	out["reason_json"] = string(reason)
	runCIGate(t, "pull_request", needs, "invalid test selection scope")
	out["matrix"] = `{"include":[{"os":"ubuntu-24.04","partition":"rest"},{"os":"ubuntu-24.04","partition":"rest-cli-bench"},{"os":"windows-latest","partition":"rest"},{"os":"windows-latest","partition":"rest-cli-bench"}]}`
	runCIGate(t, "pull_request", needs, "")
	out["matrix"] = strings.Replace(out["matrix"], "windows-latest", "ubuntu-24.04", 1)
	runCIGate(t, "pull_request", needs, "invalid test selection scope")
}

func TestCIResultRejectsContradictoryBenchScope(t *testing.T) {
	for key := range benchOnlyNeeds()["plan"].Outputs {
		needs := benchOnlyNeeds()
		delete(needs["plan"].Outputs, key)
		if err := checkCIResult(needs, "pull_request", nil, io.Discard); err == nil {
			t.Errorf("missing %s allowed a skip", key)
		}
	}
	for key, value := range map[string]string{
		"scope": "unknown", "mode": "full", "deep": "true", "macos": "true", "empty_ok": "true",
		"reason_json": `"ordinary change"`, "matrix": `{"include":[{"os":"ubuntu-24.04","partition":"rest-cli-bench"}]}`,
	} {
		needs := benchOnlyNeeds()
		needs["plan"].Outputs[key] = value
		if err := checkCIResult(needs, "pull_request", nil, io.Discard); err == nil {
			t.Errorf("invalid %s allowed a skip", key)
		}
	}
	for _, replacement := range []string{"ubuntu-24.04", "macos-latest", "unknown"} {
		needs := benchOnlyNeeds()
		out := needs["plan"].Outputs
		out["matrix"] = strings.Replace(out["matrix"], "windows-latest", replacement, 1)
		runCIGate(t, "pull_request", needs, "invalid test selection scope")
	}
	needs := benchOnlyNeeds()
	out := needs["plan"].Outputs
	out["has_tests"], out["empty_ok"], out["matrix"] = "false", "true", `{"include":[]}`
	needs["test"] = ciNeed{Result: "skipped"}
	runCIGate(t, "pull_request", needs, "invalid test selection scope")
}

func TestCIResultRejectsExchangedScopes(t *testing.T) {
	for _, needs := range []map[string]ciNeed{documentationNeeds(), benchOnlyNeeds()} {
		out := needs["plan"].Outputs
		other := documentationNeeds()["plan"].Outputs
		if out["scope"] == citest.ScopeDocsOnly {
			other = benchOnlyNeeds()["plan"].Outputs
		}
		out["scope"], out["reason_json"] = other["scope"], other["reason_json"]
		runCIGate(t, "pull_request", needs, "invalid test selection scope")
	}
}

func TestCIResultRequiresExactMicrobenchmarkDecision(t *testing.T) {
	unrelated := func() map[string]ciNeed {
		needs := affectedPRNeeds()
		out := needs["plan"].Outputs
		out["benchmark"], out["benchmark_reason"] = "skip", citest.BenchmarkUnrelatedReason
		needs["benchmark"] = ciNeed{Result: "skipped"}
		return needs
	}
	runCIGate(t, "pull_request", unrelated(), "")
	for _, result := range []string{"success", "failure", "cancelled", ""} {
		needs := unrelated()
		needs["benchmark"] = ciNeed{Result: result}
		runCIGate(t, "pull_request", needs, "benchmark must be skipped")
	}
	for _, key := range []string{"benchmark", "benchmark_reason"} {
		needs := unrelated()
		delete(needs["plan"].Outputs, key)
		runCIGate(t, "pull_request", needs, "planning outputs are missing or invalid")
	}
	for _, overrides := range []map[string]string{
		{"benchmark": "run"}, {"benchmark": "optional"}, {"benchmark_reason": ""},
		{"benchmark_reason": citest.BenchmarkRequiredReason}, {"benchmark_reason": citest.BenchmarkConfigReason},
		{"benchmark_reason": citest.BenchmarkScopeReason},
		{"mode": "full", "deep": "true"}, {"macos": "true"},
		{"matrix": `{"include":[{"os":"windows-latest","partition":"rest"}]}`},
		{"has_tests": "false", "empty_ok": "true", "matrix": `{"include":[]}`},
	} {
		needs := unrelated()
		maps.Copy(needs["plan"].Outputs, overrides)
		runCIGate(t, "pull_request", needs, "invalid microbenchmark decision")
	}
	for _, needs := range []map[string]ciNeed{documentationNeeds(), benchOnlyNeeds()} {
		needs["plan"].Outputs["benchmark_reason"] = citest.BenchmarkUnrelatedReason
		runCIGate(t, "pull_request", needs, "invalid microbenchmark decision")
	}
	needs := affectedPRNeeds()
	needs["plan"].Outputs["benchmark"] = "skip"
	needs["benchmark"] = ciNeed{Result: "skipped"}
	runCIGate(t, "pull_request", needs, "invalid microbenchmark decision")
}

func TestCIResultGateRejectsFailedCancelledOrUnexpectedlySkippedJobs(t *testing.T) {
	for job, receipt := range affectedPRNeeds() {
		for _, result := range []string{"failure", "cancelled", "skipped"} {
			if result == receipt.Result {
				continue // parser-stress is legitimately skipped for PRs.
			}
			t.Run(fmt.Sprintf("%s/%s", job, result), func(t *testing.T) {
				needs := affectedPRNeeds()
				changed := needs[job]
				changed.Result = result
				needs[job] = changed
				runCIGate(t, "pull_request", needs, job+" must be ")
			})
		}
	}
}

// The test job's result covers every matrix row, so a selected macOS
// partition that fails fails the gate; an unselected one has no row at all.
func TestCIResultGateRequiresSelectedMacOSPartitions(t *testing.T) {
	needs := affectedPRNeeds()
	needs["plan"].Outputs["macos"] = "true"
	needs["test"] = ciNeed{Result: "failure"}
	runCIGate(t, "pull_request", needs, "test must be success")

	for _, event := range []string{"push", "workflow_dispatch"} {
		needs := affectedPRNeeds()
		needs["plan"].Outputs["mode"] = "full"
		needs["smoke"] = ciNeed{Result: "skipped"}
		needs["benchmark"] = ciNeed{Result: "skipped"}
		if event == "workflow_dispatch" {
			needs["parser-stress"] = ciNeed{Result: "success"}
		}
		runCIGate(t, event, needs, "macOS test partitions must run for "+event)
	}
}

func TestCIResultGateRejectsInvalidPlanningOutputs(t *testing.T) {
	for _, tc := range []struct {
		name, wantError string
		outputs         map[string]string
	}{
		{name: "unvalidated empty", wantError: "empty test selection was not explicitly validated",
			outputs: map[string]string{"mode": "affected", "has_tests": "false", "empty_ok": "false", "macos": "false"}},
		{name: "missing outputs", wantError: "planning outputs are missing or invalid", outputs: map[string]string{}},
		{name: "invalid has_tests", wantError: "planning outputs are missing or invalid",
			outputs: map[string]string{"mode": "affected", "has_tests": "oops", "macos": "false"}},
		{name: "missing macOS decision", wantError: "planning outputs are missing or invalid",
			outputs: map[string]string{"mode": "affected", "has_tests": "true", "empty_ok": "false"}},
		{name: "empty full suite", wantError: "empty test selection was not explicitly validated",
			outputs: map[string]string{"mode": "full", "has_tests": "false", "empty_ok": "true", "macos": "false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			needs := affectedPRNeeds()
			if len(tc.outputs) == 0 {
				needs["plan"] = ciNeed{Result: "success"}
			} else {
				maps.Copy(needs["plan"].Outputs, tc.outputs)
				if _, ok := tc.outputs["macos"]; !ok {
					delete(needs["plan"].Outputs, "macos")
				}
			}
			if tc.outputs["has_tests"] == "false" {
				needs["test"] = ciNeed{Result: "skipped"}
			}
			runCIGate(t, "pull_request", needs, tc.wantError)
		})
	}
}

func TestCIWorkflowWiresSelectionBuildsCoverageAndStableGate(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	lf := strings.ReplaceAll(string(data), "\r\n", "\n")
	_, resultJob, found := strings.Cut(lf, "  ci-result:\n")
	if !found || !strings.Contains(resultJob, "uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5") ||
		!strings.Contains(resultJob, "go-version-file: go.mod") {
		t.Fatal("the final gate must install the repository's pinned Go toolchain")
	}
	for _, tc := range []struct{ name, text string }{
		{"LF", lf},
		{"CRLF", strings.ReplaceAll(lf, "\n", "\r\n")},
	} {
		t.Run(tc.name, func(t *testing.T) { assertCIWorkflowWiring(t, tc.text) })
	}
}

func assertCIWorkflowWiring(t *testing.T, input string) {
	t.Helper()
	// Git may check the workflow out with core.autocrlf on Windows. Match
	// Python read_text's universal-newline behavior on both checkout forms.
	text := strings.ReplaceAll(input, "\r\n", "\n")
	if strings.Contains(text, "python") {
		t.Error("CI selection, execution and validation must use Go commands")
	}
	for _, required := range []string{
		"matrix: ${{ fromJSON(needs.plan.outputs.matrix) }}",
		"CI_FULL_TESTS: ${{ vars.CI_FULL_TESTS }}",
		"CI_BASE_SHA: ${{ github.event.pull_request.base.sha }}",
		"fetch-depth: 0", "--selection test-selection.json",
		"needs.plan.outputs.mode == 'full'", "name: affected-coverage-", "macos: ${{ steps.select.outputs.macos }}",
		"  build-native:\n", "  lint:\n", "  edit-loop:\n", "  build-linux-static:\n", "  build-onnx:\n", "  ci-result:\n",
		"if: ${{ !cancelled() }}", "go test -count=1 ./scripts/ci-result", "run: go run ./scripts/ci-result",
		"go test -count=1 ./internal/citest", "go run ./scripts/ci-select --output test-selection.json",
		"go run ./scripts/ci-test --selection test-selection.json",
		"deep: ${{ steps.select.outputs.deep }}",
		// Without macOS jobs, this is all that checks the macOS build.
		"run: go run ./scripts/ci-darwin-types\n",
		// The macOS build follows the plan's macOS decision.
		"needs.plan.outputs.macos == 'true' && '[\"macos-latest\", \"windows-latest\"]' || '[\"windows-latest\"]'",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("workflow is missing required wiring %q", required)
		}
	}
	events := regexp.MustCompile(`(?m)^    types: \[([^\]]+)\]`).FindStringSubmatch(text)
	if len(events) != 2 {
		t.Fatal("workflow must specify its pull request event types")
	}
	got := make(map[string]bool)
	for _, event := range strings.Split(events[1], ", ") {
		got[event] = true
	}
	want := map[string]bool{"opened": true, "synchronize": true, "reopened": true, "labeled": true, "unlabeled": true}
	if !maps.Equal(got, want) {
		t.Errorf("pull request events = %v, want %v", got, want)
	}
}

func TestCIResultCLIRejectsMissingMalformedOrNonObjectNeeds(t *testing.T) {
	for _, tc := range []struct{ name, payload, want string }{
		{"missing", "", "invalid CI_NEEDS"},
		{"malformed", "{", "invalid CI_NEEDS"},
		{"non-object", "[]", "invalid CI_NEEDS"},
		{"null", "null", "plan must be success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(tc.payload, "pull_request", &stdout, &stderr); code == 0 {
				t.Fatal("invalid CLI input must produce a nonzero exit")
			}
			if stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("unexpected invalid-input response: stdout=%s stderr=%s", &stdout, &stderr)
			}
		})
	}
}

// Nightly and manual runs carry the deep-only work, so the gate refuses them
// when the plan is not deep.
func TestCIResultGateRequiresTheDeepTierForNightlyAndManualRuns(t *testing.T) {
	for _, event := range []string{"schedule", "workflow_dispatch"} {
		needs := affectedPRNeeds()
		needs["plan"].Outputs["mode"] = "full"
		needs["plan"].Outputs["macos"] = "true"
		needs["plan"].Outputs["deep"] = "false"
		needs["smoke"] = ciNeed{Result: "skipped"}
		needs["benchmark"] = ciNeed{Result: "skipped"}
		if event == "workflow_dispatch" {
			needs["parser-stress"] = ciNeed{Result: "success"}
		}
		runCIGate(t, event, needs, "the deep tier must run for "+event)
	}
}
