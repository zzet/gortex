package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newFixtureCorpus commits n Go files of 60 lines each, plus a short file and
// a test file that the fixture must never pick.
func newFixtureCorpus(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(rel, body string) {
		t.Helper()
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	long := func(pkg string, i int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "package %s\n\n", pkg)
		for f := range 14 {
			fmt.Fprintf(&b, "func F%d_%d() int {\n\tx := %d\n\treturn x\n}\n", i, f, f)
		}
		return b.String()
	}
	git("init", "-q", "-b", "main")
	for i := range n {
		write(fmt.Sprintf("pkg/f%02d.go", i), long("pkg", i))
	}
	write("pkg/short.go", "package pkg\n")
	write("pkg/f00_test.go", long("pkg", 99))
	git("add", ".")
	git("commit", "-q", "-m", "base")
	return dir
}

func TestPrepareDirtyFixtureBuildsTheDocumentedDirtyTree(t *testing.T) {
	corpus := newFixtureCorpus(t, dirtyFixtureModified+1+2)
	fx, err := prepareDirtyFixture(corpus, 2)
	if err != nil {
		t.Fatalf("prepareDirtyFixture: %v", err)
	}
	cleaned := false
	t.Cleanup(func() {
		if !cleaned {
			fx.cleanup()
		}
	})

	if len(fx.modified) != dirtyFixtureModified || fx.deleted == "" || len(fx.writerFiles) != 2 {
		t.Fatalf("fixture shape = %d modified, deleted %q, %d writer files", len(fx.modified), fx.deleted, len(fx.writerFiles))
	}
	for _, rel := range append(append([]string{}, fx.modified...), fx.deleted) {
		if strings.HasSuffix(rel, "_test.go") || rel == "pkg/short.go" {
			t.Fatalf("fixture picked an excluded file: %s", rel)
		}
	}

	// git sees exactly the dirty tree the lanes are documented to diff:
	// dirtyFixtureHunks hunks per modified file, one deletion, one hunk per
	// writer file.
	out, err := gitOutput(fx.root, "diff", "--unified=0", "--name-status")
	if err != nil {
		t.Fatalf("git diff: %v: %s", err, out)
	}
	status := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			status[fields[1]] = fields[0]
		}
	}
	if status[fx.deleted] != "D" {
		t.Fatalf("deleted file status = %q in\n%s", status[fx.deleted], out)
	}
	if len(status) != dirtyFixtureModified+1+len(fx.writerFiles) {
		t.Fatalf("changed files = %d, want %d:\n%s", len(status), dirtyFixtureModified+1+len(fx.writerFiles), out)
	}
	for _, rel := range fx.modified {
		patch, err := gitOutput(fx.root, "diff", "--unified=0", "--", rel)
		if err != nil {
			t.Fatalf("git diff %s: %v", rel, err)
		}
		if hunks := strings.Count(patch, "\n@@ "); hunks != dirtyFixtureHunks {
			t.Fatalf("%s has %d hunks, want %d:\n%s", rel, hunks, dirtyFixtureHunks, patch)
		}
	}
	for i, abs := range fx.writerFiles {
		data, err := os.ReadFile(abs)
		if err != nil || !strings.Contains(string(data), writerToggle(i, 0)) {
			t.Fatalf("writer file %s lacks its toggle line (err %v)", abs, err)
		}
	}

	// The corpus work tree is untouched, and cleanup unregisters the linked
	// worktree.
	if out, err := gitOutput(corpus, "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("corpus work tree changed: %v %q", err, out)
	}
	fx.cleanup()
	cleaned = true
	if _, err := os.Stat(fx.root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture root still exists after cleanup: %v", err)
	}
	if out, _ := gitOutput(corpus, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
		t.Fatalf("linked worktree still registered:\n%s", out)
	}
}

func TestDirtyFixtureCandidatesSkipTrackedSymlinks(t *testing.T) {
	corpus := newFixtureCorpus(t, 1)
	link := filepath.Join(corpus, "pkg", "candidate.go")
	if err := os.Symlink("f00.go", link); err != nil {
		if errors.Is(err, os.ErrPermission) {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if out, err := gitOutput(corpus, "add", "--", "pkg/candidate.go"); err != nil {
		t.Fatalf("stage fixture link: %v: %s", err, out)
	}

	root, err := os.OpenRoot(corpus)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	candidates, err := dirtyFixtureCandidates(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0] != "pkg/f00.go" {
		t.Fatalf("candidates = %v, want only pkg/f00.go", candidates)
	}
}

func TestPrepareDirtyFixtureRefusesASmallCorpus(t *testing.T) {
	corpus := newFixtureCorpus(t, dirtyFixtureModified)
	if fx, err := prepareDirtyFixture(corpus, 0); err == nil {
		fx.cleanup()
		t.Fatal("a corpus without a file to delete was accepted")
	}
	if out, _ := gitOutput(corpus, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
		t.Fatalf("a refused fixture left its worktree registered:\n%s", out)
	}
}

func TestCollectPhasesReadsTimingsOnlyFromJSON(t *testing.T) {
	phases := map[string][]time.Duration{}
	collectPhases(`{"risk":"LOW","timings_ms":{"git_diff":12.5,"impact":3}}`, phases)
	collectPhases(`{"risk":"LOW"}`, phases)
	collectPhases("relations: pending (1 files)\nrisk: LOW", phases)
	collectPhases("", phases)
	if len(phases) != 2 || len(phases["git_diff"]) != 1 || phases["git_diff"][0] != 12500*time.Microsecond {
		t.Fatalf("phases = %v", phases)
	}
	p50, _, p99 := phasePercentiles(phases)
	if p50["impact"] != 3 || p99["git_diff"] != 12.5 {
		t.Fatalf("percentiles p50=%v p99=%v", p50, p99)
	}
	if a, b, c := phasePercentiles(nil); a != nil || b != nil || c != nil {
		t.Fatal("no phases must render no phase maps")
	}
}

func TestIsAbandonedMatchesOnlyTheDeadlineWrapper(t *testing.T) {
	abandoned := `tool "detect_changes" exceeded its 58.997s deadline and was abandoned so the session stays responsive.`
	if !isAbandoned(abandoned, errors.New("tool error: "+abandoned)) {
		t.Fatal("the wrapper's abandonment was not recognised")
	}
	if isAbandoned(abandoned, nil) {
		t.Fatal("an answer that quotes the text is not an abandonment")
	}
	if isAbandoned("", errors.New("context deadline exceeded")) {
		t.Fatal("an ordinary deadline error is not an abandonment")
	}
}

func TestDetectLanesAreNamedAndFilterable(t *testing.T) {
	corpus := newFixtureCorpus(t, 1)
	lanes := detectCalls(corpus, 10)
	names := map[string]bool{}
	for _, c := range lanes {
		if !c.Detect || c.Lane == "" {
			t.Fatalf("lane %+v is not a named detect lane", c)
		}
		names[c.name()] = true
	}
	for _, want := range []string{"detect_full", "detect_summary", "detect_compact", "detect_compare", "pr_context_diff_verify"} {
		if !names[want] {
			t.Errorf("missing lane %s", want)
		}
	}
	// A one-commit corpus has no HEAD~1: the compare lanes skip.
	for _, c := range lanes {
		parentLess := c.SkipIfMissingRepo != nil && c.SkipIfMissingRepo()
		if want := c.Lane == "detect_compare" || c.Lane == "pr_context_diff_verify"; parentLess != want {
			t.Errorf("%s skip = %t, want %t", c.Lane, parentLess, want)
		}
	}
	got := filterCalls(lanes, []string{"detect_summary"})
	if len(got) != 1 || got[0].Lane != "detect_summary" {
		t.Fatalf("filter by lane = %+v", got)
	}
	// Each call gets its own argument map, so a handler that edits its
	// arguments cannot leak into the next iteration.
	first := got[0].ArgsFn(0)
	first["summary_only"] = false
	if got[0].ArgsFn(1)["summary_only"] != true {
		t.Fatal("lane arguments are shared between iterations")
	}
}

func TestRenderDetectSectionStatesMissingPhases(t *testing.T) {
	rows := []result{
		{Tool: "graph_stats", Iters: 5},
		{Tool: "detect_full", Iters: 5, Abandoned: 1, AbandonedInFlightPeak: 1, P95Ms: 20, detect: true},
		{Tool: "detect_compare", Skipped: "no parent", detect: true},
	}
	md := renderDetectSection(rows, nil, 0)
	for _, want := range []string{"| detect_full | 5 | 1 | 1 |", "| detect_compare |", "No per-phase timings"} {
		if !strings.Contains(md, want) {
			t.Errorf("section missing %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "graph_stats") {
		t.Errorf("a non-detect row leaked into the detect section:\n%s", md)
	}

	rows[1].PhaseP50Ms = map[string]float64{"impact": 2}
	rows[1].PhaseP95Ms = map[string]float64{"impact": 3}
	rows[1].PhaseP99Ms = map[string]float64{"impact": 4}
	if md = renderDetectSection(rows, nil, 0); !strings.Contains(md, "| detect_full | impact |") {
		t.Errorf("phase table missing:\n%s", md)
	}
}
