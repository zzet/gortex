package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	gortexmcp "github.com/zzet/gortex/internal/mcp"
	internalserver "github.com/zzet/gortex/internal/server"
)

// Detect lanes measure change.detect (detect_changes) and the review rollup
// that shares its diff and impact helpers, the two calls the reported
// deadline abandonments came from. They run only when asked for (-detect,
// -dirty-fixture or -writers), so the default published table is unchanged.
//
// A clean corpus gives detect nothing to map, so -dirty-fixture builds a
// scratch linked worktree with a fixed dirty tree and indexes that instead of
// the corpus itself. -writers N adds N concurrent edit_file writers while the
// detect lanes run, the contention the abandonments were reported under.

const (
	// dirtyFixtureModified files each get dirtyFixtureHunks separated hunks.
	dirtyFixtureModified = 10
	dirtyFixtureHunks    = 4
	// dirtyFixtureMinLines keeps the hunks apart: git merges insertions that
	// are closer than its context into one hunk, and --unified=0 still needs
	// distinct line positions.
	dirtyFixtureMinLines = 40
	// writerPause separates one writer's edits so N writers model N agents
	// editing rather than N tight loops starving the measured calls.
	writerPause = 25 * time.Millisecond
	// abandonedMarker is the stable part of the deadline wrapper's message
	// (internal/mcp abandonedMessage).
	abandonedMarker = "was abandoned"
)

// detectFixture is the scratch tree the detect lanes diff and the writers
// edit.
type detectFixture struct {
	root        string   // scratch worktree root; indexed instead of the corpus
	modified    []string // repo-relative paths with dirtyFixtureHunks hunks each
	deleted     string   // repo-relative path removed from the work tree
	writerFiles []string // absolute paths, one per writer, each with a toggle line
	cleanup     func()
}

// writerToggle returns the two states of writer i's line; the writer flips
// between them with edit_file.
func writerToggle(i, state int) string {
	return fmt.Sprintf("// daemon-latency writer %d state %d", i, state)
}

// prepareDirtyFixture adds a detached linked worktree of repoRoot at HEAD in a
// temporary directory, inserts dirtyFixtureHunks comment lines into each of
// dirtyFixtureModified tracked Go files, deletes one more tracked Go file, and
// appends a toggle line to one further file per writer. A comment line between
// two source lines parses in every Go file (inside a raw string it only
// changes the literal), so the dirty tree stays indexable.
func prepareDirtyFixture(repoRoot string, writers int) (*detectFixture, error) {
	tmp, err := os.MkdirTemp("", "gortex-bench-detect-*")
	if err != nil {
		return nil, fmt.Errorf("temp dir: %w", err)
	}
	wt := filepath.Join(tmp, "wt")
	if out, err := gitOutput(repoRoot, "worktree", "add", "--detach", wt, "HEAD"); err != nil {
		if cleanupErr := os.RemoveAll(tmp); cleanupErr != nil {
			fmt.Fprintf(os.Stderr, "daemon-latency: remove fixture temp dir %s: %v\n", tmp, cleanupErr)
		}
		return nil, fmt.Errorf("git worktree add: %w: %s", err, out)
	}
	fx := &detectFixture{root: wt}
	fx.cleanup = func() {
		if out, err := gitOutput(repoRoot, "worktree", "remove", "--force", wt); err != nil {
			fmt.Fprintf(os.Stderr, "daemon-latency: remove fixture worktree %s: %v: %s\n", wt, err, out)
			return
		}
		if err := os.RemoveAll(tmp); err != nil {
			fmt.Fprintf(os.Stderr, "daemon-latency: remove fixture temp dir %s: %v\n", tmp, err)
		}
	}
	if err := fx.populate(writers); err != nil {
		fx.cleanup()
		return nil, err
	}
	return fx, nil
}

func (fx *detectFixture) populate(writers int) error {
	root, err := os.OpenRoot(fx.root)
	if err != nil {
		return fmt.Errorf("open fixture root: %w", err)
	}
	defer root.Close()

	candidates, err := dirtyFixtureCandidates(root)
	if err != nil {
		return err
	}
	need := dirtyFixtureModified + 1 + writers
	if len(candidates) < need {
		return fmt.Errorf("dirty fixture needs %d tracked non-test Go files with at least %d lines, corpus has %d",
			need, dirtyFixtureMinLines, len(candidates))
	}
	for _, rel := range candidates[:dirtyFixtureModified] {
		if err := insertFixtureHunks(root, filepath.FromSlash(rel)); err != nil {
			return err
		}
		fx.modified = append(fx.modified, rel)
	}
	fx.deleted = candidates[dirtyFixtureModified]
	if err := root.Remove(filepath.FromSlash(fx.deleted)); err != nil {
		return fmt.Errorf("delete %s: %w", fx.deleted, err)
	}
	for i, rel := range candidates[dirtyFixtureModified+1 : need] {
		path := filepath.FromSlash(rel)
		if err := appendLine(root, path, writerToggle(i, 0)); err != nil {
			return err
		}
		fx.writerFiles = append(fx.writerFiles, filepath.Join(fx.root, path))
	}
	return nil
}

// dirtyFixtureCandidates lists tracked, non-test, non-generated Go files with
// at least dirtyFixtureMinLines lines, sorted so every run picks the same set.
func dirtyFixtureCandidates(root *os.Root) ([]string, error) {
	out, err := gitOutput(root.Name(), "ls-files", "-z", "--", "*.go")
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w: %s", err, out)
	}
	var files []string
	for _, rel := range strings.Split(strings.TrimRight(out, "\x00"), "\x00") {
		if rel == "" || strings.HasSuffix(rel, "_test.go") || strings.Contains(rel, "testdata/") {
			continue
		}
		path := filepath.FromSlash(rel)
		info, err := root.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := root.ReadFile(path)
		if err != nil || bytes.Count(data, []byte("\n")) < dirtyFixtureMinLines ||
			bytes.Contains(data, []byte("Code generated")) {
			continue
		}
		files = append(files, rel)
	}
	sort.Strings(files)
	return files, nil
}

// insertFixtureHunks inserts one comment line before lines at 20/40/60/80% of
// the file, which git reports as dirtyFixtureHunks separate hunks.
func insertFixtureHunks(root *os.Root, path string) error {
	data, err := root.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.SplitAfter(string(data), "\n")
	var b strings.Builder
	next := 1
	for i, line := range lines {
		if next <= dirtyFixtureHunks && i == next*len(lines)/(dirtyFixtureHunks+1) {
			fmt.Fprintf(&b, "// daemon-latency detect fixture hunk %d\n", next)
			next++
		}
		b.WriteString(line)
	}
	return root.WriteFile(path, []byte(b.String()), 0o644)
}

func appendLine(root *os.Root, path, line string) error {
	data, err := root.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	data = append(data, line...)
	data = append(data, '\n')
	return root.WriteFile(path, data, 0o644)
}

func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// detectCalls returns the detect lanes. compare and pr_context use HEAD~1 as
// the base: the reproduction they model is a small committed range, and they
// skip on a corpus without a parent commit.
func detectCalls(repoRoot string, iter int) []toolCall {
	if iter <= 0 {
		iter = 200
	}
	warmup := max(iter/10, 2)
	noParent := func() bool {
		_, err := gitOutput(repoRoot, "rev-parse", "--verify", "-q", "HEAD~1")
		return err != nil
	}
	lane := func(name, tool string, args map[string]any) toolCall {
		return toolCall{
			Lane:    name,
			Tool:    tool,
			ArgsFn:  func(int) map[string]any { return cloneArgs(args) },
			WarmupN: warmup, IterN: iter,
			Detect: true,
		}
	}
	calls := []toolCall{
		lane("detect_full", "detect_changes", map[string]any{"scope": "all", "format": "json"}),
		lane("detect_summary", "detect_changes", map[string]any{"scope": "all", "summary_only": true, "format": "json"}),
		// compact is the smallest output mode detect has today.
		lane("detect_compact", "detect_changes", map[string]any{"scope": "all", "compact": true}),
		lane("detect_compare", "detect_changes", map[string]any{"scope": "compare", "base_ref": "HEAD~1", "limit": float64(5), "format": "json"}),
		lane("pr_context_diff_verify", "pr_review_context", map[string]any{"base": "HEAD~1", "sections": "diff_context,verify", "format": "json"}),
	}
	for i := range calls[3:] {
		calls[3+i].SkipIfMissingRepo = noParent
	}
	return calls
}

func cloneArgs(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// isAbandoned reports whether a call came back as the deadline wrapper's
// abandonment rather than as an answer or an ordinary tool error.
func isAbandoned(text string, err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), abandonedMarker) || strings.Contains(text, abandonedMarker)
}

// collectPhases adds a response's timings_ms entries to phases. Responses
// without that object (older builds, compact or TOON output, tool errors)
// contribute nothing, so the lanes run on any build.
func collectPhases(text string, phases map[string][]time.Duration) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "{") {
		return
	}
	var payload struct {
		TimingsMS map[string]float64 `json:"timings_ms"`
	}
	if json.Unmarshal([]byte(text), &payload) != nil {
		return
	}
	for phase, ms := range payload.TimingsMS {
		phases[phase] = append(phases[phase], time.Duration(ms*float64(time.Millisecond)))
	}
}

func phasePercentiles(phases map[string][]time.Duration) (p50, p95, p99 map[string]float64) {
	if len(phases) == 0 {
		return nil, nil, nil
	}
	p50, p95, p99 = map[string]float64{}, map[string]float64{}, map[string]float64{}
	for phase, xs := range phases {
		p50[phase], p95[phase], p99[phase] = pctMs(xs, 50), pctMs(xs, 95), pctMs(xs, 99)
	}
	return p50, p95, p99
}

// writerPool runs N edit_file writers against their own fixture files until
// stopped and reports their latencies as one row.
type writerPool struct {
	stop      chan struct{}
	wg        sync.WaitGroup
	mu        sync.Mutex
	latencies []time.Duration
	errors    int
	abandoned int
}

func startWriters(handler *internalserver.Handler, files []string) *writerPool {
	p := &writerPool{stop: make(chan struct{})}
	for i, file := range files {
		p.wg.Add(1)
		go func(i int, file string) {
			defer p.wg.Done()
			state := 0
			for {
				select {
				case <-p.stop:
					return
				case <-time.After(writerPause):
				}
				args := map[string]any{
					"path":       file,
					"old_string": writerToggle(i, state),
					"new_string": writerToggle(i, 1-state),
				}
				started := time.Now()
				text, err := handler.CallToolStrict(context.Background(), "edit_file", args)
				elapsed := time.Since(started)
				p.mu.Lock()
				p.latencies = append(p.latencies, elapsed)
				if err != nil {
					p.errors++
					if isAbandoned(text, err) {
						p.abandoned++
					}
				} else {
					state = 1 - state
				}
				p.mu.Unlock()
			}
		}(i, file)
	}
	return p
}

// finish stops the writers, waits for their in-flight edit, and returns the
// writers' row.
func (p *writerPool) finish(writers int) result {
	close(p.stop)
	p.wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	r := result{Tool: fmt.Sprintf("edit_file (%d writers)", writers), Iters: len(p.latencies), Abandoned: int64(p.abandoned)}
	if len(p.latencies) > 0 {
		r.P50Ms = pctMs(p.latencies, 50)
		r.P95Ms = pctMs(p.latencies, 95)
		r.P99Ms = pctMs(p.latencies, 99)
		r.MaxMs = pctMs(p.latencies, 100)
		r.MeanMs = meanMs(p.latencies)
		r.ErrorRate = float64(p.errors) / float64(len(p.latencies))
	}
	return r
}

// renderDetectSection is the markdown block for the detect lanes: abandonment
// counts and, when the build reports them, per-phase timings.
func renderDetectSection(rows []result, fx *detectFixture, writers int) string {
	var b strings.Builder
	fmt.Fprintln(&b, "## change.detect lanes")
	fmt.Fprintln(&b)
	if fx != nil {
		fmt.Fprintf(&b, "_Dirty fixture: %d modified files × %d hunks, 1 deleted file (`%s`), %d concurrent edit_file writers. Abandonment is the deadline wrapper's answer (`%s`, deadline from `%s`)._\n",
			len(fx.modified), dirtyFixtureHunks, fx.deleted, writers, abandonedMarker, gortexmcp.ToolCallTimeoutEnv)
	} else {
		fmt.Fprintf(&b, "_Corpus work tree as it is, %d concurrent edit_file writers._\n", writers)
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| lane | iters | abandoned | abandoned in flight (peak) | p50 | p95 | p99 |")
	fmt.Fprintln(&b, "|------|------:|----------:|---------------------------:|----:|----:|----:|")
	var phased []result
	for _, r := range rows {
		if !r.detect {
			continue
		}
		if r.Skipped != "" {
			fmt.Fprintf(&b, "| %s | — | — | — | — | — | skipped: %s |\n", r.Tool, r.Skipped)
			continue
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %s | %s | %s |\n", r.Tool, r.Iters, r.Abandoned, r.AbandonedInFlightPeak,
			fmtMs(r.P50Ms), fmtMs(r.P95Ms), fmtMs(r.P99Ms))
		if len(r.PhaseP50Ms) > 0 {
			phased = append(phased, r)
		}
	}
	if len(phased) == 0 {
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, "_No per-phase timings: this build's detect response carries no `timings_ms`._")
		return b.String()
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| lane | phase | p50 | p95 | p99 |")
	fmt.Fprintln(&b, "|------|-------|----:|----:|----:|")
	for _, r := range phased {
		names := make([]string, 0, len(r.PhaseP50Ms))
		for phase := range r.PhaseP50Ms {
			names = append(names, phase)
		}
		sort.Strings(names)
		for _, phase := range names {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", r.Tool, phase,
				fmtMs(r.PhaseP50Ms[phase]), fmtMs(r.PhaseP95Ms[phase]), fmtMs(r.PhaseP99Ms[phase]))
		}
	}
	return b.String()
}
