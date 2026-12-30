package citest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type fixture struct {
	t          *testing.T
	root, base string
	planner    *Planner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, root: t.TempDir()}
	f.planner = NewPlanner(f.root)
	f.write("go.mod", "module example.org/fixture\n\ngo 1.22\nrequire example.org/helper v0.0.0\nreplace example.org/helper => ./internal/thirdparty/helper\n")
	f.pkg("leaf", "func Value() int {return 42}", "TestLeaf")
	f.pkg("consumer", "import \"example.org/fixture/leaf\"\nfunc Value()int{return leaf.Value()}", "TestConsumer")
	f.pkg("indirect", "import \"example.org/fixture/consumer\"\nfunc Value()int{return consumer.Value()}", "TestIndirect")
	f.pkg("testconsumer", "func Value()int{return 42}", "TestTestConsumer")
	f.write("testconsumer/external_test.go", "package testconsumer_test\nimport(\"testing\";\"example.org/fixture/leaf\")\nfunc TestExternalImport(t *testing.T){if leaf.Value()!=42{t.Fatal(\"bad\")}}\n")
	f.pkg("raceconsumer", "func Value()int{return 42}", "TestRaceConsumer")
	f.write("raceconsumer/race_test.go", "//go:build race\n\npackage raceconsumer\nimport(\"testing\";\"example.org/fixture/leaf\")\nfunc TestRaceImport(t *testing.T){if leaf.Value()!=42{t.Fatal(\"bad\")}}\n")
	f.pkg("platform", "func Value()int{return 42}", "TestPlatform")
	f.write("platform/value_windows.go", "package platform\nimport \"example.org/fixture/leaf\"\nvar WindowsValue=leaf.Value()\n")
	f.write("internal/thirdparty/helper/go.mod", "module example.org/helper\n\ngo 1.22\n")
	f.write("internal/thirdparty/helper/helper.go", "package helper\nimport \"example.org/fixture/leaf\"\nfunc Value()int{return leaf.Value()}\n")
	f.pkg("helperconsumer", "func Value()int{return 42}", "TestHelperConsumer")
	f.write("helperconsumer/helper_test.go", "package helperconsumer\nimport(\"testing\";\"example.org/helper\")\nfunc TestHelperImport(t *testing.T){if helper.Value()!=42{t.Fatal(\"bad\")}}\n")
	f.pkg("internal/mcp", "import \"example.org/fixture/leaf\"\nfunc Value()int{return leaf.Value()}", "TestMCP")
	// Every shard of a split package needs a test: two for mcp, four for the indexer.
	f.write("internal/mcp/other_test.go", "package mcp\nimport \"testing\"\nfunc TestOtherMCP(t *testing.T){}\n")
	f.pkg("internal/indexer", "func Value()int{return 42}", "TestIndexer")
	f.write("internal/indexer/other_test.go", "package indexer\nimport \"testing\"\nfunc TestOtherIndexer(t *testing.T){}\nfunc TestLastIndexer(t *testing.T){}\nfunc TestWatchFixture(t *testing.T){}\n")
	f.pkg("internal/graph", "func Value() int { return 42 }", "TestGraphAudit")
	f.pkg("internal/daemon", "func Value() int { return 42 }", "TestLogAudit")
	f.pkg("internal/graph/store_sqlite", "func Value()int{return 42}", "TestStore")
	f.pkg("internal/semantic/tstypes", "func Value()int{return 42}", "TestTSTypes")
	f.git("init", "-q", "-b", "main")
	f.base = f.commit()
	return f
}
func (f *fixture) write(path, text string) {
	f.t.Helper()
	name := filepath.Join(f.root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0600); err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) read(path string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(path)))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}
func (f *fixture) pkg(path, source, test string) {
	name := filepath.Base(path)
	f.write(path+"/value.go", "package "+name+"\n"+source+"\n")
	f.write(path+"/value_test.go", fmt.Sprintf("package %s\nimport \"testing\"\nfunc %s(t *testing.T){if Value()!=42{t.Fatal(\"bad\")}}\n", name, test))
}
func (f *fixture) git(args ...string) string {
	f.t.Helper()
	// Waiting for Git does not wait for detached automatic maintenance. Keep
	// these disposable repos quiescent regardless of host/local configuration.
	all := append([]string{
		"-c", "maintenance.auto=false", "-c", "gc.auto=0",
		"-c", "user.name=CI Fixture", "-c", "user.email=ci@example.org",
	}, args...)
	cmd := exec.CommandContext(f.t.Context(), "git", all...)
	cmd.Dir = f.root
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func (f *fixture) commit() string {
	f.t.Helper()
	f.git("add", "--all")
	f.git("commit", "-qm", "fixture change")
	return f.git("rev-parse", "HEAD")
}
func (f *fixture) change(path string) string {
	f.t.Helper()
	f.write(path, f.read(path)+"\n// changed\n")
	return f.commit()
}
func (f *fixture) plan(head string) Manifest {
	f.t.Helper()
	m, err := f.planner.Plan(f.t.Context(), f.pullRequestEvent(head))
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// pullRequestEvent models the same two-parent checkout Actions tests. The
// existing fixtures have no new main changes, so the merged tree is head's.
func (f *fixture) pullRequestEvent(head string) Event {
	f.t.Helper()
	if head == f.base {
		head = f.git("commit-tree", head+"^{tree}", "-p", head, "-m", "empty pull request")
	}
	tested := f.git("commit-tree", head+"^{tree}", "-p", f.base, "-p", head, "-m", "tested pull request merge")
	f.git("reset", "--hard", tested)
	return Event{Name: "pull_request", Base: f.base, Head: tested, Ref: "refs/pull/17/merge", Author: "fixture-author", PullRequest: &PullRequest{Number: 17, Head: head, Base: f.base, BaseRef: "main"}}
}

// nativeTarget is only for tests that execute a policy target's packages.
func nativeTarget(t *testing.T) string {
	t.Helper()
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	runner, ok := policyRunner(p, runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Skipf("executing a CI policy target's packages requires its native runner; host %s/%s has none", runtime.GOOS, runtime.GOARCH)
	}
	return runner
}
func policyRunner(p Policy, goos, goarch string) (string, bool) {
	for _, target := range p.Targets {
		if target.GOOS == goos && target.GOARCH == goarch {
			return target.Runner, true
		}
	}
	return "", false
}

// Validation reads Go metadata but does not execute the target's packages.
func (f *fixture) useLinuxValidationTarget() string {
	f.planner.Env = withEnv(f.planner.Env, map[string]string{"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "1"})
	return "ubuntu-24.04"
}
func requireAffected(t *testing.T, m Manifest) {
	t.Helper()
	if m.Mode != "affected" {
		t.Fatalf("expected affected mode: %s", m.Reason)
	}
}

func TestSelectionReverseImportsTestsRacePlatformsAndReplaceBridge(t *testing.T) {
	f := newFixture(t)
	head := f.change("leaf/value.go")
	original := f.read("go.mod")
	m := f.plan(head)
	requireAffected(t, m)
	want := []string{"consumer", "helperconsumer", "indirect", "internal/daemon", "internal/graph", "internal/mcp", "leaf", "platform", "raceconsumer", "testconsumer"}
	for i := range want {
		want[i] = "example.org/fixture/" + want[i]
	}
	slices.Sort(want)
	for target, names := range m.Packages {
		if !slices.Equal(names, want) {
			t.Errorf("%s selected %v, want %v", target, names, want)
		}
	}
	// mcp and rest on Linux and Windows; the change is not macOS-sensitive.
	// Two mcp shards and rest, on Linux and Windows.
	if len(m.Matrix.Include) != 6 || len(macOSRows(m)) != 0 {
		t.Fatalf("matrix = %v", m.Matrix)
	}
	if f.read("go.mod") != original {
		t.Fatal("metadata rewrote go.mod")
	}
	if _, err := os.Stat(filepath.Join(f.root, "go.sum")); !os.IsNotExist(err) {
		t.Fatalf("metadata created go.sum: %v", err)
	}
	files, _ := filepath.Glob(filepath.Join(f.root, ".ci-selection-*"))
	if len(files) != 0 {
		t.Fatalf("module scratch leaked: %v", files)
	}
}
func TestSelectionStopsAtTestImports(t *testing.T) {
	f := newFixture(t)
	f.pkg("blank", "func Value() int { return 42 }", "TestBlank")
	f.write("blank/register_test.go", "package blank\nimport _ \"example.org/fixture/leaf\"\n")
	f.write("leaf/reciprocal_test.go", "package leaf_test\nimport _ \"example.org/fixture/blank\"\n")
	f.pkg("windows", "func Value() int { return 42 }", "TestWindows")
	f.write("windows/only_windows_test.go", "package windows_test\nimport _ \"example.org/fixture/leaf\"\n")
	// The fixture already covers external, race-only and replacement-module imports.
	consumers := []string{"blank", "windows", "testconsumer", "raceconsumer", "helperconsumer"}
	for _, pkg := range consumers {
		f.pkg(pkg+"client", fmt.Sprintf("import _ %q\nfunc Value() int { return 42 }", "example.org/fixture/"+pkg), "TestClient")
	}
	f.pkg("daemonclient", "import _ \"example.org/fixture/internal/daemon\"\nfunc Value() int { return 42 }", "TestDaemonClient")
	f.pkg("testclient", "func Value() int { return 42 }", "TestClient")
	f.write("testclient/second_test.go", "package testclient\nimport _ \"example.org/fixture/blank\"\n")
	f.base = f.commit()
	m := f.plan(f.change("leaf/value.go"))
	requireAffected(t, m)
	for target, names := range m.Packages {
		for _, pkg := range consumers {
			owner := "example.org/fixture/" + pkg
			if !slices.Contains(names, owner) || slices.Contains(names, owner+"client") {
				t.Errorf("%s: expected %s but not its client: %v", target, owner, names)
			}
		}
		if !slices.Contains(names, "example.org/fixture/internal/graph") || !slices.Contains(names, "example.org/fixture/internal/daemon") || slices.Contains(names, "example.org/fixture/daemonclient") {
			t.Errorf("%s: source audits must run without propagating: %v", target, names)
		}
		if slices.Contains(names, "example.org/fixture/testclient") {
			t.Errorf("%s: propagated through two test imports: %v", target, names)
		}
	}
}

func TestSelectionProductionPathWinsOverTestPath(t *testing.T) {
	f := newFixture(t)
	// testconsumer's external test imports leaf directly. Its library now
	// reaches leaf by a longer path, through consumer.
	f.write("testconsumer/bridge.go", "package testconsumer\nimport _ \"example.org/fixture/consumer\"\n")
	f.pkg("client", "import _ \"example.org/fixture/testconsumer\"\nfunc Value() int { return 42 }", "TestClient")
	f.commit()
	g, err := f.planner.Discover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	leaf := Change{"M", []string{"leaf/value.go"}}
	bridge := Change{"M", []string{"consumer/value.go"}}
	for _, changes := range [][]Change{{leaf}, {leaf, bridge}, {bridge, leaf}} {
		selected, err := g.Select(f.root, changes)
		if err != nil {
			t.Fatal(err)
		}
		for target := range g.Census {
			if !slices.Contains(selected[target], "example.org/fixture/client") {
				t.Fatalf("%s %v: test import masked production propagation: %v", target, changes, selected[target])
			}
		}
	}
}

func TestSelectionCLIAuditInputs(t *testing.T) {
	f := newFixture(t)
	f.pkg("cmd/gortex", "func Value() int { return 42 }", "TestCLI")
	f.pkg("internal/agents/agentstest", "func Value() int { return 42 }", "TestHelper")
	f.pkg("internal/agents/agentstest/nested", "func Value() int { return 42 }", "TestNested")
	f.pkg("client", "import _ \"example.org/fixture/cmd/gortex\"\nfunc Value() int { return 42 }", "TestClient")
	f.write("docs/agents.md", "adapter count\n")
	f.write("docs/skills.md", "other adapters\n")
	f.write("docs/cli.md", "ordinary guide\n")
	f.base = f.commit()
	const cli = "example.org/fixture/cmd/gortex"
	const helper = "example.org/fixture/internal/agents/agentstest"
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"docs/agents.md", []string{cli}},
		{"docs/skills.md", []string{cli}},
		{"docs/cli.md", []string{}},
		{"internal/agents/agentstest/value.go", []string{cli, helper, "example.org/fixture/internal/graph"}},
		{"internal/agents/agentstest/value_test.go", []string{helper, "example.org/fixture/internal/graph"}},
		{"internal/agents/agentstest/nested/value.go", []string{helper + "/nested", "example.org/fixture/internal/graph"}},
	} {
		f.git("reset", "--hard", f.base)
		head := f.change(tc.path)
		m := f.plan(head)
		requireAffected(t, m)
		if tc.path == "docs/agents.md" || tc.path == "docs/skills.md" {
			// Package eligibility on macOS does not schedule a macOS job.
			want := []MatrixRow{{"ubuntu-24.04", restCLIBenchPartition}, {"windows-latest", restCLIBenchPartition}}
			if m.MacOS.Selected || !slices.Equal(m.Matrix.Include, want) {
				t.Errorf("%s: expected only Linux and Windows CLI jobs, got %+v", tc.path, m)
			}
			labelled := f.planWith(head, macOSLabel)
			requireAffected(t, labelled)
			want = slices.Insert(want, 1, MatrixRow{"macos-latest", restCLIBenchPartition})
			if !labelled.MacOS.Selected || !slices.Equal(labelled.Matrix.Include, want) {
				t.Errorf("%s: ci:macos did not add the macOS CLI job: %+v", tc.path, labelled)
			}
		}
		for _, target := range m.Targets {
			if got := m.Packages[target.Runner]; !slices.Equal(got, tc.want) || m.EmptyOK != (len(tc.want) == 0) {
				t.Errorf("%s on %s: got %v, empty=%t, want %v", tc.path, target.Runner, got, m.EmptyOK, tc.want)
			}
		}
	}
}

func TestSelectionMissingCLIAuditFallsBackToFull(t *testing.T) {
	f := newFixture(t)
	f.write("docs/agents.md", "adapter count\n")
	m := f.plan(f.commit())
	if m.Mode != "full" || m.EmptyOK || !strings.Contains(m.Reason, "docs/agents.md") {
		t.Fatalf("missing CLI audit silently skipped: %+v", m)
	}
}

func TestSelectionMissingSourceAuditFallsBackToFull(t *testing.T) {
	for _, pkg := range []string{"internal/graph", "internal/daemon"} {
		t.Run(pkg, func(t *testing.T) {
			f := newFixture(t)
			// Only the Windows census lacks this package, in both build modes.
			for _, file := range []string{pkg + "/value.go", pkg + "/value_test.go"} {
				f.write(file, "//go:build !windows\n\n"+f.read(file))
			}
			f.base = f.commit()
			m := f.plan(f.change("leaf/value.go"))
			if m.Mode != "full" || !m.Deep || m.EmptyOK || len(m.Matrix.Include) != fullRows(t, false) || !strings.Contains(m.Reason, pkg) || !strings.Contains(m.Reason, "windows-latest") {
				t.Fatalf("missing source audit did not trigger full selection: %+v", m)
			}
			// Even without a test-import cut, the graph audit is mandatory.
			f.git("reset", "--hard", f.base)
			plain := f.plan(f.change("consumer/value.go"))
			if pkg == "internal/daemon" {
				requireAffected(t, plain)
			} else if plain.Mode != "full" || !strings.Contains(plain.Reason, pkg) || !strings.Contains(plain.Reason, "windows-latest") {
				t.Fatalf("missing graph audit did not trigger full selection: %+v", plain)
			}
		})
	}
}

func TestSelectionSourceAuditsCannotMaskMacOSOnlyPackages(t *testing.T) {
	f := newFixture(t)
	f.pkg("cmd/gortex", "func Value() int { return 42 }", "TestCLI")
	// Linux and Windows have no selected packages and need no audits.
	for _, pkg := range []string{"internal/graph", "internal/daemon"} {
		for _, file := range []string{pkg + "/value.go", pkg + "/value_test.go"} {
			f.write(file, "//go:build arm64\n\n"+f.read(file))
		}
	}
	f.write("arm/value_arm64.go", "package arm\n")
	f.write("client/value_arm64.go", "package client\n")
	f.write("client/only_arm64_test.go", "package client\nimport _ \"example.org/fixture/arm\"\n")
	f.base = f.commit()
	m := f.plan(f.change("arm/value_arm64.go"))
	requireAffected(t, m)
	if !m.MacOS.Selected || !slices.Equal(m.Matrix.Include, []MatrixRow{{"macos-latest", "rest"}}) || !slices.Contains(m.Packages["macos-latest"], "example.org/fixture/client") {
		t.Fatalf("source audits displaced the only runnable consumer: %+v", m)
	}
	f.write("docs/skills.md", "other adapters\n")
	mixed := f.plan(f.commit())
	requireAffected(t, mixed)
	want := []MatrixRow{{"macos-latest", "rest"}, {"macos-latest", restCLIBenchPartition}}
	if !mixed.MacOS.Selected || !slices.Equal(mixed.Matrix.Include, want) || !slices.Contains(mixed.Packages["macos-latest"], "example.org/fixture/client") {
		t.Fatalf("CLI audit displaced the only runnable consumer: %+v", mixed)
	}
}

func TestSelectionTestOnlyAndAddedPackage(t *testing.T) {
	f := newFixture(t)
	head := f.change("consumer/value_test.go")
	m := f.plan(head)
	requireAffected(t, m)
	if full := f.planWith(head, "ci:full"); full.Mode != "full" || !full.Deep || !full.MacOS.Selected {
		t.Fatalf("test-only change ignored ci:full: %+v", full)
	}
	f.git("reset", "--hard", f.base)
	production := f.plan(f.change("consumer/value.go"))
	requireAffected(t, production)
	for _, target := range m.Targets {
		if names := m.Packages[target.Runner]; !slices.Equal(names, []string{"example.org/fixture/consumer", "example.org/fixture/internal/graph"}) {
			t.Fatalf("%s test-only selection %v", target.Runner, names)
		}
		if names := production.Packages[target.Runner]; !slices.Equal(names, []string{"example.org/fixture/consumer", "example.org/fixture/indirect", "example.org/fixture/internal/graph"}) {
			t.Fatalf("%s production selection %v", target.Runner, names)
		}
	}
	f.git("reset", "--hard", f.base)
	f.pkg("newpkg", "import \"example.org/fixture/leaf\"\nfunc Value()int{return leaf.Value()}", "TestNew")
	m = f.plan(f.commit())
	requireAffected(t, m)
	for _, target := range m.Targets {
		if names := m.Packages[target.Runner]; !slices.Equal(names, []string{"example.org/fixture/internal/graph", "example.org/fixture/newpkg"}) {
			t.Fatalf("%s added-package selection %v", target.Runner, names)
		}
	}
}
func TestSelectionUnimportedCLIEditKeepsSchemaAudit(t *testing.T) {
	f := newFixture(t)
	f.pkg("cmd/gortex", "func Value() int { return 42 }", "TestCLI")
	f.pkg("graphclient", "import _ \"example.org/fixture/internal/graph\"\nfunc Value() int { return 42 }", "TestGraphClient")
	f.base = f.commit()
	for _, file := range []string{"cmd/gortex/value_test.go", "cmd/gortex/value.go"} {
		f.git("reset", "--hard", f.base)
		m := f.plan(f.change(file))
		requireAffected(t, m)
		for _, target := range m.Targets {
			want := []string{"example.org/fixture/cmd/gortex", "example.org/fixture/internal/graph"}
			if got := m.Packages[target.Runner]; !slices.Equal(got, want) {
				t.Fatalf("%s on %s: got %v, want %v", file, target.Runner, got, want)
			}
		}
	}
}

func TestSelectionTestOnlyEditWithTestConsumerAndCountedDocs(t *testing.T) {
	f := newFixture(t)
	f.pkg("cmd/gortex", "func Value() int { return 42 }", "TestCLI")
	f.write("reader/only_test.go", "package reader\nimport _ \"example.org/fixture/helperconsumer\"\n")
	f.base = f.commit()
	f.write("docs/agents.md", "adapter count\n")
	m := f.plan(f.change("helperconsumer/value_test.go"))
	requireAffected(t, m)
	want := []string{"example.org/fixture/cmd/gortex", "example.org/fixture/helperconsumer", "example.org/fixture/internal/graph"}
	for _, target := range m.Targets {
		if got := m.Packages[target.Runner]; m.Scope != ScopeStandard || !slices.Equal(got, want) {
			t.Fatalf("%s: expected the test owner and both audits, got %v (%s)", target.Runner, got, m.Scope)
		}
	}
}

func TestSelectionTestInputsUseSupportedMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, file, source string
		modify, macOS      bool
	}{
		{"internal", "new_test.go", "package leaf\n", false, false},
		{"external", "new_test.go", "package leaf_test\n", false, false},
		{"modify external", "external_test.go", "package leaf_test\n", true, false},
		{"race", "race_test.go", "//go:build race\n\npackage leaf\n", false, false},
		{"darwin", "only_darwin_test.go", "package leaf_test\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			name := "leaf/" + tc.file
			if tc.modify {
				f.write(name, tc.source)
				f.base = f.commit()
			}
			f.write(name, tc.source+"import \"testing\"\nfunc TestAdded(t *testing.T) {}\n")
			m := f.plan(f.commit())
			requireAffected(t, m)
			if hasMacJobs := len(macOSRows(m)) != 0; m.EmptyOK || m.MacOS.Selected != tc.macOS || hasMacJobs != tc.macOS {
				t.Fatalf("wrong test target selection: %+v", m)
			}
			for _, target := range m.Targets {
				if got := m.Packages[target.Runner]; !slices.Equal(got, []string{"example.org/fixture/internal/graph", "example.org/fixture/leaf"}) {
					t.Fatalf("%s: expected owner and source audit, got %v", target.Runner, got)
				}
			}
		})
	}
}

func TestSelectionTestOwnersNeverBlockProductionPropagation(t *testing.T) {
	f := newFixture(t)
	f.write("leaf/external_test.go", "package leaf_test\n")
	f.pkg("indexclient", "import _ \"example.org/fixture/internal/indexer\"\nfunc Value() int { return 42 }", "TestIndexClient")
	f.base = f.commit()
	f.write("leaf/external_test.go", "package leaf_test\n// changed\n")
	m := f.plan(f.change("internal/indexer/value_test.go"))
	requireAffected(t, m)
	for _, target := range []string{"ubuntu-24.04", "windows-latest"} {
		want := []string{"example.org/fixture/internal/graph", "example.org/fixture/internal/indexer", "example.org/fixture/leaf"}
		if got := m.Packages[target]; !slices.Equal(got, want) {
			t.Fatalf("%s: multiple test owners %v, want %v", target, got, want)
		}
		for _, partition := range []string{"indexer:1/4", "indexer:2/4", "indexer:3/4", "indexer:4/4"} {
			if !slices.Contains(m.Matrix.Include, MatrixRow{target, partition}) {
				t.Fatalf("missing %s %s: %v", target, partition, m.Matrix.Include)
			}
		}
	}

	g, err := f.planner.Discover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	leafTest := Change{"M", []string{"leaf/external_test.go"}}
	consumerTest := Change{"M", []string{"consumer/value_test.go"}}
	leaf := Change{"M", []string{"leaf/value.go"}}
	g.trackedTests, err = f.planner.trackedTestInputs(t.Context(), m.Head, []Change{leafTest, consumerTest})
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range [][]Change{{leafTest, consumerTest, leaf}, {leaf, consumerTest, leafTest}} {
		selected, err := g.Select(f.root, order)
		if err != nil {
			t.Fatal(err)
		}
		for target := range g.Census {
			for _, pkg := range []string{"leaf", "consumer", "indirect", "testconsumer", "helperconsumer"} {
				if !slices.Contains(selected[target], "example.org/fixture/"+pkg) {
					t.Fatalf("%s lost %s with changes %v: %v", target, pkg, order, selected[target])
				}
			}
		}
	}
	g.Census = nil
	if _, err := g.Select(f.root, []Change{leafTest}); err == nil {
		t.Fatal("missing census accepted an empty test selection")
	}
}

func TestSelectionUnsafeTestInputsStayFull(t *testing.T) {
	for _, kind := range []string{"unknown tag", "generated", "policy", "shared asset", "production embed", "internal embed", "external embed", "ambiguous owner", "missing audit"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			name := "consumer/value_test.go"
			switch kind {
			case "production embed", "internal embed", "external embed":
				file, pkg, pattern := "assets.go", "root", "consumer/*_test.go"
				if kind == "internal embed" {
					file, pattern = "assets_test.go", "all:consumer"
				}
				if kind == "external embed" {
					file, pkg = "assets_test.go", "root_test"
				}
				f.write("root.go", "package root\n")
				f.write(file, "package "+pkg+"\nimport \"embed\"\n//go:embed "+pattern+"\nvar data embed.FS\n")
				f.base = f.commit()
			case "missing audit":
				for _, file := range []string{"internal/graph/value.go", "internal/graph/value_test.go"} {
					f.write(file, "//go:build !windows\n\n"+f.read(file))
				}
				f.base = f.commit()
			case "ambiguous owner":
				f.planner.command = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
					data, err := metadataCommand(ctx, dir, env, args...)
					if args[0] == "go" && envValue(env, "GOOS") == "windows" {
						data = bytes.ReplaceAll(data, []byte("example.org/fixture/consumer"), []byte("example.org/fixture/other"))
					}
					return data, err
				}
			case "unknown tag":
				f.write(name, "//go:build unsupported_fixture\n\n"+f.read(name))
			case "generated":
				f.write(name, "// Code generated by fixture. DO NOT EDIT.\n"+f.read(name))
			case "policy":
				f.write("internal/citest/check_test.go", "package citest\n")
			case "shared asset":
				f.write("consumer/testdata/input.json", "{}\n")
			}
			m := f.plan(f.change(name))
			if m.Mode != "full" || m.EmptyOK || !m.Deep || len(m.Matrix.Include) != fullRows(t, m.MacOS.Selected) {
				t.Fatalf("unsafe test input narrowed the selection: %+v", m)
			}
			if strings.Contains(kind, "embed") && !strings.Contains(m.Reason, "embedded") {
				t.Fatalf("embed missed: %s", m.Reason)
			}
		})
	}
}

func TestSelectionResourcesDependenciesAndCIAlwaysFull(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{"leaf/testdata/input.txt", "go.mod", "go.sum", "go.work", "go.work.sum", "internal/thirdparty/helper/go.mod", "internal/thirdparty/helper/go.sum", ".github/workflows/ci.yml", "scripts/ci_policy_test.go", ".github/check.go", "internal/citest/policy.go", "README.md", "unknown.data"} {
		t.Run(path, func(t *testing.T) {
			f.git("reset", "--hard", f.base)
			text := "new input\n"
			if strings.HasSuffix(path, ".go") {
				text = "package cipolicy\n"
			} else if data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(path))); err == nil {
				text = string(data) + "\n"
			}
			f.write(path, text)
			m := f.plan(f.commit())
			// A full-suite fallback on a pull request still leaves macOS out
			// unless the PR asks for it.
			if m.Mode != "full" || !strings.Contains(m.Reason, path) || len(m.Matrix.Include) != fullRows(t, false) || m.MacOS.Selected {
				t.Fatalf("fallback %s %s, macOS %+v", m.Mode, m.Reason, m.MacOS)
			}
		})
	}
}
func TestSelectionDeletesRenamesAndNULPaths(t *testing.T) {
	f := newFixture(t)
	renamed := "leaf/a name\nwith newline.go"
	if runtime.GOOS == "windows" {
		renamed = "leaf/a name with spaces.go"
	}
	f.git("mv", "leaf/value.go", renamed)
	head := f.commit()
	changes, err := f.planner.Changes(t.Context(), f.base, head)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || !slices.Equal(changes[0].Paths, []string{"leaf/value.go", renamed}) {
		t.Fatalf("rename paths %v", changes)
	}
	if f.plan(head).Mode != "full" {
		t.Fatal("rename selected affected mode")
	}
	f.git("reset", "--hard", f.base)
	if err := os.Remove(filepath.Join(f.root, "leaf/value_test.go")); err != nil {
		t.Fatal(err)
	}
	if f.plan(f.commit()).Mode != "full" {
		t.Fatal("delete selected affected mode")
	}
}
func TestSelectionNestedCgoGeneratedAndUnsupportedInputs(t *testing.T) {
	f := newFixture(t)
	cases := map[string]string{"internal/thirdparty/helper/helper.go": "package helper\n// changed\n", "leaf/ignored.go": "//go:build ci_unsupported\n\npackage leaf\n", "leaf/cgo.go": "package leaf\nimport \"C\"\n", "leaf/generated.go": "// Code generated by fixture. DO NOT EDIT.\npackage leaf\n", "leaf/generate.go": "package leaf\n//go:generate echo fixture\n"}
	for path, text := range cases {
		t.Run(path, func(t *testing.T) {
			f.git("reset", "--hard", f.base)
			f.write(path, text)
			m := f.plan(f.commit())
			if m.Mode != "full" || len(m.Matrix.Include) != fullRows(t, false) || m.MacOS.Selected {
				t.Fatalf("unsafe input optimized: %s, macOS %+v", m.Reason, m.MacOS)
			}
		})
	}
}
func TestSelectionEmbeddedGoModificationAndNewGlobMatchFull(t *testing.T) {
	f := newFixture(t)
	f.pkg("embedding/child", "func Value()int{return 42}", "TestEmbeddedChild")
	f.pkg("embedding", "import _ \"embed\"\n//go:embed child/*.go\nvar source string\nfunc Value()int{return 42}", "TestEmbedding")
	f.base = f.commit()
	m := f.plan(f.change("embedding/child/value.go"))
	if m.Mode != "full" || !strings.Contains(m.Reason, "embedded") {
		t.Fatal(m.Reason)
	}
	f.git("reset", "--hard", f.base)
	f.write("embedding/child/new.go", "package child\nfunc Added()int{return 42}\n")
	m = f.plan(f.commit())
	if m.Mode != "full" || !strings.Contains(m.Reason, "embedded") {
		t.Fatal(m.Reason)
	}
}
func TestSelectionMissingBrokenOrUnsupportedMetadataFailsFull(t *testing.T) {
	f := newFixture(t)
	head := f.change("leaf/value.go")
	for _, base := range []string{"", strings.Repeat("0", 40)} {
		m, err := f.planner.Plan(t.Context(), Event{Name: "pull_request", Base: base, Head: head})
		if err != nil || m.Mode != "full" || m.EmptyOK {
			t.Fatalf("invalid comparison: %+v %v", m, err)
		}
	}
	f.write("consumer/value.go", "package consumer\nimport \"example.org/missing\"\n")
	if m := f.plan(f.commit()); m.Mode != "full" {
		t.Fatal(m)
	}
	f.git("reset", "--hard", head)
	f.planner.Env = withEnv(os.Environ(), map[string]string{"GOFLAGS": "-tags=unknown"})
	if f.plan(head).Mode != "full" {
		t.Fatal("unsupported flags selected partial")
	}
	files, _ := filepath.Glob(filepath.Join(f.root, ".ci-selection-*"))
	if len(files) > 0 {
		t.Fatal("module scratch leaked after failure")
	}
}
func TestSelectionMainManualOverridesDependabotAndExplicitEmpty(t *testing.T) {
	f := newFixture(t)
	head := f.change("leaf/value.go")
	for _, event := range []Event{{Name: "push"}, {Name: "workflow_dispatch"}, {Name: "pull_request", Full: true}, {Name: "pull_request", Labels: []string{"ci:full"}}, {Name: "pull_request", Author: "dependabot[bot]"}} {
		event.Base = f.base
		event.Head = head
		m, err := f.planner.Plan(t.Context(), event)
		// A plain push is full without the deep-only macOS race job. A
		// Dependabot PR is full but, like any PR without a label, has no
		// macOS rows.
		macOS := event.Author != "dependabot[bot]"
		want, deep := fullRows(t, macOS), event.Name != "push"
		if !deep {
			want--
		}
		if err != nil || m.Mode != "full" || m.Deep != deep || m.MacOS.Selected != macOS || len(m.Matrix.Include) != want {
			t.Fatalf("override %+v: %+v %v", event, m, err)
		}
		if (m.Benchmark.Action == "run") != (event.Name == "pull_request") || !m.ValidBenchmark() {
			t.Fatalf("%s: unexpected benchmark decision %+v", event.Name, m.Benchmark)
		}
	}
	f.base = head
	m, err := f.planner.Plan(t.Context(), f.pullRequestEvent(head))
	if err != nil {
		t.Fatal(err)
	}
	requireAffected(t, m)
	if !m.EmptyOK || len(m.Matrix.Include) != 0 || m.MacOS.Selected || m.Benchmark.Action != "run" {
		t.Fatal(m)
	}
}
func TestSelectionCLIUsesStablePRAuthorAndOutputsFullPlan(t *testing.T) {
	f := newFixture(t)
	head := f.change("leaf/value.go")
	event := filepath.Join(f.root, "event.json")
	f.write("event.json", `{"pull_request":{"user":{"login":"dependabot[bot]"},"labels":[]}}`)
	mfile := filepath.Join(f.root, "selection.json")
	output := filepath.Join(f.root, "outputs")
	summary := filepath.Join(f.root, "summary")
	env := withEnv(os.Environ(), map[string]string{"GITHUB_EVENT_NAME": "pull_request", "GITHUB_EVENT_PATH": event, "GITHUB_SHA": head, "CI_BASE_SHA": f.base, "GITHUB_ACTOR": "human-rerunner", "CI_FULL_TESTS": "false", "GITHUB_OUTPUT": output, "GITHUB_STEP_SUMMARY": summary})
	var stdout, stderr bytes.Buffer
	if err := RunSelect(t.Context(), f.root, []string{"--output", mfile}, env, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(mfile)
	if err != nil {
		t.Fatal(err)
	}
	m, err := DecodeManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	if m.Mode != "full" || !strings.Contains(m.Reason, "Dependabot") {
		t.Fatal(m)
	}
	if !strings.Contains(f.read("outputs"), "has_tests=true") || !strings.Contains(f.read("summary"), "full") {
		t.Fatal("missing explicit outputs/summary")
	}
}
func TestManifestRejectsStaleCorruptIncompleteAndContextMismatch(t *testing.T) {
	f := newFixture(t)
	m := f.plan(f.change("leaf/value.go"))
	requireAffected(t, m)
	target := f.useLinuxValidationTarget()
	census := m.Census[target]
	if _, err := f.planner.Validate(t.Context(), m, target, census); err != nil {
		t.Fatal(err)
	}
	clone := func() Manifest {
		data, _ := json.Marshal(m)
		var out Manifest
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, edit := range []func(*Manifest){func(v *Manifest) { v.Head = strings.Repeat("0", 40) }, func(v *Manifest) { delete(v.Census, target) }, func(v *Manifest) { v.Matrix = Matrix{Include: []MatrixRow{}} }} {
		bad := clone()
		edit(&bad)
		bad.SHA256 = bad.Seal()
		if _, err := f.planner.Validate(t.Context(), bad, target, census); err == nil {
			t.Fatal("invalid manifest accepted")
		}
	}
	bad := clone()
	bad.Packages[target] = []string{}
	if _, err := f.planner.Validate(t.Context(), bad, target, census); err == nil {
		t.Fatal("tampered manifest accepted")
	}
	if _, err := f.planner.Validate(t.Context(), m, target, census[:len(census)-1]); err == nil {
		t.Fatal("changed census accepted")
	}
	f.planner.Env = withEnv(f.planner.Env, map[string]string{"GOARCH": "unsupported"})
	if _, err := f.planner.Validate(t.Context(), m, target, census); err == nil {
		t.Fatal("changed context accepted")
	}
	data, _ := json.Marshal(m)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "empty_ok")
	data, _ = json.Marshal(fields)
	if _, err := DecodeManifest(data); err == nil {
		t.Fatal("incomplete manifest decoded")
	}
}
func TestPlannerCancellationAndInvalidMetadataDoNotBecomeEmptySuccess(t *testing.T) {
	if _, err := decodePackages(`{"ImportPath":"x","Dir":"x","Incomplete":true}`); err == nil {
		t.Fatal("incomplete graph accepted")
	}
	if changes, err := parseChanges([]byte("R100\x00old name.go\x00new name\nwith newline.go\x00")); err != nil || len(changes) != 1 || changes[0].Paths[1] != "new name\nwith newline.go" {
		t.Fatalf("NUL path parsing: %v %v", changes, err)
	}
	if _, err := parseChanges([]byte("M\x00missing-terminator")); err == nil {
		t.Fatal("invalid diff accepted")
	}
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.planner.Plan(ctx, Event{Name: "pull_request", Base: f.base, Head: f.base})
	if err == nil {
		t.Fatal("cancellation became a successful plan")
	}
}

func TestManifestAffectedEmptyNeverMeansFull(t *testing.T) {
	f := newFixture(t)
	m, err := f.planner.Plan(t.Context(), f.pullRequestEvent(f.base))
	if err != nil {
		t.Fatal(err)
	}
	requireAffected(t, m)
	target := f.useLinuxValidationTarget()
	names, err := f.planner.Validate(t.Context(), m, target, m.Census[target])
	if err != nil || names == nil || len(names) != 0 {
		t.Fatalf("empty affected selection lost its distinction: %v %v", names, err)
	}
	m.Packages[target] = nil
	m.SHA256 = m.Seal()
	if _, err := f.planner.Validate(t.Context(), m, target, m.Census[target]); err == nil {
		t.Fatal("null affected package list accepted")
	}
}

func TestManifestUnlistedHostFullAndAffectedModes(t *testing.T) {
	// Given an unlisted native host, full mode needs no policy census, but
	// affected mode must not use another target's package census.
	f := newFixture(t)
	affected := f.plan(f.change("leaf/value.go"))
	requireAffected(t, affected)
	full, err := f.planner.Plan(t.Context(), Event{Name: "workflow_dispatch", Head: affected.Head})
	if err != nil {
		t.Fatal(err)
	}
	f.planner.Env = withEnv(f.planner.Env, map[string]string{"GOOS": "linux", "GOARCH": "arm64", "CGO_ENABLED": "1"})
	for _, tc := range []struct {
		name, target, wantError string
		manifest                Manifest
	}{
		{"full", "ubuntu-24.04", "", full},
		{"affected unknown target", "linux/arm64", "unknown selection target", affected},
		{"affected borrowed runner", "ubuntu-24.04", "native build context changed; use CI_FULL_TESTS=true to run full", affected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.planner.Validate(t.Context(), tc.manifest, tc.target, affected.Census["ubuntu-24.04"])
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || err.Error() != tc.wantError {
				t.Fatalf("validation error = %v, want %q", err, tc.wantError)
			}
		})
	}
}
