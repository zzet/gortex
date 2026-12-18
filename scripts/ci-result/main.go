// ci-result reports one stable CI status for the validated test plan.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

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

func checkCIResult(needs map[string]ciNeed, event string) error {
	require := func(name, expected string) error {
		if needs[name].Result != expected {
			return fmt.Errorf("%s must be %s", name, expected)
		}
		return nil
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
		"lint": "success", "build-linux-static": "success", "build-onnx": "success",
		"benchmark": "skipped", "parser-stress": "skipped",
	}
	if outputs["has_tests"] == "false" {
		expected["test"] = "skipped"
	}
	if outputs["scope"] == citest.ScopeDocsOnly {
		expected["lint"] = "skipped"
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
	for _, name := range []string{"test", "smoke", "build-native", "lint", "build-linux-static", "build-onnx", "benchmark", "parser-stress"} {
		if err := require(name, expected[name]); err != nil {
			return err
		}
	}
	return nil
}

func run(payload, event string, stdout, stderr io.Writer) int {
	var needs map[string]ciNeed
	if err := json.Unmarshal([]byte(payload), &needs); err != nil {
		fmt.Fprintf(stderr, "CI result: invalid CI_NEEDS: %v\n", err)
		return 1
	}
	if err := checkCIResult(needs, event); err != nil {
		fmt.Fprintf(stderr, "CI result: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "All required CI checks passed for the validated test selection.")
	return 0
}

func main() {
	os.Exit(run(os.Getenv("CI_NEEDS"), os.Getenv("GITHUB_EVENT_NAME"), os.Stdout, os.Stderr))
}
