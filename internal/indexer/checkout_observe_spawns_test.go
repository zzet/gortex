package indexer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/search"
)

// countingGit puts a `git` first on PATH that records every invocation's
// argv, one NUL-separated line per process, and then runs the real Git.
type countingGit struct {
	log string
}

func installCountingGit(t testing.TB) *countingGit {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the counting git shim is a shell script")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "argv.log")
	// Restore PATH so a Git wrapper searching for the real binary cannot re-enter the counter.
	script := fmt.Sprintf("#!/bin/sh\nexport PATH=${PATH#*:}\nfor a in \"$@\"; do printf '%%s\\0' \"$a\"; done >> %q\nprintf '\\n' >> %q\nexec %q \"$@\"\n", log, log, real)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &countingGit{log: log}
}

// reset forgets every invocation recorded so far.
func (g *countingGit) reset(t testing.TB) {
	t.Helper()
	if err := os.WriteFile(g.log, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// spawns returns the recorded invocations whose subcommand is one of subs.
func (g *countingGit) spawns(t testing.TB, subs ...string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(g.log)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		args := strings.Split(strings.TrimSuffix(string(line), "\x00"), "\x00")
		sub := gitSubcommand(args)
		for _, want := range subs {
			if sub == want {
				out = append(out, args)
				break
			}
		}
	}
	return out
}

// gitSubcommand skips Git's global options the way gitcmd builds them.
func gitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path", "--config-env", "--super-prefix":
			i++
			continue
		}
		if strings.HasPrefix(args[i], "-") {
			continue
		}
		return args[i]
	}
	return ""
}

// discoveryLayout builds one family shape: a registered primary, n linked
// worktrees already in the family, and a path inside one new worktree that the
// catalog has never seen.
type discoveryLayout struct {
	name string
	// build returns the root to register and a function adding a linked
	// worktree named name, returning its root.
	build func(t testing.TB, dir string) (primary string, add func(name string) string)
	// cwd maps the new worktree's root to the request path.
	cwd func(t testing.TB, root string) string
}

func discoveryLayouts() []discoveryLayout {
	commitTree := func(t testing.TB, dir string) {
		builderGit(t, dir, "init", "--initial-branch=main")
		builderWriteTree(t, dir, builderTreeA())
		builderGit(t, dir, "add", "-A")
		builderGit(t, dir, "commit", "-m", "primary")
	}
	return []discoveryLayout{
		{
			name: "sibling",
			build: func(t testing.TB, dir string) (string, func(string) string) {
				primary := filepath.Join(dir, "primary")
				if err := os.Mkdir(primary, 0o755); err != nil {
					t.Fatal(err)
				}
				commitTree(t, primary)
				return primary, func(name string) string {
					root := filepath.Join(dir, name)
					builderGit(t, primary, "worktree", "add", "-q", "--detach", root)
					return root
				}
			},
			cwd: func(_ testing.TB, root string) string { return root },
		},
		{
			name: "bare_hub",
			build: func(t testing.TB, dir string) (string, func(string) string) {
				seed := filepath.Join(dir, "seed")
				if err := os.Mkdir(seed, 0o755); err != nil {
					t.Fatal(err)
				}
				commitTree(t, seed)
				hub := filepath.Join(dir, "hub")
				builderGit(t, dir, "clone", "-q", "--bare", "--", seed, filepath.Join(hub, ".git"))
				main := filepath.Join(hub, "main")
				builderGit(t, hub, "worktree", "add", "-q", main, "main")
				return main, func(name string) string {
					root := filepath.Join(hub, name)
					builderGit(t, hub, "worktree", "add", "-q", "--detach", root)
					return root
				}
			},
			cwd: func(_ testing.TB, root string) string { return root },
		},
		{
			name: "nested",
			build: func(t testing.TB, dir string) (string, func(string) string) {
				primary := filepath.Join(dir, "primary")
				if err := os.Mkdir(primary, 0o755); err != nil {
					t.Fatal(err)
				}
				commitTree(t, primary)
				return primary, func(name string) string {
					root := filepath.Join(primary, ".agents", "worktrees", name)
					builderGit(t, primary, "worktree", "add", "-q", "--detach", root)
					return root
				}
			},
			cwd: func(t testing.TB, root string) string {
				sub := filepath.Join(root, "sub")
				if err := os.Mkdir(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				return sub
			},
		},
	}
}

// newDiscoveryLifecycle registers primary in a fresh lifecycle, with the same
// closed test-local build gate as newCheckoutObservationFixture.
func newDiscoveryLifecycle(t testing.TB, primary string) (*CheckoutLifecycle, string) {
	t.Helper()
	store := builderOpenStore(t, "discovery")
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(configPath)
	if err := gc.Save(); err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(configPath)
	if err != nil {
		t.Fatal(err)
	}
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	lc, err := NewCheckoutLifecycle(CheckoutLifecycleConfig{MultiIndexer: mi, ConfigManager: cm, Graph: store, Logger: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { _ = lc.Close(); _ = mi.Close(context.Background()) }) })
	tracked, err := lc.Register(context.Background(), config.RepoEntry{Path: primary, Name: "primary"}, TrackSourceCLI)
	if err != nil || tracked.CatalogErr != nil {
		t.Fatalf("register primary: %v %v", err, tracked.CatalogErr)
	}
	lc.SetBuildGate(NewViewBuildGate())
	return lc, tracked.FamilyID
}

// firstRequestDiscoverySpawns builds layout with n existing linked worktrees,
// adds one more and makes the first request in it. It returns the Git
// processes the discovery entry counted and, where a counting git shim can be
// installed, the ones the shim saw until the identity was allocated.
func firstRequestDiscoverySpawns(t *testing.T, layout discoveryLayout, n int) (entry int64, shim [][]string, shimmed bool) {
	t.Helper()
	builderIsolateGit(t)
	var counting *countingGit
	if runtime.GOOS != "windows" {
		counting = installCountingGit(t)
	}
	dir := builderTempDir(t, "spawns")
	primary, add := layout.build(t, dir)
	lc, familyID := newDiscoveryLifecycle(t, primary)
	for i := range n {
		add(fmt.Sprintf("wt-%03d", i))
	}
	root := add("new")
	cwd := layout.cwd(t, root)
	if counting != nil {
		counting.reset(t)
	}
	checkout, found, err := observeCheckoutUntilSettled(t, lc, cwd)
	if counting != nil {
		shim = counting.spawns(t, "rev-parse", "worktree", "symbolic-ref")
	}
	if err != nil || !found || checkout.FamilyID != familyID {
		t.Fatalf("%s n=%d: first request was not identified: %+v found=%v err=%v", layout.name, n, checkout, found, err)
	}
	job := checkoutObservationJobForTest(lc, root)
	if job == nil {
		t.Fatalf("%s n=%d: no discovery entry for the worktree root", layout.name, n)
	}
	return job.spawns.Load(), shim, counting != nil
}

// TestFirstRequestDiscoveryGitSpawns: identifying one new worktree costs a
// fixed number of Git processes whatever the family's size and shape. On Unix
// that is the one listing and the listed commit's tree; Windows adds the one
// rev-parse that resolves the checkout, since its markers are not read
// directly. Before this change it was one process per linked worktree plus
// seven (227 at N = 220).
func TestFirstRequestDiscoveryGitSpawns(t *testing.T) {
	want := int64(2)
	if runtime.GOOS == "windows" {
		want = 3
	}
	for _, layout := range discoveryLayouts() {
		for _, n := range []int{1, 20, 220} {
			t.Run(fmt.Sprintf("%s/n=%d", layout.name, n), func(t *testing.T) {
				entry, shim, shimmed := firstRequestDiscoverySpawns(t, layout, n)
				if entry != want {
					t.Fatalf("discovery entry counted %d Git processes, want %d", entry, want)
				}
				if shimmed && int64(len(shim)) != entry {
					t.Fatalf("the git shim saw %d processes, the entry counted %d: %q", len(shim), entry, shim)
				}
			})
		}
	}
}
