package gitstate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/pathkey"
)

// Every row compares the marker reading with Git's own answer for the same
// directory. A row either agrees with Git exactly, or the marker declines
// (ok=false) and the caller asks Git: those are the only two outcomes.
func TestResolveFamilyDirsFromMarkerAgreesWithGitOrFallsBack(t *testing.T) {
	root := tempRoot(t)
	primary := initRepo(t, filepath.Join(root, "primary"))
	sibling := addWorktree(t, primary, filepath.Join(root, "sibling"), "--detach")
	nested := addWorktree(t, primary, filepath.Join(primary, ".agents", "worktrees", "a"), "--detach")
	if err := os.MkdirAll(filepath.Join(nested, "sub", "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	relative := filepath.Join(root, "relative")
	if _, err := tryGit(t, primary, "-c", "worktree.useRelativePaths=true", "worktree", "add", "-q", "--detach", relative); err != nil {
		relative = "" // git older than 2.48 cannot write relative links
	}
	hub := initBareRepo(t, filepath.Join(root, "hub.git"), true)
	git(t, primary, "push", "-q", hub, "main")
	hubWorktree := filepath.Join(root, "hub-main")
	git(t, hub, "worktree", "add", "-q", hubWorktree, "main")

	// A submodule's .git file names <super>/.git/modules/<name>.
	subSource := initRepo(t, filepath.Join(root, "sub-source"))
	super := initRepo(t, filepath.Join(root, "super"))
	git(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSource, "mod")
	submodule := filepath.Join(super, "mod")

	broken := addWorktree(t, primary, filepath.Join(root, "broken"), "--detach")
	brokenAdmin := filepath.Join(primary, ".git", "worktrees", "broken")
	if err := os.WriteFile(filepath.Join(brokenAdmin, "gitdir"), []byte(filepath.Join(root, "elsewhere", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	includes := initRepo(t, filepath.Join(root, "includes"))
	git(t, includes, "config", "include.path", filepath.Join(root, "extra.gitconfig"))
	includeIf := initRepo(t, filepath.Join(root, "includeif"))
	git(t, includeIf, "config", "includeIf.gitdir:/nowhere/.path", filepath.Join(root, "extra.gitconfig"))
	coreWorktree := initRepo(t, filepath.Join(root, "core-worktree"))
	git(t, coreWorktree, "config", "core.worktree", coreWorktree)

	type row struct {
		name     string
		dir      string
		wantOK   bool
		admin    string
		wantRoot string
	}
	rows := []row{
		{"main checkout", primary, true, MainAdminName, primary},
		{"main checkout subdirectory", filepath.Join(primary, ".agents"), true, MainAdminName, primary},
		{"absolute gitdir", sibling, true, "sibling", sibling},
		{"nested worktree", nested, true, "a", nested},
		{"nested worktree subdirectory", filepath.Join(nested, "sub", "deeper"), true, "a", nested},
		{"bare hub worktree", hubWorktree, true, "hub-main", hubWorktree},
		{"submodule", submodule, false, "", ""},
		{"broken back-link", broken, false, "", ""},
		{"include", includes, false, "", ""},
		{"includeIf", includeIf, false, "", ""},
		{"core.worktree", coreWorktree, false, "", ""},
	}
	if relative != "" {
		rows = append(rows, row{"relative gitdir", relative, true, "relative", relative})
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			m, ok := ResolveFamilyDirsFromMarker(tc.dir)
			if runtime.GOOS == "windows" {
				// Windows always defers to Git.
				if ok {
					t.Fatalf("marker answered on Windows: %+v", m)
				}
				return
			}
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (%+v)", ok, tc.wantOK, m)
			}
			if !ok {
				return
			}
			gitDir, commonDir, err := ResolveFamilyDirs(context.Background(), tc.dir)
			if err != nil {
				t.Fatal(err)
			}
			if m.GitDir != gitDir || m.CommonDir != commonDir {
				t.Fatalf("marker says git=%q common=%q; git says git=%q common=%q", m.GitDir, m.CommonDir, gitDir, commonDir)
			}
			top := git(t, tc.dir, "rev-parse", "--show-toplevel")
			if !samePath(m.Root, top) || !samePath(m.Root, tc.wantRoot) || m.AdminName != tc.admin {
				t.Fatalf("marker root=%q admin=%q; git top=%q, want root %q admin %q", m.Root, m.AdminName, top, tc.wantRoot, tc.admin)
			}
		})
	}

	t.Run("discovery environment", func(t *testing.T) {
		for _, key := range discoveryEnv {
			t.Run(key, func(t *testing.T) {
				t.Setenv(key, "")
				if m, ok := ResolveFamilyDirsFromMarker(sibling); ok {
					t.Fatalf("%s set, marker still answered: %+v", key, m)
				}
			})
		}
	})
	t.Run("foreign owner", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("ownership is a Unix check")
		}
		saved := markerCallerUID
		markerCallerUID = func() int { return os.Geteuid() + 1 }
		defer func() { markerCallerUID = saved }()
		if m, ok := ResolveFamilyDirsFromMarker(sibling); ok {
			t.Fatalf("checkout owned by another user still answered: %+v", m)
		}
	})
	t.Run("oversized marker", func(t *testing.T) {
		dir := filepath.Join(root, "oversized")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+strings.Repeat("x", maxWorktreeMarkerBytes)), 0o644); err != nil {
			t.Fatal(err)
		}
		if m, ok := ResolveFamilyDirsFromMarker(dir); ok {
			t.Fatalf("oversized marker answered: %+v", m)
		}
	})
}

func TestFamilyMarkerNumberedConfig(t *testing.T) {
	root := tempRoot(t)
	primary := initRepo(t, filepath.Join(root, "primary"))
	wt := addWorktree(t, primary, filepath.Join(root, "wt"), "--detach")
	marker, err := ResolveFamilyMarker(t.Context(), wt)
	if err != nil {
		t.Fatal(err)
	}
	commit := git(t, wt, "rev-parse", "HEAD")
	t.Setenv("GIT_CONFIG_KEY_0", "maintenance.auto")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")
	for _, tc := range []struct {
		name, count, key, value string
		safe                    bool
	}{
		{"none", "0", "include.path", "elsewhere", true},
		{"maintenance", "2", "gc.auto", "0", true},
		{"redirect", "2", "core.worktree", primary, false},
		{"include", "2", "include.path", "elsewhere", false},
		{"conditional include", "2", "includeIf.gitdir:**.path", "elsewhere", false},
		{"replacement", "2", "core.useReplaceRefs", "false", false},
		{"unknown", "2", "gc.other", "0", false},
		{"empty count", "", "gc.auto", "0", false},
		{"negative count", "-1", "gc.auto", "0", false},
		{"bad count", "2x", "gc.auto", "0", false},
		{"missing key", "2", "", "0", false},
		{"missing value", "2", "gc.auto", "", false},
		{"bad boolean", "2", "maintenance.auto", "maybe", false},
		{"bad integer", "2", "gc.auto", "0x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_COUNT", tc.count)
			t.Setenv("GIT_CONFIG_KEY_1", tc.key)
			t.Setenv("GIT_CONFIG_VALUE_1", tc.value)
			if got, ok := ResolveFamilyDirsFromMarker(wt); ok != (tc.safe && markerResolutionSupported) || ok && got != marker {
				t.Fatalf("marker = %+v, ok = %v, safe = %v", got, ok, tc.safe)
			}
			if got := marker.ConfirmsPinnedHead("", commit); got != tc.safe {
				t.Fatalf("confirmed cached HEAD = %v, want %v", got, tc.safe)
			}
		})
	}
}

// ResolveFamilyMarker falls back to one Git process whenever the marker
// declines, and returns the same answer Git gives.
func TestResolveFamilyMarkerFallsBackToOneGitCall(t *testing.T) {
	root := tempRoot(t)
	primary := initRepo(t, filepath.Join(root, "primary"))
	wt := addWorktree(t, primary, filepath.Join(root, "wt"), "--detach")
	git(t, primary, "config", "include.path", filepath.Join(root, "extra.gitconfig"))
	var spawns atomic.Int64
	ctx := gitcmd.WithSpawnCounter(context.Background(), &spawns)
	m, err := ResolveFamilyMarker(ctx, filepath.Join(wt))
	if err != nil {
		t.Fatal(err)
	}
	if got := spawns.Load(); got != 1 {
		t.Fatalf("fallback took %d Git processes, want 1", got)
	}
	if !samePath(m.Root, wt) || m.AdminName != "wt" || !samePath(m.CommonDir, filepath.Join(primary, ".git")) {
		t.Fatalf("fallback marker %+v", m)
	}
}

// ResolveFamilyMarkerAndHead returns the same answer as the separate calls
// from one Git invocation, for a main checkout and a linked worktree.
func TestResolveFamilyMarkerAndHeadMatchesSeparateCalls(t *testing.T) {
	root := tempRoot(t)
	primary := initRepo(t, filepath.Join(root, "primary"))
	wt := addWorktree(t, primary, filepath.Join(root, "wt"), "--detach")
	git(t, primary, "config", "include.path", filepath.Join(root, "extra.gitconfig"))
	for name, dir := range map[string]string{"primary": primary, "worktree": wt} {
		t.Run(name, func(t *testing.T) {
			var spawns atomic.Int64
			m, head, ok := ResolveFamilyMarkerAndHead(gitcmd.WithSpawnCounter(context.Background(), &spawns), dir)
			if !ok {
				t.Fatal("combined resolution declined")
			}
			if got := spawns.Load(); got != 1 {
				t.Fatalf("combined resolution spawned %d Git processes, want 1", got)
			}
			wantM, err := ResolveFamilyMarker(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if !samePath(m.Root, wantM.Root) || !samePath(m.GitDir, wantM.GitDir) ||
				!samePath(m.CommonDir, wantM.CommonDir) || m.AdminName != wantM.AdminName {
				t.Fatalf("combined marker %+v, want %+v", m, wantM)
			}
			wantHead, err := SampleHEAD(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if head != wantHead {
				t.Fatalf("combined HEAD %+v, want %+v", head, wantHead)
			}
		})
	}
}

// buildFamily makes a primary with n sibling worktrees, plus extra ones.
func buildFamily(t *testing.T, n int) (root, primary string) {
	t.Helper()
	root = tempRoot(t)
	primary = initRepo(t, filepath.Join(root, "primary"))
	for i := range n {
		addWorktree(t, primary, filepath.Join(root, fmt.Sprintf("wt-%03d", i)), "--detach")
	}
	return root, primary
}

// A whole-family inventory names every linked worktree from its marker
// files: two Git processes at N = 220, not one per worktree.
func TestInventoryTakesTwoGitProcessesAtAnyFamilySize(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves each worktree through Git")
	}
	root, primary := buildFamily(t, 220)
	var spawns atomic.Int64
	inv, err := Inventory(gitcmd.WithSpawnCounter(context.Background(), &spawns), primary)
	if err != nil {
		t.Fatal(err)
	}
	if got := spawns.Load(); got != 2 {
		t.Fatalf("Inventory took %d Git processes at N = 220, want 2", got)
	}
	if len(inv.Records) != 221 {
		t.Fatalf("listed %d records, want 221", len(inv.Records))
	}
	for _, r := range inv.Records[1:] {
		if want := filepath.Base(r.Path); r.AdminName != want {
			t.Fatalf("record %s has admin name %q, want %q", r.Path, r.AdminName, want)
		}
	}
	_ = root
}

// With worktree.useRelativePaths the admin directory records a relative
// gitdir. The admin index resolves it, so a worktree whose root is gone
// still has its admin name.
func TestInventoryNamesDepartedWorktreeWithRelativeGitdir(t *testing.T) {
	root := tempRoot(t)
	primary := initRepo(t, filepath.Join(root, "primary"))
	gone := filepath.Join(root, "gone")
	if _, err := tryGit(t, primary, "-c", "worktree.useRelativePaths=true", "worktree", "add", "-q", "--detach", gone); err != nil {
		t.Skipf("git cannot write relative worktree links: %v", err)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	inv, err := Inventory(context.Background(), primary)
	if err != nil {
		t.Fatal(err)
	}
	if r := recordFor(t, inv, gone); r.RootAccessible || r.AdminName != "gone" {
		t.Fatalf("departed worktree record: %+v", r)
	}
}

// One listing, one annotated record: the deepest one holding the cwd.
func TestInventorySelectedListsOnceAndAnnotatesTheDeepestRecord(t *testing.T) {
	root, primary := buildFamily(t, 220)
	nested := addWorktree(t, primary, filepath.Join(primary, ".agents", "worktrees", "a"), "--detach")
	cwd := filepath.Join(nested, "sub")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := ResolveFamilyMarker(context.Background(), cwd)
	if err != nil {
		t.Fatal(err)
	}
	var spawns atomic.Int64
	inv, err := InventorySelected(gitcmd.WithSpawnCounter(context.Background(), &spawns), m, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if got := spawns.Load(); got != 1 {
		t.Fatalf("InventorySelected took %d Git processes, want 1", got)
	}
	selected, ok := inv.SelectedRecord()
	if !inv.Partial || !ok || !samePath(selected.Path, nested) || selected.AdminName != "a" || !selected.RootAccessible {
		t.Fatalf("selected %+v partial=%v", selected, inv.Partial)
	}
	if !inv.Records[0].IsMain || inv.Records[0].AdminName != MainAdminName {
		t.Fatalf("main record not marked: %+v", inv.Records[0])
	}
	annotated := 0
	for i, r := range inv.Records {
		if i != 0 && i != inv.Selected && (r.AdminName != "" || r.RootAccessible) {
			t.Fatalf("unselected record %s was annotated: %+v", r.Path, r)
		}
		if r.AdminName != "" {
			annotated++
		}
	}
	if annotated != 2 || len(inv.Records) != 222 {
		t.Fatalf("annotated %d of %d records", annotated, len(inv.Records))
	}
	if !pathkey.EqualPaths(inv.GitDir, m.GitDir) || !pathkey.EqualPaths(inv.CommonDir, m.CommonDir) {
		t.Fatalf("inventory dirs %q %q, marker %q %q", inv.GitDir, inv.CommonDir, m.GitDir, m.CommonDir)
	}
	_ = root
}

// The listed HEAD pairs the listing's commit with that commit's tree.
func TestSampleListedHEADPairsCommitAndTree(t *testing.T) {
	root := tempRoot(t)
	primary := initRepo(t, filepath.Join(root, "primary"))
	wt := addWorktree(t, primary, filepath.Join(root, "wt"), "-b", "feature")
	m, err := ResolveFamilyMarker(context.Background(), wt)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := InventorySelected(context.Background(), m, wt)
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := inv.SelectedRecord()
	if err := os.WriteFile(filepath.Join(wt, "later.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, wt, "add", "later.txt")
	git(t, wt, "commit", "-q", "-m", "later")
	var spawns atomic.Int64
	state, err := SampleListedHEAD(gitcmd.WithSpawnCounter(context.Background(), &spawns), wt, *listed)
	if err != nil {
		t.Fatal(err)
	}
	if spawns.Load() != 1 {
		t.Fatalf("listed HEAD took %d Git processes, want 1", spawns.Load())
	}
	if state.CommitOID != listed.HEADOID || state.Ref != "refs/heads/feature" {
		t.Fatalf("listed HEAD %+v, listing %+v", state, listed)
	}
	if tree := git(t, wt, "rev-parse", listed.HEADOID+"^{tree}"); state.TreeOID != tree {
		t.Fatalf("tree %s, the listed commit's tree is %s", state.TreeOID, tree)
	}
}
