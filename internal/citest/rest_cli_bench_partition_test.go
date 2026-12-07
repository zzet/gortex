package citest

import (
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestPolicyCLIAndBenchHaveIndependentPartitions(t *testing.T) {
	policy, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	ubuntu := MatrixRow{"ubuntu-24.04", "rest-cli-bench"}
	darwin := MatrixRow{"macos-latest", "rest-cli-bench"}
	full := policy.FullMatrix().Include
	var cliRows []MatrixRow
	for _, row := range full {
		if row.Partition == ubuntu.Partition {
			cliRows = append(cliRows, row)
		}
	}
	if !slices.Equal(cliRows, []MatrixRow{ubuntu, darwin}) {
		t.Fatalf("full CI must include one CLI and bench job each for Ubuntu and macOS: %v", cliRows)
	}
	if err := CheckLayout(full, policy); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]MatrixRow{
		slices.DeleteFunc(slices.Clone(full), func(row MatrixRow) bool { return row == ubuntu }),
		slices.DeleteFunc(slices.Clone(full), func(row MatrixRow) bool { return row == darwin }),
		append(slices.Clone(full), ubuntu),
		append(slices.Clone(full), darwin),
		append(slices.Clone(full), MatrixRow{"windows-latest", ubuntu.Partition}),
	} {
		if err := CheckLayout(bad, policy); err == nil {
			t.Fatalf("invalid CLI ownership passed: %v", bad)
		}
	}
	for _, spec := range []string{"rest-cli-bench+rest", "rest+rest-cli-bench", "rest-cli-bench:1/1", "rest-cli"} {
		if _, err := ParsePartition(spec, policy); err == nil {
			t.Fatalf("independent CLI partition joined or sharded: %s", spec)
		}
	}
}

func TestPolicyCLIAndBenchSelectionPreservesPlatformOwnership(t *testing.T) {
	policy, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	module := "example.org/fixture"
	cli, bench, other := module+"/cmd/gortex", module+"/bench/load", module+"/internal/hooks"
	for _, row := range []struct {
		name     string
		packages []string
		split    []string
		windows  []string
	}{
		{"CLI only", []string{cli}, []string{"rest-cli-bench"}, []string{"rest"}},
		{"bench only", []string{bench}, []string{"rest-cli-bench"}, []string{"rest"}},
		{"CLI and bench", []string{cli, bench}, []string{"rest-cli-bench"}, []string{"rest"}},
		{"ordinary only", []string{other}, []string{"rest"}, []string{"rest"}},
		{"mixed", []string{cli, bench, other}, []string{"rest", "rest-cli-bench"}, []string{"rest"}},
		// A package merely named like the harness is not under bench/.
		{"bench lookalike", []string{module + "/internal/bench"}, []string{"rest"}, []string{"rest"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			selected := map[string][]string{}
			for _, target := range policy.Targets {
				selected[target.Runner] = row.packages
			}
			byTarget := map[string][]string{}
			for _, job := range policy.SelectedMatrix(module, selected).Include {
				byTarget[job.OS] = append(byTarget[job.OS], job.Partition)
			}
			for _, target := range policy.Targets {
				want := row.windows
				if target.Runner == "ubuntu-24.04" || target.Runner == "macos-latest" {
					want = row.split
				}
				if !slices.Equal(byTarget[target.Runner], want) {
					t.Errorf("%s selected %v, want %v", target.Runner, byTarget[target.Runner], want)
				}
			}
		})
	}
}

func TestRunnerCLISplitRejectsIncompatibleFullSelection(t *testing.T) {
	f := newFixture(t)
	f.pkg("cmd/gortex", "func Value() int { return 42 }", "TestCLIFixture")
	head := f.commit()
	manifest, err := f.planner.Plan(t.Context(), Event{Name: "push", Head: head})
	if err != nil || manifest.Mode != "full" {
		t.Fatalf("expected a sealed full selection: %v %v", manifest.Mode, err)
	}
	selection := writeManifest(t, f, manifest)
	for _, target := range []struct {
		runner, goos string
	}{
		{"ubuntu-24.04", "linux"},
		{"macos-latest", "darwin"},
	} {
		for _, partition := range []string{"rest", "rest-cli-bench"} {
			for _, windows := range []bool{false, true} {
				if runtime.GOOS == target.goos && !windows {
					continue
				}
				report, err := RunPartition(t.Context(), RunOptions{
					Root: f.root, Partition: partition, SelectionFile: selection, Target: target.runner,
					Windows: windows, Workers: 1, Env: fixtureEnv(), Output: io.Discard,
				})
				if err == nil || !strings.Contains(strings.ToLower(err.Error()), "requires native "+target.goos) || report.Scratch != "" {
					t.Errorf("%s %s accepted an incompatible full selection (Windows=%t): %s %v", target.runner, partition, windows, report.Scratch, err)
				}
			}
		}
	}
}
