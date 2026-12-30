//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/resolver"
)

func TestCrossWorkspaceLookupRefreshesRulesWithGlobalWorkspacePrecedence(t *testing.T) {
	repoDir := t.TempDir()
	// A repository's own dependencies are ignored; only its global-config
	// entry's count.
	writeWorkspaceLookupTestFile(t, filepath.Join(repoDir, ".gortex.yaml"), `workspace: repo-local
cross_workspace_deps:
  - workspace: ignored
    modules: [example.com/ignored]
    mode: read-only
`)

	globalPath := filepath.Join(t.TempDir(), "config.yaml")
	writeWorkspaceLookupTestFile(t, globalPath, fmt.Sprintf(`repos:
  - path: %q
    name: repo-a
    workspace: global-source
    cross_workspace_deps:
      - workspace: shared
        modules: [example.com/shared]
        mode: read-only
`, repoDir))
	configMgr, err := config.NewConfigManager(globalPath)
	if err != nil {
		t.Fatalf("new config manager: %v", err)
	}
	configMgr.LoadWorkspaceConfig("repo-a", repoDir)

	mi := &MultiIndexer{
		configMgr: configMgr,
		repos: map[string]*RepoMetadata{
			"repo-a": {RepoPrefix: "repo-a", RootPath: repoDir},
		},
	}
	lookup := mi.crossWorkspaceLookup()
	passLookup := mi.crossWorkspacePassLookup()

	if got := lookup("repo-local"); got != nil {
		t.Fatalf("local workspace must lose to global override, got %#v", got)
	}
	assertWorkspaceLookupRule(t, lookup("global-source"), "shared", "example.com/shared")

	// The long-lived watcher lookup refreshes after a workspace-config
	// revision, while a pass lookup retains its construction-time snapshot.
	writeWorkspaceLookupTestFile(t, globalPath, fmt.Sprintf(`repos:
  - path: %q
    name: repo-a
    workspace: global-source
    cross_workspace_deps:
      - workspace: changed
        modules: [example.com/changed]
        mode: read-only
`, repoDir))
	if err := configMgr.Reload(); err != nil {
		t.Fatalf("reload global config: %v", err)
	}
	configMgr.LoadWorkspaceConfig("repo-a", repoDir)
	assertWorkspaceLookupRule(t, lookup("global-source"), "changed", "example.com/changed")
	assertWorkspaceLookupRule(t, passLookup("global-source"), "shared", "example.com/shared")

	// A global reload also rotates the epoch. Reload clears per-repo config,
	// so reload it exactly as the daemon controller does before consulting
	// the existing watcher lookup again.
	writeWorkspaceLookupTestFile(t, globalPath, fmt.Sprintf(`repos:
  - path: %q
    name: repo-a
    workspace: reloaded-source
    cross_workspace_deps:
      - workspace: changed
        modules: [example.com/changed]
        mode: read-only
`, repoDir))
	if err := configMgr.Reload(); err != nil {
		t.Fatalf("reload global config: %v", err)
	}
	configMgr.LoadWorkspaceConfig("repo-a", repoDir)
	if got := lookup("global-source"); got != nil {
		t.Fatalf("stale global workspace survived reload: %#v", got)
	}
	assertWorkspaceLookupRule(t, lookup("reloaded-source"), "changed", "example.com/changed")
}

func TestCrossWorkspacePassUsesAllSlugOwners(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	global := fmt.Sprintf(`repos:
  - path: %q
    name: a
  - path: %q
    name: b
    cross_workspace_deps:
      - workspace: target
        modules: [example.com/b]
        mode: read-only
`, a, b)
	mi := slugClashMI(t, global, map[string]string{"a": a, "b": b}, map[string]string{
		"a": "workspace: shared\n", "b": "workspace: shared\n",
	})
	lookup := mi.crossWorkspacePassLookup()
	if got := lookup("shared"); len(got) != 0 {
		t.Fatalf("non-publishing owner inherited the losing claimant's rules: %#v", got)
	}
	assertWorkspaceLookupRule(t, lookup("b"), "target", "example.com/b")
}

func TestCrossWorkspacePassTracksLivePublishers(t *testing.T) {
	a, b, other := t.TempDir(), t.TempDir(), t.TempDir()
	global := fmt.Sprintf(`repos:
  - path: %q
    name: other
    cross_workspace_deps:
      - workspace: ""
  - path: %q
    name: b
    workspace: source
    cross_workspace_deps:
      - workspace: second
        modules: [example.com/b]
        mode: read-only
projects:
  tools:
    repos:
      - path: %q
        name: a
        workspace: source
        cross_workspace_deps:
          - workspace: first
            modules: [example.com/a]
            mode: read-only
`, other, b, a)
	mi := slugClashMI(t, global, map[string]string{"other": other}, map[string]string{"other": "workspace: source\n"})
	mi.configMgr.LoadWorkspaceConfig("a", a)
	mi.configMgr.LoadWorkspaceConfig("b", b)
	mi.remoteHostsWorkspace = func(name string) bool {
		t.Errorf("unexpected ownership check for %q without a live dependency", name)
		return false
	}
	empty := mi.crossWorkspacePassLookup()
	mi.remoteHostsWorkspace = nil

	// Same config revision and repo count, different live publisher.
	delete(mi.repos, "other")
	mi.repos["a"] = &RepoMetadata{RepoPrefix: "a", RootPath: a}
	one := mi.crossWorkspacePassLookup()
	mi.repos["b"] = &RepoMetadata{RepoPrefix: "b", RootPath: b}
	both := mi.crossWorkspacePassLookup()("source")
	if got := empty("source"); len(got) != 0 {
		t.Fatalf("inactive publishers contributed rules: %#v", got)
	}
	assertWorkspaceLookupRule(t, one("source"), "first", "example.com/a")
	if len(both) != 2 {
		t.Fatalf("expected both publishers, got %#v", both)
	}
	assertWorkspaceLookupRule(t, both[:1], "first", "example.com/a")
	assertWorkspaceLookupRule(t, both[1:], "second", "example.com/b")
}

func TestCrossWorkspaceLookupDoesNotAllocateAfterConstruction(t *testing.T) {
	repoDir := t.TempDir()
	globalPath := filepath.Join(t.TempDir(), "config.yaml")
	writeWorkspaceLookupTestFile(t, globalPath, fmt.Sprintf(`repos:
  - path: %q
    name: repo-a
    workspace: source
    cross_workspace_deps:
      - workspace: target
        modules: [example.com/one, example.com/two]
        mode: read-only
`, repoDir))
	configMgr, err := config.NewConfigManager(globalPath)
	if err != nil {
		t.Fatalf("new config manager: %v", err)
	}
	configMgr.LoadWorkspaceConfig("repo-a", repoDir)

	mi := &MultiIndexer{
		configMgr: configMgr,
		repos: map[string]*RepoMetadata{
			"repo-a": {RepoPrefix: "repo-a", RootPath: repoDir},
		},
	}
	lookup := mi.crossWorkspaceLookup()

	rules := lookup("source")
	if len(rules) != 1 || len(rules[0].Modules) != 2 {
		t.Fatalf("unexpected lookup: %#v", rules)
	}
	if allocs := testing.AllocsPerRun(1000, func() {
		rules = lookup("source")
	}); allocs != 0 {
		t.Fatalf("lookup allocated after construction: %v allocs/run", allocs)
	}
}

func TestCrossWorkspaceLookupConcurrentRefresh(t *testing.T) {
	repoDir := t.TempDir()
	globalPath := filepath.Join(t.TempDir(), "config.yaml")
	writeWorkspaceLookupTestFile(t, globalPath, workspaceLookupConfig(repoDir, "target-a", "example.com/a"))
	configMgr, err := config.NewConfigManager(globalPath)
	if err != nil {
		t.Fatalf("new config manager: %v", err)
	}
	configMgr.LoadWorkspaceConfig("repo-a", repoDir)
	mi := &MultiIndexer{
		configMgr: configMgr,
		repos: map[string]*RepoMetadata{
			"repo-a": {RepoPrefix: "repo-a", RootPath: repoDir},
		},
	}
	lookup := mi.crossWorkspaceLookup()

	stop := make(chan struct{})
	errCh := make(chan error, 4)
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				rules := lookup("source")
				if len(rules) != 1 || len(rules[0].Modules) != 1 {
					errCh <- fmt.Errorf("incomplete snapshot: %#v", rules)
					return
				}
				if rules[0].Workspace != "target-a" && rules[0].Workspace != "target-b" {
					errCh <- fmt.Errorf("unexpected snapshot: %#v", rules)
					return
				}
			}
		}()
	}
	for i := range 20 {
		if i%2 == 0 {
			writeWorkspaceLookupTestFile(t, globalPath, workspaceLookupConfig(repoDir, "target-b", "example.com/b"))
		} else {
			writeWorkspaceLookupTestFile(t, globalPath, workspaceLookupConfig(repoDir, "target-a", "example.com/a"))
		}
		if err := configMgr.Reload(); err != nil {
			t.Fatalf("reload: %v", err)
		}
		configMgr.LoadWorkspaceConfig("repo-a", repoDir)
	}
	close(stop)
	readers.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func workspaceLookupConfig(repoDir, target, module string) string {
	return fmt.Sprintf(`repos:
  - path: %q
    name: repo-a
    workspace: source
    cross_workspace_deps:
      - workspace: %s
        modules: [%s]
        mode: read-only
`, repoDir, target, module)
}

func assertWorkspaceLookupRule(t *testing.T, rules []resolver.CrossWorkspaceDepRule, workspace, module string) {
	t.Helper()
	if len(rules) != 1 {
		t.Fatalf("got %d rules, want 1: %#v", len(rules), rules)
	}
	if rules[0].Workspace != workspace {
		t.Fatalf("workspace = %q, want %q", rules[0].Workspace, workspace)
	}
	if len(rules[0].Modules) != 1 || rules[0].Modules[0] != module {
		t.Fatalf("modules = %#v, want [%q]", rules[0].Modules, module)
	}
}

func writeWorkspaceLookupTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
