package citest

import (
	"errors"
	"io"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// A plain push to main leaves out only the macOS watcher race job; every
// other full plan keeps the complete layout.
func TestFullMatrixForPushOmitsOnlyTheDarwinRaceJob(t *testing.T) {
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	deep := p.fullMatrixFor(true).Include
	if !slices.Equal(deep, p.FullMatrix().Include) {
		t.Fatalf("deep layout differs from the complete layout: %v", deep)
	}
	push := p.fullMatrixFor(false).Include
	want := slices.DeleteFunc(slices.Clone(deep), func(row MatrixRow) bool { return row == MatrixRow{"macos-latest", darwinRacePartition} })
	if !slices.Equal(push, want) || len(push) != len(deep)-1 {
		t.Fatalf("push layout = %v, want the deep layout without the macOS race job", push)
	}
}

func TestPlanDeepTierByEvent(t *testing.T) {
	f := newFixture(t)
	head := f.base
	hasRace := func(m Manifest) bool {
		return slices.Contains(m.Matrix.Include, MatrixRow{"macos-latest", darwinRacePartition})
	}
	for _, tc := range []struct {
		name  string
		event Event
		deep  bool
	}{
		{"plain push", Event{Name: "push", Head: head, Ref: "refs/heads/main"}, false},
		{"push with CI_FULL_TESTS", Event{Name: "push", Head: head, Ref: "refs/heads/main", Full: true}, true},
		{"nightly", Event{Name: "schedule", Head: head, Ref: "refs/heads/main"}, true},
		{"manual", Event{Name: "workflow_dispatch", Head: head, Ref: "refs/heads/main"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := f.planner.Plan(t.Context(), tc.event)
			if err != nil {
				t.Fatal(err)
			}
			if m.Mode != "full" || m.Deep != tc.deep || hasRace(m) != tc.deep || !m.MacOS.Selected {
				t.Fatalf("mode=%s deep=%t race=%t macOS=%t, want full deep=%t", m.Mode, m.Deep, hasRace(m), m.MacOS.Selected, tc.deep)
			}
			if _, err := f.planner.Validate(t.Context(), m, "", nil); err != nil {
				t.Fatalf("sealed plan does not validate: %v", err)
			}
			flipped := m
			flipped.Deep = !m.Deep
			if _, err := f.planner.Validate(t.Context(), flipped, "", nil); err == nil {
				t.Fatal("a manifest whose deep flag changed after sealing validated")
			}
			flipped.SHA256 = flipped.Seal()
			if _, err := f.planner.Validate(t.Context(), flipped, "", nil); err == nil {
				t.Fatal("a resealed manifest whose deep flag disagrees with its matrix validated")
			}
			state := "omitted"
			if tc.deep {
				state = "included"
			}
			for _, want := range []string{"macOS watcher race job: **" + state, "Bench harness tests: **" + state} {
				if summary := m.Summary(); !strings.Contains(summary, want) {
					t.Fatalf("summary lacks %q:\n%s", want, summary)
				}
			}
		})
	}

	labelled := f.planWith(head, "ci:full")
	if labelled.Mode != "full" || !labelled.Deep || !hasRace(labelled) {
		t.Fatalf("ci:full must plan a deep full run: mode=%s deep=%t race=%t", labelled.Mode, labelled.Deep, hasRace(labelled))
	}
	affected := f.planWith(f.change("leaf/value.go"), macOSLabel)
	requireAffected(t, affected)
	if affected.Deep {
		t.Fatal("an affected plan is never deep")
	}
	affected.Deep = true
	affected.SHA256 = affected.Seal()
	if _, err := f.planner.Validate(t.Context(), affected, "", nil); err == nil || !strings.Contains(err.Error(), "invalid test selection manifest") {
		t.Fatalf("a deep affected manifest validated: %v", err)
	}
}

// An affected pull request that touches the bench harness still tests it.
func TestAffectedBenchChangeSelectsTheBenchHarness(t *testing.T) {
	f := newFixture(t)
	f.pkg("bench/load", "func Value() int { return 42 }", "TestBenchFixture")
	f.write("bench/load/README.md", "original\n")
	f.base = f.commit()
	goOnly := f.plan(f.change("bench/load/value.go"))
	requireAffected(t, goOnly)
	if goOnly.Scope != ScopeStandard {
		t.Fatalf("an importable library at the harness path waived product checks: %+v", goOnly)
	}
	f.write("bench/load/README.md", "updated\n")
	mixed := f.plan(f.commit())
	requireAffected(t, mixed)
	if mixed.Deep || mixed.EmptyOK || !reflect.DeepEqual(mixed.Packages, goOnly.Packages) || !slices.Equal(mixed.Matrix.Include, goOnly.Matrix.Include) {
		t.Fatalf("README changed the Go selection: Go=%+v mixed=%+v", goOnly, mixed)
	}
	if len(mixed.Matrix.Include) != 4 {
		t.Fatalf("unexpected bench jobs: %v", mixed.Matrix.Include)
	}
	for _, target := range []string{"ubuntu-24.04", "windows-latest"} {
		want := []string{"example.org/fixture/bench/load", "example.org/fixture/internal/graph"}
		if !slices.Equal(mixed.Packages[target], want) || !slices.Contains(mixed.Matrix.Include, MatrixRow{target, restCLIBenchPartition}) || !slices.Contains(mixed.Matrix.Include, MatrixRow{target, "rest"}) {
			t.Fatalf("%s should run the bench harness and schema audit: %+v", target, mixed)
		}
	}
	if !strings.Contains(mixed.Summary(), "bench/load/README.md owned by example.org/fixture/bench/load") {
		t.Fatalf("missing README ownership: %s", mixed.Summary())
	}
}

func TestBenchmarkReadmeOnlyRunsFailingOwner(t *testing.T) {
	target := nativeTarget(t)
	f := newFixture(t)
	f.pkg("bench/load", "func Value() int { return 42 }", "TestBenchFixture")
	f.write("bench/load/readme_test.go", `package load
import ("os"; "testing")
func TestReadme(t *testing.T) {
	data, err := os.ReadFile("README.md")
	if err != nil { t.Fatal(err) }
	if string(data) != "valid" { t.Fatal("invalid harness instructions") }
}
`)
	f.write("bench/load/README.md", "valid")
	f.base = f.commit()
	f.write("bench/load/README.md", "broken")
	event := f.pullRequestEvent(f.commit())
	if runtime.GOOS == "darwin" {
		event.Labels = []string{macOSLabel}
	}
	m, err := f.planner.Plan(t.Context(), event)
	if err != nil {
		t.Fatal(err)
	}
	requireAffected(t, m)
	if m.EmptyOK || !slices.Contains(m.Matrix.Include, MatrixRow{target, restCLIBenchPartition}) {
		t.Fatalf("README-only change lost its owner job: %+v", m)
	}
	report, err := RunPartition(t.Context(), RunOptions{
		Root: f.root, Partition: restCLIBenchPartition, SelectionFile: writeManifest(t, f, m), Target: target,
		Race: runtime.GOOS == "linux", Windows: runtime.GOOS == "windows", Workers: 2, Env: fixtureEnv(), Output: io.Discard,
	})
	if !errors.Is(err, ErrTestsFailed) || !slices.ContainsFunc(report.Failures, func(e Evidence) bool {
		return strings.Contains(e.Title, "example.org/fixture/bench/load TestReadme") && strings.Contains(e.Output, "invalid harness instructions")
	}) {
		t.Fatalf("lost the README failure: %v, evidence: %+v", err, report.Failures)
	}
	if _, ok := report.Durations["rest example.org/fixture/bench/load TestBenchFixture"]; !ok {
		t.Fatal("the owner's other tests did not run")
	}
}

func newLoadClientFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.pkg("cmd/gortex", "func Value() int { return 42 }", "TestCLI")
	// The client may link product libraries. The product cannot import main.
	f.write("bench/load/agent_loop.go", `package main
import "example.org/fixture/leaf"
func main() {}
func score() int { return leaf.Value() }
`)
	f.write("bench/load/agent_loop_test.go", `package main
import "testing"
func TestAgentLoop(t *testing.T) {
	if score() != 42 { t.Fatal("incorrect agent-loop score") }
}
`)
	f.write("bench/load/sibling_test.go", "package main\nimport \"testing\"\nfunc TestSibling(t *testing.T) { main() }\n")
	f.base = f.commit()
	return f
}

func TestLoadClientScopeRetainsBothNativeRows(t *testing.T) {
	f := newLoadClientFixture(t)
	f.write("bench/load/new.go", "package main\n")
	f.write("bench/load/agent_loop.go", f.read("bench/load/agent_loop.go")+"\n// changed\n")
	m := f.plan(f.change("bench/load/agent_loop_test.go"))
	requireAffected(t, m)
	want := []MatrixRow{{"ubuntu-24.04", restCLIBenchPartition}, {"windows-latest", restCLIBenchPartition}}
	packages := []string{"example.org/fixture/bench/load"}
	if m.Reason == BenchAuditReason {
		want = []MatrixRow{{"ubuntu-24.04", "rest"}, want[0], {"windows-latest", "rest"}, want[1]}
		packages = append(packages, "example.org/fixture/internal/graph")
	}
	if m.Scope != ScopeBenchOnly || m.Benchmark != benchmarkExempt || m.EmptyOK || m.Deep || m.MacOS.Selected || !slices.Equal(m.Matrix.Include, want) {
		t.Fatalf("unexpected client plan: %+v", m)
	}
	target := f.useLinuxValidationTarget()
	got, err := f.planner.Validate(t.Context(), m, target, m.Census[target])
	if err != nil || !slices.Equal(got, packages) {
		t.Fatalf("native selection %v, %v", got, err)
	}
	bad := m
	bad.Scope = ScopeStandard
	if bad.Seal() == m.SHA256 {
		t.Fatal("scope is not sealed")
	}
	// Adding the product CLI would not change the partition names.
	m.Packages[target] = append(m.Packages[target], "example.org/fixture/cmd/gortex")
	m.SHA256 = m.Seal()
	if _, err := f.planner.Validate(t.Context(), m, target, m.Census[target]); err == nil {
		t.Fatal("a mixed package list kept the bench-only exemption")
	}
}

func TestLoadClientScopeRejectsMixedOrUnverifiedInputs(t *testing.T) {
	for _, tc := range []struct{ path, text string }{
		{"leaf/value.go", "package leaf\nfunc Value() int { return 43 }\n"},
		{"cmd/gortex/extra.go", "package gortex\n"},
		{"bench/other/main.go", "package main\nfunc main() {}\n"},
		{"bench/load/sub/main.go", "package main\nfunc main() {}\n"},
		{"bench/load/testdata/input.json", "{}\n"},
		{"bench/load/schema.go", "package main\n"},
		{"bench/load/report.go", "package main\n"},
		{"bench/load/agent_loop_report.go", "package main\n"},
		{"internal/graph/extra.go", "package graph\n"},
		{"bench/load/generated.go", "// Code generated by fixture. DO NOT EDIT.\npackage main\n"},
		{"bench/load/generate.go", "//go:generate echo fixture\npackage main\n"},
		{"bench/load/agent_loop_fixture.go", "package main\n"},
		{"bench/load/README.md", "usage\n"},
		{"docs/cli.md", "usage\n"},
		{"bench/load/input_linux.go", "package main\n"},
		{"bench/load/input_darwin_test.go", "package main\n"},
		{"bench/load/constraint.go", "//go:build linux || windows || darwin\n\npackage main\n"},
		{"bench/load/acceptance.go", "//go:build acceptance\n\npackage main\n"},
		{"go.sum", "\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			f := newLoadClientFixture(t)
			f.write(tc.path, tc.text)
			m := f.plan(f.change("bench/load/agent_loop.go"))
			switch tc.path {
			case "bench/load/README.md", "docs/cli.md", "bench/load/report.go", "bench/load/agent_loop_report.go", "internal/graph/extra.go":
				requireAffected(t, m)
			case "bench/load/generated.go", "bench/load/generate.go":
				if m.Mode != "full" || !strings.Contains(m.Reason, tc.path) {
					t.Fatalf("generated input did not force full selection: %+v", m)
				}
			}
			if m.Scope != ScopeStandard {
				t.Fatalf("%s waived product checks: %+v", tc.path, m)
			}
		})
	}
}

func TestLoadClientScopeRejectsUnsafeHistory(t *testing.T) {
	const path = "bench/load/extra.go"
	for _, kind := range []string{"rename", "delete", "removed constraint", "executable"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newLoadClientFixture(t)
			source := "package main\n"
			if kind == "removed constraint" {
				source = "//go:build linux\n\n" + source
			}
			f.write(path, source)
			f.base = f.commit()
			switch kind {
			case "rename":
				f.git("mv", path, "bench/load/renamed.go")
			case "delete":
				f.git("rm", path)
			case "removed constraint":
				f.write(path, "package main\n")
				f.git("add", path)
			case "executable":
				f.git("update-index", "--chmod=+x", path)
			}
			f.git("commit", "-qm", kind)
			m := f.plan(f.git("rev-parse", "HEAD"))
			if m.Scope != ScopeStandard {
				t.Fatalf("%s waived product checks: %+v", kind, m)
			}
			if kind == "rename" || kind == "delete" {
				if m.Mode != "full" || !strings.Contains(m.Reason, path) {
					t.Fatalf("%s did not force full selection: %+v", kind, m)
				}
			} else {
				requireAffected(t, m)
			}
		})
	}
}

func TestLoadClientScopeRequiresTestsAndHonorsOverrides(t *testing.T) {
	f := newFixture(t)
	f.write("bench/load/main.go", "package main\nfunc main() {}\n")
	withoutTests := f.plan(f.commit())
	requireAffected(t, withoutTests)
	if withoutTests.Scope != ScopeStandard {
		t.Fatal("a command without test files qualified")
	}
	f = newLoadClientFixture(t)
	head := f.change("bench/load/agent_loop.go")
	for _, label := range []string{macOSLabel, "ci:full"} {
		m := f.planWith(head, label)
		if m.Scope != ScopeStandard || !m.MacOS.Selected || (m.Mode == "full") != (label == "ci:full") {
			t.Fatalf("%s ignored: %+v", label, m)
		}
	}
	event := f.pullRequestEvent(head)
	f.write("bench/load/agent_loop.go", "package main\nfunc main() {}\n")
	if m, err := f.planner.Plan(t.Context(), event); err != nil || m.Scope != ScopeStandard {
		t.Fatalf("dirty client qualified: %+v, %v", m, err)
	}
}

func TestRunnerBenchOnlyKeepsAgentLoopFailures(t *testing.T) {
	target := nativeTarget(t)
	f := newLoadClientFixture(t)
	f.write("bench/load/agent_loop.go", "package main\nfunc main() {}\nfunc score() int { return 0 }\n")
	event := f.pullRequestEvent(f.commit())
	if runtime.GOOS == "darwin" {
		event.Labels = []string{macOSLabel}
	}
	m, err := f.planner.Plan(t.Context(), event)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "darwin" && m.Scope != ScopeBenchOnly {
		t.Fatalf("did not exercise bench-only selection: %+v", m)
	}
	report, err := RunPartition(t.Context(), RunOptions{
		Root: f.root, Partition: restCLIBenchPartition, Target: target, SelectionFile: writeManifest(t, f, m),
		Race: runtime.GOOS == "linux", Windows: runtime.GOOS == "windows", Workers: 2, Env: fixtureEnv(), Output: io.Discard,
	})
	if !errors.Is(err, ErrTestsFailed) || !slices.ContainsFunc(report.Failures, func(e Evidence) bool {
		return strings.Contains(e.Title, "bench/load TestAgentLoop") && strings.Contains(e.Output, "incorrect agent-loop score")
	}) {
		t.Fatalf("lost the agent-loop failure: %v, evidence: %+v", err, report.Failures)
	}
	if _, ok := report.Durations["rest example.org/fixture/bench/load TestSibling"]; !ok {
		t.Fatal("the rest of the harness did not run")
	}
	if _, ok := report.Durations["rest example.org/fixture/cmd/gortex TestCLI"]; ok {
		t.Fatal("the CLI shared a partition but was not selected")
	}
}

func TestRestFilterSkipsBenchAndPlanJobPackagesOnlyOnNonDeepRuns(t *testing.T) {
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	module := "example.org/fixture"
	cli, bench, citest, result, leaf := module+"/cmd/gortex", module+"/bench/load", module+"/internal/citest", module+"/scripts/ci-result", module+"/leaf"
	large := map[string]string{"indexer": module + "/internal/indexer", "mcp": module + "/internal/mcp", "store": module + "/internal/graph/store_sqlite"}
	packages := []string{bench, cli, large["indexer"], citest, large["mcp"], large["store"], leaf, result}
	for _, tc := range []struct {
		name        string
		target      string
		skipBench   bool
		split       bool
		rest, owned []string
	}{
		{"linux push", "ubuntu-24.04", true, true, []string{leaf}, []string{cli}},
		{"linux deep", "ubuntu-24.04", false, true, []string{citest, leaf, result}, []string{bench, cli}},
		{"macOS push", "macos-latest", true, true, []string{citest, leaf, result}, []string{cli}},
		{"windows push", "windows-latest", true, false, []string{cli, citest, leaf, result}, nil},
		{"windows deep", "windows-latest", false, false, []string{bench, cli, citest, leaf, result}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := restFilter{module: module, skipBench: tc.skipBench, skipPlanJob: p.targetGOOS(tc.target) == "linux" && tc.skipBench}
			if got := f.restPackages(packages, large, nil, tc.split); !slices.Equal(got, tc.rest) {
				t.Errorf("rest = %v, want %v", got, tc.rest)
			}
			if !tc.split {
				return
			}
			if got := f.cliBenchPackages(packages, nil); !slices.Equal(got, tc.owned) {
				t.Errorf("CLI and bench = %v, want %v", got, tc.owned)
			}
		})
	}
	// Without a selection (a local run) nothing is filtered.
	if got := (restFilter{module: module}).restPackages(packages, large, nil, false); !slices.Contains(got, bench) || !slices.Contains(got, citest) {
		t.Fatalf("a local run filtered packages: %v", got)
	}
}

// The real runner on the native target: a plain push runs the CLI but not the
// bench harness; a deep run runs both.
func TestRunnerPushSkipsTheBenchHarnessAndDeepRunsRunIt(t *testing.T) {
	target := nativeTarget(t)
	f := newFixture(t)
	f.pkg("cmd/gortex", "func Value() int { return 42 }", "TestCLIFixture")
	f.pkg("bench/load", "func Value() int { return 42 }", "TestBenchFixture")
	head := f.commit()
	partition := restCLIBenchPartition
	const cliTest, benchTest = "rest example.org/fixture/cmd/gortex TestCLIFixture", "rest example.org/fixture/bench/load TestBenchFixture"
	for _, tc := range []struct {
		event string
		bench bool
	}{
		{"push", false},
		{"schedule", true},
	} {
		m, err := f.planner.Plan(t.Context(), Event{Name: tc.event, Head: head, Ref: "refs/heads/main"})
		if err != nil {
			t.Fatal(err)
		}
		selection := writeManifest(t, f, m)
		report, err := RunPartition(t.Context(), RunOptions{
			Root: f.root, Partition: partition, SelectionFile: selection, Target: target,
			Windows: runtime.GOOS == "windows", Workers: 2, Env: fixtureEnv(), Output: io.Discard,
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.event, err)
		}
		if _, ran := report.Durations[cliTest]; !ran {
			t.Fatalf("%s: the CLI tests did not run: %v", tc.event, report.Durations)
		}
		if _, ran := report.Durations[benchTest]; ran != tc.bench {
			t.Fatalf("%s: bench harness ran=%t, want %t: %v", tc.event, ran, tc.bench, report.Durations)
		}
	}
}
