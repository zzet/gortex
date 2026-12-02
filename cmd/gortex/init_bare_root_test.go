package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/search"
)

// initTestGit pins git's environment for the fixtures and the code under test.
func initTestGit(t *testing.T) func(dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "gortex test")
	t.Setenv("GIT_AUTHOR_EMAIL", "gortex@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "gortex test")
	t.Setenv("GIT_COMMITTER_EMAIL", "gortex@example.invalid")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	return func(dir string, args ...string) {
		t.Helper()
		full := args
		if dir != "" {
			full = append([]string{"-C", dir}, args...)
		}
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

func writeInitTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// initIndexedFiles runs the init index over root and returns the indexed
// repo-relative source paths.
func initIndexedFiles(t *testing.T, root string, logger *zap.Logger) []string {
	t.Helper()
	// Keep the init store, and its stale-store sweep, inside the test.
	t.Setenv("TMPDIR", t.TempDir())
	if logger == nil {
		logger = zap.NewNop()
	}
	g, cleanup, err := indexRepoForInit(context.Background(), root, logger)
	if err != nil {
		t.Fatalf("indexRepoForInit(%s): %v", root, err)
	}
	defer cleanup()
	var paths []string
	for n := range g.NodesByKind(graph.KindFile) {
		if strings.HasSuffix(n.FilePath, ".go") {
			paths = append(paths, filepath.ToSlash(n.FilePath))
		}
	}
	sort.Strings(paths)
	return paths
}

// `gortex init` at the root of the `repo/.git` bare layout acts on the
// worktree on the repository's HEAD branch, exactly as `cd main && gortex
// init`: that checkout's files only — however many worktrees sit beside it —
// with its .gortex.yaml and .gitignore applied (#1746).
func TestInitAtBareRootIndexesTheHEADWorktreeLikeADirectInit(t *testing.T) {
	git := initTestGit(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(tmp, "seed")
	writeInitTree(t, seed, map[string]string{
		"pkg/a.go":      "package pkg\n\nfunc A() { B() }\n",
		"pkg/b.go":      "package pkg\n\nfunc B() {}\n",
		"pkg/a_test.go": "package pkg\n\nfunc helperForTest() {}\n",
		".gitignore":    "gen/\n",
		".gortex.yaml":  "index:\n  exclude:\n    - \"**/*_test.go\"\n",
	})
	git("", "init", "-q", "-b", "main", "--", seed)
	git(seed, "add", "-A")
	git(seed, "commit", "-q", "-m", "seed")
	git(seed, "branch", "feature")

	repo := filepath.Join(tmp, "repo")
	git("", "clone", "-q", "--bare", "--", seed, filepath.Join(repo, ".git"))
	mainWT := filepath.Join(repo, "main")
	git(repo, "worktree", "add", "-q", mainWT, "main")
	// Generated output the checkout's own .gitignore drops.
	writeInitTree(t, mainWT, map[string]string{"gen/g.go": "package gen\n\nfunc G() {}\n"})

	direct := initIndexedFiles(t, mainWT, nil)
	if want := "pkg/a.go,pkg/b.go"; strings.Join(direct, ",") != want {
		t.Fatalf("direct init of main/ indexed %v, want [%s] (.gortex.yaml and .gitignore applied)", direct, want)
	}

	assertBareRootMatches := func(label string) {
		t.Helper()
		var notice strings.Builder
		mapped, err := mapBareRoot(context.Background(), repo, &notice, "gortex init")
		if err != nil {
			t.Fatalf("%s: mapBareRoot: %v", label, err)
		}
		if !sameDirForTest(mapped, mainWT) {
			t.Fatalf("%s: bare root mapped to %s, want %s", label, mapped, mainWT)
		}
		if !strings.Contains(notice.String(), "bare git repository") {
			t.Fatalf("%s: no notice of the substitution: %q", label, notice.String())
		}
		if got := initIndexedFiles(t, mapped, nil); strings.Join(got, ",") != strings.Join(direct, ",") {
			t.Fatalf("%s: init at the bare root indexed %v, want the direct init's %v", label, got, direct)
		}
	}
	assertBareRootMatches("one worktree")

	featureWT := filepath.Join(repo, "feature")
	git(repo, "worktree", "add", "-q", featureWT, "feature")
	writeInitTree(t, featureWT, map[string]string{"pkg/extra.go": "package pkg\n\nfunc Extra() {}\n"})
	assertBareRootMatches("two worktrees")

	// A non-bare directory is passed through untouched.
	if mapped, err := mapBareRoot(context.Background(), mainWT, io.Discard, "gortex init"); err != nil || mapped != mainWT {
		t.Fatalf("mapBareRoot(worktree) = %q, %v; want it unchanged", mapped, err)
	}
}

func sameDirForTest(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// A repository past the daemon's process-wide shadow budget (1 GiB, about
// 8,000 files at 128 KiB each) still takes the in-memory path in init, whose
// budget is sized from physical memory; and the resolver's pass logs reach
// init's logger instead of a no-op (#1746).
func TestInitLargeRepoTakesInMemoryPathAndLogsResolver(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_BUDGET_BYTES", "")
	const files = 9000
	root := t.TempDir()
	tree := make(map[string]string, files)
	var inputBytes int64
	for i := 0; i < files; i++ {
		// Each function calls one in the next file of its package, so the
		// resolver has cross-file work and runs a logged pass.
		pkg := i / 100
		next := pkg*100 + (i+1)%100
		body := fmt.Sprintf("package p%d\n\nfunc F%d() { F%d() }\n", pkg, i, next)
		tree[fmt.Sprintf("p%03d/f%04d.go", pkg, i)] = body
		inputBytes += int64(len(body))
	}
	writeInitTree(t, root, tree)

	// The shadow's admission charge: 2x input + 128 KiB per file.
	need := 2*inputBytes + int64(files)*(128<<10)
	if need <= 1<<30 {
		t.Fatalf("fixture charge %d does not exceed the daemon's 1 GiB shadow budget; the test proves nothing", need)
	}
	if budget := indexer.OneShotShadowBudgetBytes(); budget < need {
		t.Skipf("host memory gives init a %d-byte shadow budget, below this fixture's %d", budget, need)
	}

	core, logs := observer.New(zapcore.InfoLevel)
	got := initIndexedFiles(t, root, zap.New(core))
	if len(got) != files {
		t.Fatalf("indexed %d files, want %d", len(got), files)
	}
	decisions := logs.FilterMessage("indexer: shadow-swap decision").All()
	if len(decisions) != 1 {
		t.Fatalf("shadow decisions = %d, want 1", len(decisions))
	}
	if taken, _ := decisions[0].ContextMap()["shadow_taken"].(bool); !taken {
		t.Fatalf("a %d-file repository took the direct-to-disk path in init: %v", files, decisions[0].ContextMap())
	}
	resolverLines := 0
	for _, entry := range logs.All() {
		if strings.HasPrefix(entry.Message, "resolver: ") {
			resolverLines++
		}
	}
	if resolverLines == 0 {
		t.Fatal("the resolver logged nothing to init's logger")
	}
	if n := logs.FilterMessage("resolver: prepare page indexes").Len(); n != 0 {
		t.Fatalf("init's output carries %d per-page resolver lines; only pass-level lines belong there", n)
	}
}

func TestOneShotShadowBudgetHonoursOverride(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_BUDGET_BYTES", "0")
	if got := indexer.OneShotShadowBudgetBytes(); got != 0 {
		t.Fatalf("GORTEX_SHADOW_BUDGET_BYTES=0 gave %d, want 0 (shadow disabled)", got)
	}
	t.Setenv("GORTEX_SHADOW_BUDGET_BYTES", "12345")
	if got := indexer.OneShotShadowBudgetBytes(); got != 12345 {
		t.Fatalf("override gave %d, want 12345", got)
	}
}

const initInterruptChildEnv = "GORTEX_TEST_INIT_INTERRUPT_CHILD"

// blockingReporter parks the first progress report until ctx ends, holding the
// init index in flight so the parent can interrupt it; it marks ready first.
type blockingReporter struct {
	ctx   context.Context
	ready string
	once  sync.Once
}

func (r *blockingReporter) Report(string, int, int) {
	r.once.Do(func() {
		_ = os.WriteFile(r.ready, nil, 0o600)
		<-r.ctx.Done()
	})
}

// An interrupted init removes its temporary store: the first SIGINT cancels
// the index and the store directory is gone when the process exits (#1746).
func TestInitInterruptRemovesTemporaryStore(t *testing.T) {
	if os.Getenv(initInterruptChildEnv) == "1" {
		runInitInterruptChild()
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("delivering SIGINT to a child process is not supported on Windows")
	}
	root := t.TempDir()
	writeInitTree(t, root, map[string]string{
		"a.go": "package a\n\nfunc A() { B() }\n",
		"b.go": "package a\n\nfunc B() {}\n",
	})
	tmp := t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")

	cmd := exec.Command(os.Args[0], "-test.run=^TestInitInterruptRemovesTemporaryStore$", "-test.count=1")
	cmd.Env = append(os.Environ(), initInterruptChildEnv+"=1", "TMPDIR="+tmp,
		"GORTEX_TEST_INIT_ROOT="+root, "GORTEX_TEST_INIT_READY="+ready)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("child never started indexing:\n%s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	stores, _ := filepath.Glob(filepath.Join(tmp, initStoreDirPattern))
	if len(stores) != 1 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("want one live store under TMPDIR while indexing, found %v", stores)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("child exited with %v:\n%s", err, out.String())
		}
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("child did not stop after SIGINT:\n%s", out.String())
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, initStoreDirPattern)); len(left) != 0 {
		t.Fatalf("interrupted init left its store behind: %v", left)
	}
}

func runInitInterruptChild() {
	ctx, stop := initInterruptContext(context.Background(), os.Stderr)
	defer stop()
	reporter := &blockingReporter{ctx: ctx, ready: os.Getenv("GORTEX_TEST_INIT_READY")}
	_, cleanup, err := indexRepoForInit(progress.WithReporter(ctx, reporter), os.Getenv("GORTEX_TEST_INIT_ROOT"), zap.NewNop())
	if err == nil {
		cleanup()
		fmt.Fprintln(os.Stderr, "init index finished although it was interrupted")
		os.Exit(3)
	}
	if ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "init index failed without an interrupt: %v\n", err)
		os.Exit(4)
	}
	os.Exit(0)
}

func TestSweepStaleInitStores(t *testing.T) {
	tmp := t.TempDir()
	mk := func(name string, files map[string]string) string {
		t.Helper()
		dir := filepath.Join(tmp, name)
		writeInitTree(t, dir, files)
		return dir
	}
	// A pid that is certainly gone: a child that already exited and was reaped.
	exited := exec.Command(os.Args[0], "-test.run=^$")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	deadPID := exited.ProcessState.Pid()
	if platform.ProcessAlive(deadPID) {
		t.Skipf("pid %d was reused before the sweep could be tested", deadPID)
	}

	deadOwner := mk("gortex-init-store-dead", map[string]string{initStoreOwnerFile: fmt.Sprintf("%d\n", deadPID), "init.sqlite": "x"})
	liveOwner := mk("gortex-init-store-live", map[string]string{initStoreOwnerFile: fmt.Sprintf("%d\n", os.Getpid()), "init.sqlite": "x"})
	oldOrphan := mk("gortex-init-store-old", map[string]string{"init.sqlite": "x"})
	freshOrphan := mk("gortex-init-store-fresh", map[string]string{"init.sqlite": "x"})
	halfWritten := mk("gortex-init-store-half", map[string]string{initStoreOwnerFile: "", "init.sqlite": "x"})
	unrelated := mk("not-an-init-store", map[string]string{initStoreOwnerFile: fmt.Sprintf("%d\n", deadPID)})
	// Another host's dead-looking pid says nothing about this host: kept
	// while fresh.
	otherHost := mk("gortex-init-store-otherhost", map[string]string{initStoreOwnerFile: fmt.Sprintf("%d\nsome-other-host.invalid\n", deadPID), "init.sqlite": "x"})

	old := time.Now().Add(-2 * initStoreOrphanAge)
	for _, p := range []string{filepath.Join(oldOrphan, "init.sqlite"), oldOrphan} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// A symlink matching the pattern is never followed or removed.
	target := mk("link-target", map[string]string{"keep": "x"})
	link := filepath.Join(tmp, "gortex-init-store-link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	sweepStaleInitStores(tmp, zap.NewNop())

	for _, gone := range []string{deadOwner, oldOrphan} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("stale store %s was not removed (err=%v)", gone, err)
		}
	}
	for _, kept := range []string{liveOwner, freshOrphan, halfWritten, unrelated, otherHost, link, filepath.Join(target, "keep")} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("%s must survive the sweep: %v", kept, err)
		}
	}
}

// Startup orphan maintenance keeps a configured bare root's prefix when its
// mapping fails at boot — two worktrees and main/ on a detached HEAD after a
// bisect — so the corpus it already has is not purged (#1746).
func TestWarmupKnownPrefixesKeepUnmappedBareRoot(t *testing.T) {
	git := initTestGit(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(tmp, "seed")
	writeInitTree(t, seed, map[string]string{"pkg/a.go": "package pkg\n"})
	git("", "init", "-q", "-b", "main", "--", seed)
	git(seed, "add", "-A")
	git(seed, "commit", "-q", "-m", "seed")
	git(seed, "branch", "feature")
	repo := filepath.Join(tmp, "repo")
	git("", "clone", "-q", "--bare", "--", seed, filepath.Join(repo, ".git"))
	mainWT := filepath.Join(repo, "main")
	git(repo, "worktree", "add", "-q", mainWT, "main")
	git(repo, "worktree", "add", "-q", filepath.Join(repo, "feature"), "feature")
	git(mainWT, "checkout", "-q", "--detach")

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repo}}}
	gc.SetConfigPath(cfgPath)
	if err := gc.Save(); err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	mi := indexer.NewMultiIndexer(graph.New(), parser.NewRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	configured := cm.Global().Repos
	repos := mi.ResolveConfiguredRepos(context.Background(), configured)
	if len(repos) != 0 {
		t.Fatalf("an ambiguous bare root was selected: %+v", repos)
	}
	known := warmupKnownPrefixes(cm, mi, configured, repos)
	if !slices.Contains(known, "repo") {
		t.Fatalf("known prefixes %v drop the unmapped bare root's prefix; its corpus would be purged", known)
	}
}
