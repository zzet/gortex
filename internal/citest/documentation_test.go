package citest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestDocumentationMixedChangeRetainsGoClosure(t *testing.T) {
	f := newFixture(t)
	goOnly := f.plan(f.change("leaf/value.go"))
	requireAffected(t, goOnly)
	f.write("docs/cli.md", "# CLI\n\nOrdinary prose.\n")
	mixed := f.plan(f.commit())
	requireAffected(t, mixed)
	if mixed.Scope != ScopeStandard || mixed.EmptyOK || !reflect.DeepEqual(mixed.Packages, goOnly.Packages) || !reflect.DeepEqual(mixed.Matrix, goOnly.Matrix) {
		t.Fatalf("documentation changed the Go closure: %+v", mixed)
	}
	mixed.EmptyOK = true
	mixed.SHA256 = mixed.Seal()
	target := f.useLinuxValidationTarget()
	if _, err := f.planner.Validate(t.Context(), mixed, target, mixed.Census[target]); err == nil {
		t.Fatal("nonempty package selection accepted an empty-selection flag")
	}
}

func TestDocumentationOnlySelectionIsExplicitSealedAndValidated(t *testing.T) {
	f := newFixture(t)
	f.write("docs/cli.md", "# CLI\n\nOrdinary prose.\n")
	m := f.plan(f.commit())
	requireAffected(t, m)
	if m.Scope != ScopeDocsOnly || m.Benchmark != benchmarkExempt || !m.EmptyOK || len(m.Matrix.Include) != 0 || m.SHA256 != m.Seal() {
		t.Fatalf("documentation was not an explicit sealed empty selection: %+v", m)
	}
	for target, names := range m.Packages {
		if names == nil || len(names) != 0 {
			t.Fatalf("%s not explicitly empty: %v", target, names)
		}
	}
	target := f.useLinuxValidationTarget()
	if selected, err := f.planner.Validate(t.Context(), m, target, m.Census[target]); err != nil || len(selected) != 0 {
		t.Fatalf("verified empty selection refused: %v %v", selected, err)
	}
	for _, scope := range []string{"", "unknown", ScopeStandard} {
		bad := m
		bad.Scope = scope
		if bad.SHA256 == bad.Seal() {
			t.Fatalf("scope %q was not covered by the seal", scope)
		}
		bad.SHA256 = bad.Seal()
		if _, err := f.planner.Validate(t.Context(), bad, target, bad.Census[target]); err == nil {
			t.Fatalf("accepted contradictory scope %q", scope)
		}
	}
	m.EmptyOK = false
	m.SHA256 = m.Seal()
	if _, err := f.planner.Validate(t.Context(), m, target, m.Census[target]); err == nil {
		t.Fatal("resealed empty selection without explicit approval accepted")
	}
}

func TestAddedBenchmarkReadmeUnionsBothClosures(t *testing.T) {
	f := newFixture(t)
	f.pkg("bench/load", "func Value() int { return 42 }", "TestLoad")
	f.pkg("client", "import \"example.org/fixture/bench/load\"\nfunc Value() int { return load.Value() }", "TestClient")
	f.write("bench/load/fixture.txt", "unrelated\n")
	f.write("bench/load/embed_test.go", "package load\nimport _ \"embed\"\n//go:embed *.txt\nvar fixture string\n")
	f.base = f.commit()
	goOnly := f.plan(f.change("leaf/value.go"))
	requireAffected(t, goOnly)
	f.write("bench/load/README.md", "new instructions\n")
	f.write("docs/cli.md", "ordinary prose\n")
	mixed := f.plan(f.commit())
	requireAffected(t, mixed)
	for _, target := range mixed.Targets {
		want := append(slices.Clone(goOnly.Packages[target.Runner]), "example.org/fixture/bench/load", "example.org/fixture/client")
		slices.Sort(want)
		if got := mixed.Packages[target.Runner]; !slices.Equal(got, want) {
			t.Fatalf("%s mixed closure = %v, want %v", target.Runner, got, want)
		}
	}
}

func TestBenchmarkReadmeUnsafeInputsStayFull(t *testing.T) {
	const path = "bench/load/README.md"
	for _, tc := range []struct{ name, reason string }{
		{"embed", "embedded"}, {"test_embed", "embedded"}, {"external_race_embed", "embedded"},
		{"missing_target", "consistent package owner"}, {"different_owner", "consistent package owner"},
		{"nested_module", "consistent package owner"}, {"ancestor_package", "ancestor"},
		{"invalid_utf8", "UTF-8"}, {"nul", "UTF-8"}, {"untracked_replacement", "tested merge"},
		{"symlink", "tracked blob"}, {"executable", "tracked blob"}, {"rename", "fallback for R"},
		{"schema", "bench/load/schema.json"}, {"dependency", "go.mod"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.name == "missing_target" {
				f.write("bench/load/value_linux.go", "package load\n")
			} else {
				f.pkg("bench/load", "func Value() int { return 42 }", "TestLoad")
			}
			const embed = "import _ \"embed\"\n//go:embed README.md\nvar guide string\n"
			switch tc.name {
			case "embed":
				f.write("bench/load/guide.go", "package load\n"+embed)
			case "test_embed":
				f.write("bench/load/guide_test.go", "package load\n"+embed)
			case "external_race_embed":
				f.write("bench/load/guide_test.go", "//go:build race\n\npackage load_test\n"+strings.Replace(embed, "README.md", "all:*.md", 1))
			case "nested_module":
				f.write("bench/load/go.mod", "module example.org/nested\n\ngo 1.22\n")
			case "ancestor_package":
				f.write("bench/ancestor.go", "package bench\n")
			case "symlink":
				f.git("config", "core.symlinks", "false")
			}
			// Add the symlink rather than changing file type: a T status would
			// fall back before exercising the Git blob mode check.
			if tc.name != "symlink" {
				f.write(path, "original\n")
			}
			f.base = f.commit()
			f.write(path, "updated\n")
			switch tc.name {
			case "different_owner":
				// Simulate competing directory mappings in otherwise complete Go metadata.
				f.planner.command = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
					out, err := metadataCommand(ctx, dir, env, args...)
					if args[0] == "go" && envValue(env, "GOOS") == "windows" {
						out = bytes.ReplaceAll(out, []byte("example.org/fixture/bench/load"), []byte("example.org/fixture/bench/other"))
					}
					return out, err
				}
			case "invalid_utf8":
				f.write(path, "invalid\xff\n")
			case "nul":
				f.write(path, "binary\x00text\n")
			case "rename":
				f.write(path, "original\n")
				f.git("mv", path, "bench/load/guide.md")
			case "schema":
				f.write("bench/load/schema.json", "{}\n")
			case "dependency":
				f.write("go.mod", f.read("go.mod")+"\n")
			}
			f.git("add", "--all")
			switch tc.name {
			case "symlink":
				blob := f.git("hash-object", "-w", "--no-filters", path)
				f.git("update-index", "--cacheinfo", "120000,"+blob+","+path)
			case "executable":
				f.git("update-index", "--chmod=+x", path)
			}
			f.git("commit", "-qm", "change README")
			event := f.pullRequestEvent(f.git("rev-parse", "HEAD"))
			if tc.name == "untracked_replacement" {
				f.git("rm", "--cached", path)
				f.write(path, "untracked\n")
			}
			m, err := f.planner.Plan(t.Context(), event)
			if err != nil || m.Mode != "full" || !m.Deep || m.EmptyOK || !strings.Contains(m.Reason, tc.reason) || len(m.Matrix.Include) != fullRows(t, m.MacOS.Selected) {
				t.Fatalf("expected full fallback for %s: %+v %v", tc.name, m, err)
			}
			if tc.name != "schema" && tc.name != "dependency" && !strings.Contains(m.Reason, path) {
				t.Fatalf("missing fallback path: %s", m.Reason)
			}
		})
	}
}

func TestDocumentationUnsafeOwnershipAndContentStayFull(t *testing.T) {
	for _, name := range []string{"embed", "containing_package", "unsupported_package", "nested_module", "invalid_utf8", "nul", "unknown_non_go"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			path := "docs/cli.md"
			switch name {
			case "embed":
				f.write("root.go", "package root\nimport _ \"embed\"\n//go:embed docs/cli.md\nvar Guide string\n")
			case "containing_package":
				f.pkg("docs", "func Value()int{return 42}", "TestDocs")
			case "unsupported_package":
				f.write("docs/ignored.go", "//go:build unsupported_ci_fixture\n\npackage docs\n")
			case "nested_module":
				path = "docs/manual/cli.md"
				f.write("docs/manual/go.mod", "module example.org/manual\n\ngo 1.22\n")
			}
			// The unsafe ownership exists at the base: only the Markdown changes.
			f.write(path, "original prose\n")
			f.base = f.commit()
			text := "updated prose\n"
			switch name {
			case "invalid_utf8":
				text = "invalid\xff\n"
			case "nul":
				text = "binary\x00input\n"
			}
			f.write(path, text)
			if name == "unknown_non_go" {
				f.write("unknown.data", "unclassified input\n")
			}
			m := f.plan(f.commit())
			if m.Scope != ScopeStandard || m.Mode != "full" || m.EmptyOK || len(m.Matrix.Include) != fullRows(t, false) {
				t.Fatalf("unsafe documentation omitted: %+v", m)
			}
		})
	}
}

func TestDocumentationTrackedSymlinkModeIsNotOrdinaryEvenWithRegularCheckout(t *testing.T) {
	f := newFixture(t)
	f.git("config", "core.symlinks", "false")
	f.git("config", "core.autocrlf", "true")
	f.git("config", "core.safecrlf", "warn")
	f.write("docs/cli.md", "../README.md\n")
	f.git("add", "docs/cli.md")
	// Symlink payloads are raw blobs, not text-converted checkout files.
	// Forced CRLF policy reproduces the warning that polluted CombinedOutput
	// when hash-object applied ordinary Markdown filters on Windows.
	blob := f.git("hash-object", "-w", "--no-filters", "docs/cli.md")
	if !commitSHA.MatchString(blob) {
		t.Fatalf("raw symlink blob hash includes non-identity output: %q", blob)
	}
	f.git("update-index", "--cacheinfo", "120000,"+blob+",docs/cli.md")
	f.git("commit", "-qm", "symlink-mode fixture")
	head := f.git("rev-parse", "HEAD")
	info, err := os.Lstat(filepath.Join(f.root, "docs", "cli.md"))
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("control must use a regular checkout file: %v", err)
	}
	m := f.plan(head)
	if m.Scope != ScopeStandard || m.Mode != "full" || !strings.Contains(m.Reason, "tracked blob") {
		t.Fatalf("Git symlink mode was ignored: %+v", m)
	}
}

func TestDocumentationOverridesAndUnsafeStatusesRemainFull(t *testing.T) {
	f := newFixture(t)
	f.pkg("bench/load", "func Value() int { return 42 }", "TestLoad")
	f.base = f.commit()
	f.write("bench/load/README.md", "instructions\n")
	f.write("docs/cli.md", "ordinary prose\n")
	event := f.pullRequestEvent(f.commit())
	for _, name := range []string{"main", "manual", "label", "override", "dependabot"} {
		e := event
		switch name {
		case "main":
			e.Name = "push"
		case "manual":
			e.Name = "workflow_dispatch"
		case "label":
			e.Labels = []string{"ci:full"}
		case "override":
			e.Full = true
		case "dependabot":
			e.Author = "dependabot[bot]"
		}
		m, err := f.planner.Plan(t.Context(), e)
		// A plain push to main is full but not deep: it leaves out only the
		// macOS watcher race job. Every other override is deep. A Dependabot
		// PR has no label, so it has no macOS rows.
		want := fullRows(t, name != "dependabot")
		if name == "main" {
			want--
		}
		if err != nil || m.Scope != ScopeStandard || m.Mode != "full" || m.EmptyOK || m.Deep != (name != "main") || len(m.Matrix.Include) != want {
			t.Fatalf("%s override ignored: %+v %v", name, m, err)
		}
	}
	for _, change := range []Change{
		{"D", []string{"docs/cli.md"}}, {"R100", []string{"docs/cli.md", "docs/renamed.md"}},
		{"A", []string{"docs/../README.md"}}, {"M", []string{"docs\\cli.md"}},
		{"D", []string{"bench/load/README.md"}}, {"C100", []string{"bench/perf/README.md", "bench/load/README.md"}},
		{"M", []string{"bench/load/guide.md"}}, {"M", []string{"bench/load/readme.md"}},
		{"A", []string{"bench/load/testdata/README.md"}}, {"A", []string{"bench/testdata/README.md"}},
		{"A", []string{"bench/other/../load/README.md"}}, {"A", []string{"bench/unaudited/README.md"}},
	} {
		if ordinaryChange(change) == nil {
			t.Fatalf("unsupported documentation status/path accepted: %+v", change)
		}
	}
}

func TestDocumentationScopeRequiresPositiveEvidence(t *testing.T) {
	f := newFixture(t)
	f.pkg("cmd/gortex", "func Value() int { return 42 }", "TestCLI")
	f.pkg("bench/load", "func Value() int { return 42 }", "TestLoad")
	f.base = f.commit()
	empty := f.plan(f.base)
	requireAffected(t, empty)
	if !empty.EmptyOK || empty.Scope != ScopeStandard {
		t.Fatalf("empty comparison waived product jobs: %+v", empty)
	}
	for _, tc := range []struct{ name, owner string }{
		{"docs/agents.md", "cmd/gortex"},
		{"docs/skills.md", "cmd/gortex"},
		{"bench/load/README.md", "bench/load"},
	} {
		f.git("reset", "--hard", f.base)
		f.write("docs/cli.md", "ordinary prose\n")
		f.write(tc.name, "package input\n")
		m := f.plan(f.commit())
		requireAffected(t, m)
		if m.Scope != ScopeStandard || m.EmptyOK {
			t.Fatalf("%s waived product jobs: %+v", tc.name, m)
		}
		for _, target := range m.Targets {
			if got := m.Packages[target.Runner]; !slices.Equal(got, []string{"example.org/fixture/" + tc.owner}) {
				t.Errorf("%s on %s: selected %v, want only %s", tc.name, target.Runner, got, tc.owner)
			}
		}
	}
	f.git("reset", "--hard", f.base)
	f.write("docs/cli.md", "ordinary prose\n")
	head := f.commit()
	labelled := f.planWith(head, macOSLabel)
	requireAffected(t, labelled)
	if !labelled.MacOS.Selected || labelled.Scope != ScopeStandard {
		t.Fatalf("platform request waived product jobs: %+v", labelled)
	}
	event := f.pullRequestEvent(head)
	f.write("docs/cli.md", "uncommitted replacement\n")
	if m, err := f.planner.Plan(t.Context(), event); err != nil || m.Mode != "full" || m.Scope != ScopeStandard {
		t.Fatalf("dirty documentation qualified: %+v, %v", m, err)
	}
}

func TestDocumentationCLIEmitsExplicitEmptyResultGateInputs(t *testing.T) {
	f := newFixture(t)
	f.write("docs/cli.md", "ordinary prose\n")
	event := f.pullRequestEvent(f.commit())
	body, err := json.Marshal(eventPayload(event))
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "outputs")
	env := withEnv(eventEnvironment(t, event, body), map[string]string{"GITHUB_OUTPUT": output})
	var stdout, stderr bytes.Buffer
	if err := RunSelect(t.Context(), f.root, []string{"--output", filepath.Join(t.TempDir(), "selection.json")}, env, &stdout, &stderr); err != nil {
		t.Fatalf("selection CLI: %v: %s", err, &stderr)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		key, value, _ := strings.Cut(line, "=")
		outputs[key] = value
	}
	var reason string
	if outputs["mode"] != "affected" || outputs["scope"] != ScopeDocsOnly || outputs["deep"] != "false" || outputs["has_tests"] != "false" || outputs["empty_ok"] != "true" || outputs["macos"] != "false" || json.Unmarshal([]byte(outputs["reason_json"]), &reason) != nil || reason != DocsOnlyReason {
		t.Fatalf("invalid documentation receipt: %q", data)
	}
	if !strings.Contains(stdout.String(), reason) || !strings.Contains(stdout.String(), "skipped") || strings.Contains(stdout.String(), "Full lint, builds") {
		t.Fatalf("incorrect job summary: %s", &stdout)
	}
}
