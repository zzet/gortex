// ci-result reports one stable CI status for the validated test plan.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/citest"
)

type ciNeed struct {
	Result  string            `json:"result"`
	Outputs map[string]string `json:"outputs,omitempty"`
}

// Validate the producer's decision before interpreting any skipped jobs. No
// native test runner checks the manifest when the matrix is empty.
func checkPlanOutputs(outputs map[string]string, event string) error {
	for _, key := range []string{"deep", "has_tests", "empty_ok", "macos"} {
		if outputs[key] != "true" && outputs[key] != "false" {
			return fmt.Errorf("planning outputs are missing or invalid: %s", key)
		}
	}
	var m citest.Manifest
	m.Event, m.Mode, m.Scope = event, outputs["mode"], outputs["scope"]
	m.Benchmark = citest.BenchmarkPlan{Action: outputs["benchmark"], Reason: outputs["benchmark_reason"]}
	m.Deep, m.EmptyOK = outputs["deep"] == "true", outputs["empty_ok"] == "true"
	m.MacOS.Selected = outputs["macos"] == "true"
	if len(outputs) != 10 || (m.Mode != "full" && m.Mode != "affected") || json.Unmarshal([]byte(outputs["reason_json"]), &m.Reason) != nil {
		return fmt.Errorf("planning outputs are missing or invalid")
	}
	if event != "pull_request" && !m.MacOS.Selected {
		return fmt.Errorf("macOS test partitions must run for %s", event)
	}
	if (event == "schedule" || event == "workflow_dispatch") && (m.Mode != "full" || !m.Deep) {
		return fmt.Errorf("the deep tier must run for %s", event)
	}
	hasTests := outputs["has_tests"] == "true"
	if !hasTests && (m.Mode != "affected" || !m.EmptyOK) {
		return fmt.Errorf("empty test selection was not explicitly validated")
	}
	if hasTests && m.EmptyOK {
		return fmt.Errorf("nonempty test selection marked empty")
	}
	if m.Mode == "affected" && (event != "pull_request" || m.Deep) || m.Mode == "full" && event == "pull_request" && !m.Deep {
		return fmt.Errorf("inconsistent test selection tier")
	}
	matrix := outputs["matrix"]
	decoder := json.NewDecoder(strings.NewReader(matrix))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m.Matrix); err != nil || m.Matrix.Include == nil || decoder.InputOffset() != int64(len(matrix)) || hasTests != (len(m.Matrix.Include) != 0) {
		return fmt.Errorf("missing or inconsistent test matrix")
	}
	if !m.ValidJobScope() {
		return fmt.Errorf("invalid test selection scope")
	}
	if !m.ValidBenchmark() {
		return fmt.Errorf("invalid microbenchmark decision")
	}
	return nil
}

// runJob is one job of this workflow run, as the Actions API lists it.
type runJob struct {
	Name       string   `json:"name"`
	Conclusion string   `json:"conclusion"`
	RunnerName string   `json:"runner_name"`
	Labels     []string `json:"labels"`
	Steps      []struct {
		Name string `json:"name"`
	} `json:"steps"`
}

// listJobs returns every job of the current run attempt, or an error when
// the list is unavailable.
type listJobs func() ([]runJob, error)

// macOSRunnerNeeds are the gated jobs with macOS rows. GitHub can cancel a
// queued macOS row it never gives a runner ("The job was not acquired by
// Runner of type hosted"); that row never ran, so it says nothing about the
// change.
var macOSRunnerNeeds = []string{"test", "build-native"}

func neverStartedOnMacOS(j runJob) bool {
	macOS := slices.Contains(j.Labels, "macos-latest") || strings.Contains(j.Name, "(macos-latest")
	return macOS && j.Conclusion == "cancelled" && j.RunnerName == "" && len(j.Steps) == 0
}

// unacquiredMacOSRows reports the rows of need that kept it from success
// when every one of them is a macOS row that never got a runner. Any other
// row that did not succeed, or an unreadable job list, keeps the need failed.
func unacquiredMacOSRows(need string, jobs []runJob) ([]string, bool) {
	var rows []string
	for _, j := range jobs {
		if j.Name != need && !strings.HasPrefix(j.Name, need+" (") {
			continue
		}
		switch {
		case j.Conclusion == "success" || j.Conclusion == "skipped":
		case neverStartedOnMacOS(j):
			rows = append(rows, j.Name)
		default:
			return nil, false
		}
	}
	return rows, len(rows) > 0
}

func checkCIResult(needs map[string]ciNeed, event string, jobs listJobs, notice io.Writer) error {
	var listed []runJob
	var listErr error
	listedOnce := false
	require := func(name, expected string) error {
		got := needs[name].Result
		if got == expected {
			return nil
		}
		if expected == "success" && (got == "failure" || got == "cancelled") && slices.Contains(macOSRunnerNeeds, name) && jobs != nil {
			if !listedOnce {
				listed, listErr = jobs()
				listedOnce = true
			}
			if listErr == nil {
				if rows, ok := unacquiredMacOSRows(name, listed); ok {
					fmt.Fprintf(notice, "::warning::%s: macOS rows never got a runner and did not run: %s\n", name, strings.Join(rows, ", "))
					return nil
				}
			}
		}
		if listErr != nil {
			return fmt.Errorf("%s must be %s (job list unavailable: %v)", name, expected, listErr)
		}
		return fmt.Errorf("%s must be %s", name, expected)
	}
	if err := require("plan", "success"); err != nil {
		return err
	}
	outputs := needs["plan"].Outputs
	if err := checkPlanOutputs(outputs, event); err != nil {
		return err
	}
	expected := map[string]string{
		"test": "success", "smoke": "success", "build-native": "success",
		"lint": "success", "edit-loop": "success", "build-linux-static": "success", "build-onnx": "success",
		"benchmark": "skipped", "parser-stress": "skipped",
	}
	if outputs["has_tests"] == "false" {
		expected["test"] = "skipped"
	}
	if outputs["scope"] == citest.ScopeDocsOnly {
		expected["lint"], expected["edit-loop"] = "skipped", "skipped"
	}
	if outputs["scope"] == citest.ScopeDocsOnly || outputs["scope"] == citest.ScopeBenchOnly {
		for _, name := range []string{"smoke", "build-native", "build-linux-static", "build-onnx"} {
			expected[name] = "skipped"
		}
	} else if outputs["mode"] == "full" {
		expected["smoke"] = "skipped"
	}
	if outputs["benchmark"] == "run" {
		expected["benchmark"] = "success"
	}
	if event == "workflow_dispatch" {
		expected["parser-stress"] = "success"
	}
	// Stable ordering also makes receipts with multiple failures diagnostic.
	for _, name := range []string{"test", "smoke", "build-native", "lint", "edit-loop", "build-linux-static", "build-onnx", "benchmark", "parser-stress"} {
		if err := require(name, expected[name]); err != nil {
			return err
		}
	}
	return nil
}

func run(payload, event string, stdout, stderr io.Writer) int {
	return runWithJobs(payload, event, nil, stdout, stderr)
}

func runWithJobs(payload, event string, jobs listJobs, stdout, stderr io.Writer) int {
	var needs map[string]ciNeed
	if err := json.Unmarshal([]byte(payload), &needs); err != nil {
		fmt.Fprintf(stderr, "CI result: invalid CI_NEEDS: %v\n", err)
		return 1
	}
	if err := checkCIResult(needs, event, jobs, stdout); err != nil {
		fmt.Fprintf(stderr, "CI result: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "All required CI checks passed for the validated test selection.")
	return 0
}

// actionsJobs lists the current run attempt's jobs through the Actions API.
// Without the run's identity or a token it returns nil, and the gate stays
// strict.
func actionsJobs(getenv func(string) string, client *http.Client) listJobs {
	api, repo, id, attempt, token := getenv("GITHUB_API_URL"), getenv("GITHUB_REPOSITORY"), getenv("GITHUB_RUN_ID"), getenv("GITHUB_RUN_ATTEMPT"), getenv("GITHUB_TOKEN")
	if api == "" || repo == "" || id == "" || attempt == "" || token == "" {
		return nil
	}
	return func() ([]runJob, error) {
		var all []runJob
		for page := 1; ; page++ {
			req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/repos/%s/actions/runs/%s/attempts/%s/jobs?per_page=100&page=%d", api, repo, id, attempt, page), nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Accept", "application/vnd.github+json")
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := client.Do(req)
			if err != nil {
				return nil, err
			}
			var body struct {
				TotalCount int      `json:"total_count"`
				Jobs       []runJob `json:"jobs"`
			}
			err = json.NewDecoder(resp.Body).Decode(&body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("listing jobs: HTTP %d", resp.StatusCode)
			}
			if err != nil {
				return nil, err
			}
			all = append(all, body.Jobs...)
			if len(body.Jobs) == 0 || len(all) >= body.TotalCount {
				return all, nil
			}
		}
	}
}

func main() {
	jobs := actionsJobs(os.Getenv, &http.Client{Timeout: 30 * time.Second})
	os.Exit(runWithJobs(os.Getenv("CI_NEEDS"), os.Getenv("GITHUB_EVENT_NAME"), jobs, os.Stdout, os.Stderr))
}
