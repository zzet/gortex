package citest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBenchmarkQueryCorpusExcludesTests(t *testing.T) {
	if !queryExcludesTests(filepath.Join("..", "..")) {
		t.Fatal(".gortex.yaml changed: re-audit the **/*_test.go exclusion and include overrides, then update the hash in queryExcludesTests")
	}
}

func newBenchmarkFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	config, err := os.ReadFile(filepath.Join("..", "..", ".gortex.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	f.write(".gortex.yaml", string(config))
	f.pkg("internal/parser/languages", `import "example.org/fixture/leaf"
func Value() int { return leaf.Value() }`, "TestParser")
	f.pkg("internal/query", `import "example.org/fixture/leaf"
func Value() int { return leaf.Value() }`, "TestQuery")
	f.pkg("helper", "func Value() int { return 42 }", "TestHelper")
	f.write("internal/query/bench_test.go", `package query_test
import ("testing"; "example.org/fixture/helper")
func BenchmarkQuery(b *testing.B) { if helper.Value() != 42 { b.Fatal("bad input") } }
`)
	f.base = f.commit()
	return f
}

func TestBenchmarkRetainsAffectedRootsAndRuntimeInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, selected string
	}{
		{"internal/parser/languages/value_test.go", "internal/parser/languages"},
		{"internal/query/bench_test.go", "internal/query"},
		{"internal/graph/value_test.go", "internal/graph"},
		{"leaf/value.go", "internal/parser/languages"},
		{"helper/value.go", "internal/query"},
		{"internal/mcp/value.go", "internal/mcp"}, // query corpus, not an import
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			f := newBenchmarkFixture(t)
			// With two owners even a graph edit might look like just an audit.
			f.write("consumer/value_test.go", f.read("consumer/value_test.go")+"\n// changed\n")
			m := f.plan(f.change(tc.path))
			requireAffected(t, m)
			if !slices.Contains(m.Packages["ubuntu-24.04"], m.Module+"/"+tc.selected) || m.Benchmark.Action != "run" {
				t.Fatalf("lost %s: %v, %+v", tc.selected, m.Packages, m.Benchmark)
			}
		})
	}
}

func TestBenchmarkOnlySkipsVerifiedUnrelatedTests(t *testing.T) {
	t.Parallel()
	f := newBenchmarkFixture(t)
	event := f.pullRequestEvent(f.change("leaf/value_test.go"))
	body, err := json.Marshal(eventPayload(event))
	if err != nil {
		t.Fatal(err)
	}
	env := withEnv(eventEnvironment(t, event, body), map[string]string{"GITHUB_OUTPUT": filepath.Join(f.root, "outputs")})
	var stdout, stderr bytes.Buffer
	if err := RunSelect(t.Context(), f.root, []string{"--output", filepath.Join(f.root, "plan.json")}, env, &stdout, &stderr); err != nil {
		t.Fatalf("select: %v: %s", err, &stderr)
	}
	m, err := DecodeManifest([]byte(f.read("plan.json")))
	if err != nil {
		t.Fatal(err)
	}
	if m.Scope != ScopeStandard || m.Benchmark != benchmarkUnrelated || !strings.Contains(stdout.String(), m.Benchmark.Reason) || !strings.Contains(f.read("outputs"), "benchmark=skip\nbenchmark_reason="+m.Benchmark.Reason+"\n") {
		t.Fatalf("expected a verified test-only skip, got %s: %s\n%s", m.Benchmark.Action, m.Benchmark.Reason, &stdout)
	}
	target := f.useLinuxValidationTarget()
	got, err := f.planner.Validate(t.Context(), m, target, m.Census[target])
	if err != nil || !slices.Equal(got, []string{m.Module + "/internal/graph", m.Module + "/leaf"}) {
		t.Fatalf("owner or audit lost: %v, %v", got, err)
	}
	bad := m
	bad.Benchmark.Action = "run"
	if bad.Seal() == m.SHA256 {
		t.Fatal("decision not sealed")
	}
	bad.SHA256 = bad.Seal()
	if _, err := f.planner.Validate(t.Context(), bad, target, m.Census[target]); err == nil {
		t.Fatal("native validation accepted contradictory benchmark evidence")
	}
	bad = m
	bad.Packages[target] = []string{m.Module + "/internal/graph", m.Module + "/internal/query"}
	bad.SHA256 = bad.Seal()
	if _, err := f.planner.Validate(t.Context(), bad, target, m.Census[target]); err == nil {
		t.Fatal("a selected query package kept a benchmark skip in the same partition")
	}
	for _, label := range []string{"ci:full", "ci:macos"} {
		event.Labels = []string{label}
		if override, err := f.planner.Plan(t.Context(), event); err != nil || override.Benchmark.Action != "run" {
			t.Fatalf("%s: %v, %v", label, override.Benchmark, err)
		}
	}
}

func TestBenchmarkUncertainInputsKeepTheJob(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"missing root", "different query corpus", "dropped build tag", "added build tag", "mixed markdown", "unknown resource"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newBenchmarkFixture(t)
			const test = "leaf/value_test.go"
			switch kind {
			case "missing root":
				f.git("rm", "-r", "internal/query")
				f.base = f.commit()
			case "different query corpus":
				f.write(".gortex.yaml", "index: {exclude: []}\n")
				f.base = f.commit()
			case "dropped build tag":
				original := f.read(test)
				f.write(test, "//go:build !race\n\n"+original)
				f.base = f.commit()
				f.write(test, original)
			case "added build tag":
				f.write(test, "//go:build !race\n\n"+f.read(test))
			case "mixed markdown":
				f.write("docs/guide.md", "# New chapter\n")
			case "unknown resource":
				f.write("internal/query/testdata/input.json", "{}\n")
			}
			m := f.plan(f.change(test))
			if m.Benchmark.Action != "run" || (m.Mode == "full") != (kind == "unknown resource") {
				t.Fatalf("%s: %s, %+v", m.Mode, m.Reason, m.Benchmark)
			}
			if kind == "different query corpus" && !strings.Contains(m.Summary(), ".gortex.yaml") {
				t.Fatalf("summary did not explain the changed query corpus: %s", m.Summary())
			}
		})
	}
}

func TestBenchmarkCommandRunsEveryRootAndPropagatesFailure(t *testing.T) {
	t.Parallel()
	f := newBenchmarkFixture(t)
	for _, suffix := range benchmarkRoots {
		dir := strings.TrimPrefix(suffix, "/")
		name := filepath.Base(dir)
		f.write(dir+"/ci_test.go", fmt.Sprintf(`package %s
import "testing"
func TestNotABenchmark(t *testing.T) { t.Fatal("ordinary tests ran") }
func BenchmarkCI(b *testing.B) {
    if b.N != 1 { b.Fatal("wrong iteration count") }
    if %q == "query" { b.Fatal("injected query failure") }
}
`, name, name))
	}
	m := f.plan(f.commit())
	requireAffected(t, m)
	var log bytes.Buffer
	if m.Benchmark.Action != "run" || RunTests(t.Context(), f.root, []string{"--benchmark"}, fixtureEnv(), &log, &log) == nil || !strings.Contains(log.String(), "injected query failure") {
		t.Fatalf("benchmark failure lost: %v\n%s", m.Benchmark, &log)
	}
	if strings.Contains(log.String(), "ordinary tests ran") || strings.Contains(log.String(), "wrong iteration count") {
		t.Fatal(log.String())
	}
	for _, suffix := range benchmarkRoots {
		if !strings.Contains(log.String(), "pkg: "+m.Module+suffix+"\n") {
			t.Fatalf("benchmark command missed %s:\n%s", suffix, &log)
		}
	}
}
