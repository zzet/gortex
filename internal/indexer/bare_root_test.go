//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

func indexedFilePaths(t *testing.T, root string) []string {
	t.Helper()
	g := graph.New()
	idx := newTestIndexer(g)
	if _, err := idx.Index(root); err != nil {
		t.Fatalf("index %s: %v", root, err)
	}
	var paths []string
	for n := range g.NodesByKind(graph.KindFile) {
		paths = append(paths, filepath.ToSlash(n.FilePath))
	}
	sort.Strings(paths)
	return paths
}

// A worktree of the indexed repository nested under its root is a second copy
// of the same source: the walk skips it, and an explicit path inside it (a
// watcher event, a scoped list) is excluded the same way. Checkouts of other
// repositories and submodule-style separate git dirs are not family members
// and stay indexed (#1746).
func TestIndexSkipsNestedCheckoutsOfOwnFamilyOnly(t *testing.T) {
	git := familyTestGit(t)
	tmp := realTempDir(t)
	primary := familyTestRepo(t, git, filepath.Join(tmp, "primary"), map[string]string{
		"pkg/a.go": "package pkg\n\nfunc A() {}\n",
	})
	// Own family, nested and not gitignored.
	git(primary, "worktree", "add", "-q", "-b", "feature", filepath.Join(primary, "wt", "feature"))
	// Another repository's clone and a worktree of it, both nested.
	familyTestRepo(t, git, filepath.Join(primary, "third_party", "other"), map[string]string{
		"lib.go": "package other\n\nfunc Lib() {}\n",
	})
	outside := familyTestRepo(t, git, filepath.Join(tmp, "outside"), map[string]string{
		"x.go": "package outside\n\nfunc X() {}\n",
	})
	git(outside, "worktree", "add", "-q", "-b", "nested", filepath.Join(primary, "ext", "outsidewt"))
	// A submodule-style checkout: a `.git` file naming a git dir without a
	// commondir.
	git("", "init", "-q", "-b", "main", "--separate-git-dir", filepath.Join(tmp, "subgit"), "--", filepath.Join(primary, "sub"))
	if err := os.WriteFile(filepath.Join(primary, "sub", "s.go"), []byte("package sub\n\nfunc S() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := indexedFilePaths(t, primary)
	want := []string{"ext/outsidewt/x.go", "pkg/a.go", "sub/s.go", "third_party/other/lib.go"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("indexed files = %v, want %v", got, want)
	}

	idx := newTestIndexer(graph.New())
	idx.rootPath = primary
	inWorktree := filepath.Join(primary, "wt", "feature", "pkg", "a.go")
	if !idx.shouldExclude(inWorktree, primary, false) {
		t.Fatalf("explicit path %s inside a nested family worktree was admitted", inWorktree)
	}
	if idx.shouldExclude(filepath.Join(primary, "pkg", "a.go"), primary, false) {
		t.Fatal("the root's own file was excluded")
	}
}

// bareFamily lays out the `repo/.git` bare layout from the issue: a bare clone
// named .git with worktrees beside it, `main/` on the HEAD branch.
func bareFamily(t *testing.T, git func(string, ...string)) (repo, mainWT string) {
	t.Helper()
	tmp := realTempDir(t)
	seed := familyTestRepo(t, git, filepath.Join(tmp, "seed"), map[string]string{
		"pkg/a.go": "package pkg\n\nfunc A() {}\n",
	})
	git(seed, "branch", "feature")
	git(seed, "branch", "other")
	repo = filepath.Join(tmp, "repo")
	git("", "clone", "-q", "--bare", "--", seed, filepath.Join(repo, ".git"))
	mainWT = filepath.Join(repo, "main")
	git(repo, "worktree", "add", "-q", mainWT, "main")
	return repo, mainWT
}

func TestResolveBareRootWorktree(t *testing.T) {
	git := familyTestGit(t)
	ctx := context.Background()

	t.Run("not a bare root", func(t *testing.T) {
		repo, mainWT := bareFamily(t, git)
		for _, dir := range []string{mainWT, filepath.Dir(repo), t.TempDir()} {
			res, err := ResolveBareRootWorktree(ctx, dir)
			if err != nil || res != nil {
				t.Fatalf("ResolveBareRootWorktree(%s) = %+v, %v; want nil, nil", dir, res, err)
			}
		}
	})

	t.Run("HEAD worktree wins over others", func(t *testing.T) {
		repo, mainWT := bareFamily(t, git)
		git(repo, "worktree", "add", "-q", filepath.Join(repo, "feature"), "feature")
		if !IsBareRepoRoot(repo) {
			t.Fatal("IsBareRepoRoot(repo) = false")
		}
		res, err := ResolveBareRootWorktree(ctx, repo)
		if err != nil || res == nil {
			t.Fatalf("ResolveBareRootWorktree = %+v, %v", res, err)
		}
		if !samePathForTest(res.Worktree, mainWT) || !res.MatchedHEAD || res.Branch != "main" || res.HEADRef != "refs/heads/main" {
			t.Fatalf("resolved %+v, want worktree %s on main", res, mainWT)
		}
	})

	t.Run("only worktree stands in when HEAD has none", func(t *testing.T) {
		repo, mainWT := bareFamily(t, git)
		git(repo, "worktree", "remove", "--force", mainWT)
		featureWT := filepath.Join(repo, "feature")
		git(repo, "worktree", "add", "-q", featureWT, "feature")
		res, err := ResolveBareRootWorktree(ctx, repo)
		if err != nil || res == nil || !samePathForTest(res.Worktree, featureWT) || res.MatchedHEAD {
			t.Fatalf("resolved %+v, %v; want the only worktree %s", res, err, featureWT)
		}
	})

	t.Run("several worktrees and none on HEAD is refused with the list", func(t *testing.T) {
		repo, mainWT := bareFamily(t, git)
		git(repo, "worktree", "remove", "--force", mainWT)
		git(repo, "worktree", "add", "-q", filepath.Join(repo, "feature"), "feature")
		git(repo, "worktree", "add", "-q", filepath.Join(repo, "other"), "other")
		res, err := ResolveBareRootWorktree(ctx, repo)
		if !errors.Is(err, ErrBareRootNoWorktree) || res != nil {
			t.Fatalf("ResolveBareRootWorktree = %+v, %v; want ErrBareRootNoWorktree", res, err)
		}
		for _, want := range []string{"feature", "other", "cd "} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("refusal %q does not mention %q", err, want)
			}
		}
	})

	t.Run("no worktree at all is refused", func(t *testing.T) {
		repo, mainWT := bareFamily(t, git)
		git(repo, "worktree", "remove", "--force", mainWT)
		if _, err := ResolveBareRootWorktree(ctx, repo); !errors.Is(err, ErrBareRootNoWorktree) {
			t.Fatalf("err = %v, want ErrBareRootNoWorktree", err)
		}
	})
}

// In the `repo/.git` bare layout the worktree's shared git dir is named .git,
// yet repo/ is nobody's checkout: ResolveWorktree must not report it as the
// main checkout. And a walk of repo/ itself — a root registered before init
// and track mapped bare roots — admits none of the family's worktrees.
func TestBareDotGitLayoutWorktreesAreNotIndexedFromTheBareRoot(t *testing.T) {
	git := familyTestGit(t)
	repo, mainWT := bareFamily(t, git)
	git(repo, "worktree", "add", "-q", filepath.Join(repo, "feature"), "feature")

	info := ResolveWorktree(mainWT)
	if !info.IsWorktree || !samePathForTest(info.MainRepoPath, mainWT) {
		t.Fatalf("ResolveWorktree(main) = %+v; a bare family has no main checkout", info)
	}
	if got := indexedFilePaths(t, repo); len(got) != 0 {
		t.Fatalf("indexing the bare root admitted %v; its worktrees are other checkouts", got)
	}
	if got := indexedFilePaths(t, mainWT); strings.Join(got, ",") != "pkg/a.go" {
		t.Fatalf("indexing the main worktree admitted %v, want [pkg/a.go]", got)
	}
}

func samePathForTest(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// A bare repository root already in the daemon's config — registered by a
// release whose init and track did not map bare roots — is indexed as its HEAD
// worktree, under the bare entry's own prefix, with one warning naming the
// worktree; its load record turns ready once that worktree registers. Without
// the mapping the walk, which skips the family's worktrees, would leave it an
// empty graph without a word (#1746).
func TestConfiguredBareRootIndexesItsHEADWorktree(t *testing.T) {
	git := familyTestGit(t)
	repo, mainWT := bareFamily(t, git)
	git(repo, "worktree", "add", "-q", filepath.Join(repo, "feature"), "feature")
	entry := config.RepoEntry{Path: repo}
	g, mi, _ := newWorktreeTestIndexer(t, entry)
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	core, logs := observer.New(zap.WarnLevel)
	mi.logger = zap.New(core)
	mi.ExpectRepos([]config.RepoEntry{entry})

	selected := mi.ResolveConfiguredRepos(t.Context(), []config.RepoEntry{entry})
	if len(selected) != 1 || !samePathForTest(selected[0].Path, mainWT) || selected[0].Name != "repo" {
		t.Fatalf("configured bare root resolved to %+v, want the main worktree under the bare entry's prefix repo", selected)
	}
	if _, err := mi.TrackRepoCtx(t.Context(), selected[0]); err != nil {
		t.Fatalf("track the mapped entry: %v", err)
	}
	var files []string
	for n := range g.NodesByKind(graph.KindFile) {
		if strings.HasSuffix(n.FilePath, ".go") {
			files = append(files, filepath.ToSlash(n.FilePath))
		}
	}
	// One file, under the bare entry's prefix: neither the sibling worktree
	// nor a second copy of main/ through the bare root.
	if len(files) != 1 || files[0] != "repo/pkg/a.go" {
		t.Fatalf("indexed %v, want only the HEAD worktree's file as repo/pkg/a.go", files)
	}
	// The config is left as written: the bare entry stands for the worktree.
	if repos := mi.configMgr.Global().Repos; len(repos) != 1 || !samePathForTest(repos[0].Path, repo) {
		t.Fatalf("tracking the mapped worktree rewrote the config: %+v", repos)
	}

	// The warning names the worktree, and only once across repeated reads.
	_ = mi.ResolveConfiguredRepos(t.Context(), []config.RepoEntry{entry})
	warned := logs.FilterMessageSnippet("indexing its HEAD worktree").All()
	var named string
	if len(warned) == 1 {
		named, _ = warned[0].ContextMap()["worktree"].(string)
	}
	if len(warned) != 1 || !samePathForTest(named, mainWT) {
		t.Fatalf("want one warning naming %s, got %v", mainWT, logs.All())
	}

	mi.FinishRepoLoad(repo, nil)
	if rec, ok := mi.RepoLoadFor(repo); !ok || rec.State != RepoLoadReady {
		t.Fatalf("configured bare root load = %+v (found=%v), want ready", rec, ok)
	}
}

// A configured bare root no single worktree can stand in for is skipped with a
// warning listing the worktrees, and its load record fails with that reason;
// one whose HEAD worktree is configured on its own is skipped as a duplicate.
func TestConfiguredBareRootSkippedWhenAmbiguousOrDuplicate(t *testing.T) {
	git := familyTestGit(t)

	t.Run("ambiguous", func(t *testing.T) {
		repo, mainWT := bareFamily(t, git)
		git(repo, "worktree", "remove", "--force", mainWT)
		git(repo, "worktree", "add", "-q", filepath.Join(repo, "feature"), "feature")
		git(repo, "worktree", "add", "-q", filepath.Join(repo, "other"), "other")
		entry := config.RepoEntry{Path: repo}
		_, mi, _ := newWorktreeTestIndexer(t, entry)
		t.Cleanup(func() { _ = mi.Close(context.Background()) })
		core, logs := observer.New(zap.WarnLevel)
		mi.logger = zap.New(core)
		mi.ExpectRepos([]config.RepoEntry{entry})

		if selected := mi.ResolveConfiguredRepos(t.Context(), []config.RepoEntry{entry}); len(selected) != 0 {
			t.Fatalf("an ambiguous bare root was selected: %+v", selected)
		}
		warned := logs.FilterMessageSnippet("no single worktree").All()
		if len(warned) != 1 {
			t.Fatalf("want one warning for the skipped bare root, got %v", logs.All())
		}
		reason, _ := warned[0].ContextMap()["error"].(string)
		if !strings.Contains(reason, "feature") || !strings.Contains(reason, "other") {
			t.Fatalf("warning %q does not list the worktrees", reason)
		}
		mi.FinishRepoLoad(repo, nil)
		if rec, ok := mi.RepoLoadFor(repo); !ok || rec.State != RepoLoadFailed || !strings.Contains(rec.Reason, "worktree") {
			t.Fatalf("skipped bare root load = %+v (found=%v), want failed with the reason", rec, ok)
		}
	})

	t.Run("HEAD worktree configured on its own", func(t *testing.T) {
		repo, mainWT := bareFamily(t, git)
		entries := []config.RepoEntry{{Path: repo}, {Path: mainWT}}
		_, mi, _ := newWorktreeTestIndexer(t, entries...)
		t.Cleanup(func() { _ = mi.Close(context.Background()) })
		selected := mi.ResolveConfiguredRepos(t.Context(), entries)
		if len(selected) != 1 || !samePathForTest(selected[0].Path, mainWT) || selected[0].Name != "main" {
			t.Fatalf("selected %+v, want only the worktree's own entry", selected)
		}
	})
}

// Two bare-layout repositories whose HEAD worktrees are both main/ keep their
// own prefixes — the bare directories' names, or an explicit name — instead of
// colliding on the worktree basename.
func TestConfiguredBareRootsKeepTheirPrefixes(t *testing.T) {
	git := familyTestGit(t)
	tmp := realTempDir(t)
	mk := func(name string) (string, string) {
		seed := familyTestRepo(t, git, filepath.Join(tmp, name+"-seed"), map[string]string{
			name + "/" + name + ".go": "package " + name + "\n\nfunc F() {}\n",
		})
		repo := filepath.Join(tmp, name)
		git("", "clone", "-q", "--bare", "--", seed, filepath.Join(repo, ".git"))
		wt := filepath.Join(repo, "main")
		git(repo, "worktree", "add", "-q", wt, "main")
		return repo, wt
	}
	foo, fooWT := mk("foo")
	bar, barWT := mk("bar")
	entries := []config.RepoEntry{{Path: foo}, {Path: bar, Name: "barlib"}}
	g, mi, _ := newWorktreeTestIndexer(t, entries...)
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	selected := mi.ResolveConfiguredRepos(t.Context(), entries)
	if len(selected) != 2 {
		t.Fatalf("selected %+v, want both repositories", selected)
	}
	want := map[string]string{"foo": fooWT, "barlib": barWT}
	for _, entry := range selected {
		if root, ok := want[entry.Name]; !ok || !samePathForTest(entry.Path, root) {
			t.Fatalf("selected %+v, want foo -> %s and barlib -> %s", selected, fooWT, barWT)
		}
		if _, err := mi.TrackRepoCtx(t.Context(), entry); err != nil {
			t.Fatalf("track %s: %v", entry.Name, err)
		}
	}
	var files []string
	for n := range g.NodesByKind(graph.KindFile) {
		if strings.HasSuffix(n.FilePath, ".go") {
			files = append(files, filepath.ToSlash(n.FilePath))
		}
	}
	sort.Strings(files)
	if strings.Join(files, ",") != "barlib/bar/bar.go,foo/foo/foo.go" {
		t.Fatalf("indexed %v", files)
	}
}

// A mapped bare root whose prefix still holds what an older release indexed at
// the bare directory (keys such as main/pkg/a.go) needs one re-index in place;
// one already rooted at the worktree does not.
func TestBareRootCorpusRelocated(t *testing.T) {
	git := familyTestGit(t)
	repo, mainWT := bareFamily(t, git)
	git(repo, "worktree", "add", "-q", filepath.Join(repo, "feature"), "feature")
	entry := config.RepoEntry{Path: repo}
	_, mi, _ := newWorktreeTestIndexer(t, entry)
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	selected := mi.ResolveConfiguredRepos(t.Context(), []config.RepoEntry{entry})
	if len(selected) != 1 {
		t.Fatalf("selected %+v", selected)
	}
	legacy := map[string]int64{"main/pkg/a.go": 1, "feature/pkg/a.go": 1}
	if !mi.BareRootCorpusRelocated(selected[0], legacy) {
		t.Fatal("a corpus keyed from the bare directory was not seen as relocated")
	}
	current := map[string]int64{"pkg/a.go": 1}
	if mi.BareRootCorpusRelocated(selected[0], current) {
		t.Fatal("a corpus already rooted at the worktree was seen as relocated")
	}
	if mi.BareRootCorpusRelocated(config.RepoEntry{Path: mainWT, Name: "main"}, nil) {
		t.Fatal("an empty corpus was seen as relocated")
	}
}

// A bare root that cannot be mapped at boot — two worktrees and main/ moved
// to a detached HEAD — keeps its prefix for orphan maintenance, so the corpus
// it already has survives; only a bare entry whose worktree is configured on
// its own gives its prefix up.
func TestConfiguredBareRootPrefixKeptWhenMappingFails(t *testing.T) {
	git := familyTestGit(t)
	repo, mainWT := bareFamily(t, git)
	git(repo, "worktree", "add", "-q", filepath.Join(repo, "feature"), "feature")
	git(mainWT, "checkout", "-q", "--detach")
	entry := config.RepoEntry{Path: repo}
	_, mi, _ := newWorktreeTestIndexer(t, entry)
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	if selected := mi.ResolveConfiguredRepos(t.Context(), []config.RepoEntry{entry}); len(selected) != 0 {
		t.Fatalf("an ambiguous bare root was selected: %+v", selected)
	}
	if !mi.KeepConfiguredPrefix(entry) {
		t.Fatal("a bare root whose mapping failed gave up its prefix: its corpus would be purged")
	}

	dupRepo, dupWT := bareFamily(t, git)
	dup := []config.RepoEntry{{Path: dupRepo}, {Path: dupWT}}
	_ = mi.ResolveConfiguredRepos(t.Context(), dup)
	if mi.KeepConfiguredPrefix(dup[0]) {
		t.Fatal("a bare entry whose worktree is configured on its own kept its legacy prefix")
	}
	if !mi.KeepConfiguredPrefix(dup[1]) {
		t.Fatal("an ordinary entry lost its prefix")
	}
}

// `gortex daemon reload` maps a configured bare root like warmup does: the
// HEAD worktree registers under the bare entry's prefix, the config is left
// as written, and a second reload neither re-registers nor retires it.
func TestReloadKeepsConfiguredBareRootMapped(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	git := familyTestGit(t)
	repo, mainWT := bareFamily(t, git)
	ctx := context.Background()
	gc := f.cm.Global()
	if err := gc.AddRepo(config.RepoEntry{Path: repo}); err != nil {
		t.Fatal(err)
	}
	if err := gc.Save(); err != nil {
		t.Fatal(err)
	}

	first, err := f.lc.ApplyReload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	meta := f.mi.GetMetadata("repo")
	if first.Added != 1 || meta == nil || !samePathForTest(meta.RootPath, mainWT) {
		t.Fatalf("reload added=%d meta=%+v, want repo registered at %s", first.Added, meta, mainWT)
	}
	if repos := gc.Repos; len(repos) != 1 || !samePathForTest(repos[0].Path, repo) {
		t.Fatalf("reload rewrote the config: %+v", repos)
	}

	second, err := f.lc.ApplyReload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second.Added != 0 || second.Removed != 0 || f.mi.GetMetadata("repo") == nil {
		t.Fatalf("second reload added=%d removed=%d; the mapped repository must stay as it is", second.Added, second.Removed)
	}
}

// A warm restart of a config that holds a bare root and another repository
// leaves the config exactly as written: neither the full track of the first
// boot nor the warm reconcile of the second adds the mapped worktree, so the
// repository-list revision never moves under a parallel prefix preparation,
// and every repository is registered on both boots (#1746).
func TestWarmRestartWithConfiguredBareRootLeavesConfigAlone(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	git := familyTestGit(t)
	repo, mainWT := bareFamily(t, git)
	other := f.gitRepo("other")
	gc := f.cm.Global()
	for _, entry := range []config.RepoEntry{{Path: repo}, {Path: other, Name: "other"}} {
		if err := gc.AddRepo(entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := gc.Save(); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	boot := func(label string, warm bool) {
		t.Helper()
		snapshot := f.cm.RepoTrackSnapshot()
		selected := f.mi.ResolveConfiguredRepos(t.Context(), f.cm.Global().Repos)
		if len(selected) != 2 {
			t.Fatalf("%s: selected %+v, want both repositories", label, selected)
		}
		for _, entry := range selected {
			var err error
			if warm {
				prior := f.store.LoadFileMtimes(entry.Name)
				if len(prior) == 0 {
					t.Fatalf("%s: no persisted mtimes for %s; the second boot would not be warm", label, entry.Name)
				}
				_, err = f.mi.ReconcileRepoCtx(t.Context(), entry, prior)
			} else {
				_, err = f.mi.TrackRepoCtx(t.Context(), entry)
			}
			if err != nil {
				t.Fatalf("%s: load %s: %v", label, entry.Name, err)
			}
		}
		if meta := f.mi.GetMetadata("repo"); meta == nil || !samePathForTest(meta.RootPath, mainWT) {
			t.Fatalf("%s: repo registered as %+v, want %s", label, meta, mainWT)
		}
		if f.mi.GetMetadata("other") == nil {
			t.Fatalf("%s: other was not registered", label)
		}
		if repos := f.cm.Global().Repos; len(repos) != 2 {
			t.Fatalf("%s: the config gained entries: %+v", label, repos)
		}
		if f.cm.RepoTrackSnapshot() != snapshot {
			t.Fatalf("%s: loading the repositories changed the repository-list revision", label)
		}
		if err := f.cm.Global().Save(); err != nil {
			t.Fatal(err)
		}
		if now, err := os.ReadFile(f.cfgPath); err != nil || string(now) != string(written) {
			t.Fatalf("%s: the config file was rewritten:\n%s", label, now)
		}
	}
	boot("first boot", false)
	f.restart()
	boot("warm restart", true)
}

// TestSetPrimarySkipsTheBareRoot moves the primary between two worktrees of a
// bare repository. The bare folder is a checkout of the family too, but it has
// no files a layer could be built from, so it is not a dependent.
func TestSetPrimarySkipsTheBareRoot(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	seed := f.gitRepo("seed")
	bare := filepath.Join(f.dir, "repo.git")
	runGit(t, seed, "clone", "-q", "--bare", "--", seed, bare)
	first, second := f.worktreeOf(bare, "first"), f.worktreeOf(bare, "second")
	dormant := f.worktreeOf(bare, "dormant")

	_, err := f.lc.Register(ctx, config.RepoEntry{Path: first}, TrackSourceCLI)
	require.NoError(t, err)
	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: second}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	_, err = f.lc.Sweep(ctx)
	require.NoError(t, err)

	checkouts, err := f.catalog.ListCheckouts(ctx, tracked.FamilyID)
	require.NoError(t, err)
	var bareListed bool
	var worktreeID string
	for _, checkout := range checkouts {
		if IsBareRepoRoot(checkout.RootPath) {
			bareListed = true
		}
		if filepath.Base(checkout.RootPath) == filepath.Base(dormant) {
			worktreeID = checkout.CheckoutID
		}
	}
	require.True(t, bareListed, "the family lists its bare folder")
	require.NotEmpty(t, worktreeID)

	preview, err := f.lc.PreviewSetPrimary(ctx, tracked.GraphID)
	require.NoError(t, err)
	require.True(t, preview.Ready, "blockers: %v", preview.Blockers)
	require.Len(t, preview.Dependents, 1)
	require.Equal(t, worktreeID, preview.Dependents[0].ID)

	result, err := f.lc.SetPrimary(ctx, tracked.GraphID)
	require.NoError(t, err)
	require.Equal(t, []string{worktreeID}, result.Rebuilt)
	require.Empty(t, result.Stale)
	require.Empty(t, result.Errors)
}
