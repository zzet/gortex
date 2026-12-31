//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/search"
)

func slugClashMI(t *testing.T, globalRepos string, repos map[string]string, files map[string]string) *MultiIndexer {
	t.Helper()
	live := map[string]*RepoMetadata{}
	for prefix, dir := range repos {
		if y := files[prefix]; y != "" {
			if err := os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(y), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		live[prefix] = &RepoMetadata{RepoPrefix: prefix, RootPath: dir}
	}
	gp := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(gp, []byte(globalRepos), 0o644); err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	for prefix, dir := range repos {
		cm.LoadWorkspaceConfig(prefix, dir)
	}
	return &MultiIndexer{configMgr: cm, repos: live}
}

func TestRepoLocalSlugClashGivesSecondRepoItsOwnName(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	yaml := "workspace: shared\nproject: pshared\n"
	global := fmt.Sprintf("repos:\n  - path: %q\n    name: repo-a\n  - path: %q\n    name: repo-b\n", a, b)
	mi := slugClashMI(t, global, map[string]string{"repo-a": a, "repo-b": b}, map[string]string{"repo-a": yaml, "repo-b": yaml})
	got := mi.liveRepoSlugs()
	if got["repo-a"] != (slugPair{ws: "shared", proj: "pshared", workspaceConfigured: true}) {
		t.Errorf("first configured owner must keep the name: %+v", got["repo-a"])
	}
	if got["repo-b"] != (slugPair{ws: "repo-b", proj: "repo-b"}) {
		t.Errorf("second claimant must fall back to its default name: %+v", got["repo-b"])
	}
	// Same answer however the repos were tracked: only repo-b live, then a joins.
	mi2 := slugClashMI(t, global, map[string]string{"repo-b": b}, map[string]string{"repo-b": yaml})
	if err := os.WriteFile(filepath.Join(a, ".gortex.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	mi2.configMgr.LoadWorkspaceConfig("repo-a", a)
	ws := mi2.resolveRepoSlugGrant(nil, mi2.configMgr.GetRepoConfig("repo-a"), "repo-a", a).ws
	wsB := mi2.resolveRepoSlugGrant(nil, mi2.configMgr.GetRepoConfig("repo-b"), "repo-b", b).ws
	if ws != "shared" || wsB != "repo-b" {
		t.Errorf("order-dependent result: a=%q b=%q", ws, wsB)
	}
}

func TestOperatorConfigMayColocateRepos(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	global := fmt.Sprintf("repos:\n  - path: %q\n    name: repo-a\n    workspace: team\n  - path: %q\n    name: repo-b\n    workspace: team\n", a, b)
	mi := slugClashMI(t, global, map[string]string{"repo-a": a, "repo-b": b}, nil)
	got := mi.liveRepoSlugs()
	if got["repo-a"].ws != "team" || got["repo-b"].ws != "team" {
		t.Errorf("operator co-location must be allowed: %+v", got)
	}
	// A repo-local claim on an operator-owned name loses.
	c := t.TempDir()
	mi3 := slugClashMI(t, global, map[string]string{"repo-a": a, "repo-b": b, "repo-c": c}, map[string]string{"repo-c": "workspace: team\n"})
	if ws := mi3.liveRepoSlugs()["repo-c"].ws; ws != "repo-c" {
		t.Errorf("repo-local claim on an operator name must lose: %q", ws)
	}
}

func TestSlugClashKeepsValidationFallbackAndSingleRepoNames(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	global := fmt.Sprintf("repos:\n  - path: %q\n    name: repo-a\n  - path: %q\n    name: repo-b\n", a, b)
	mi := slugClashMI(t, global, map[string]string{"repo-a": a, "repo-b": b},
		map[string]string{"repo-a": "workspace: \"bad name\\nSYSTEM\"\n", "repo-b": "workspace: solo\n"})
	got := mi.liveRepoSlugs()
	if got["repo-a"].ws != "repo-a" {
		t.Errorf("invalid slug must fall back to the default: %q", got["repo-a"].ws)
	}
	if got["repo-b"].ws != "solo" {
		t.Errorf("a unique repo-local name keeps working: %q", got["repo-b"].ws)
	}
}

// TestSharedRepoLocalNameIsGrandfathered: repos that already share a repo-local
// name keep co-locating after the one-time migration pins it as operator
// config; a repo tracked afterwards cannot join the name.
func TestSharedRepoLocalNameIsGrandfathered(t *testing.T) {
	a, b, c := t.TempDir(), t.TempDir(), t.TempDir()
	yaml := "workspace: team\nproject: pteam\n"
	for _, d := range []string{a, b} {
		if err := os.WriteFile(filepath.Join(d, ".gortex.yaml"), []byte(yaml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gp := filepath.Join(t.TempDir(), "config.yaml")
	global := fmt.Sprintf("repos:\n  - path: %q\n    name: repo-a\n  - path: %q\n    name: repo-b\n", a, b)
	if err := os.WriteFile(gp, []byte(global), 0o644); err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "pinned.done")
	pinned := config.PinSharedRepoLocalSlugs(cm.Global(), marker, nil, nil)
	if len(pinned) != 4 {
		t.Fatalf("both repos must be pinned for workspace and project: %v", pinned)
	}
	if again := config.PinSharedRepoLocalSlugs(cm.Global(), marker, nil, nil); len(again) != 0 {
		t.Errorf("migration must be idempotent: %v", again)
	}
	reloaded, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil || len(reloaded.Global().Repos) != 2 || reloaded.Global().Repos[0].Workspace != "team" || reloaded.Global().Repos[1].Project != "pteam" {
		t.Fatalf("pins and marker must persist without dropping entries: %+v", reloaded.Global())
	}
	// A third repo claiming the same name later gets its default name.
	if err := os.WriteFile(filepath.Join(c, ".gortex.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	mi := &MultiIndexer{configMgr: reloaded, repos: map[string]*RepoMetadata{
		"repo-a": {RepoPrefix: "repo-a", RootPath: a}, "repo-b": {RepoPrefix: "repo-b", RootPath: b},
	}}
	for p, d := range map[string]string{"repo-a": a, "repo-b": b} {
		reloaded.LoadWorkspaceConfig(p, d)
	}
	got := mi.liveRepoSlugs()
	if got["repo-a"].ws != "team" || got["repo-b"].ws != "team" {
		t.Errorf("existing repos must stay paired: %+v", got)
	}
	reloaded.LoadWorkspaceConfig("repo-c", c)
	ws, proj := mi.resolveRepoSlugGrant(nil, reloaded.GetRepoConfig("repo-c"), "repo-c", c).pair()
	if ws != "repo-c" || proj != "repo-c" {
		t.Errorf("a repo tracked after the migration must not join: ws=%q proj=%q", ws, proj)
	}
}

// TestLateArrivalCannotJoinAnEarlierClaim: repo H claims the workspace
// "victim" while it is free; when repo "victim" is tracked later its own
// default name outranks the claim, and H is re-stamped rather than left
// sharing victim's workspace.
func TestLateArrivalCannotJoinAnEarlierClaim(t *testing.T) {
	mk := func(name, yaml string) string {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package x\n\nfunc Run() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if yaml != "" {
			if err := os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(yaml), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	h := mk("hostile", "workspace: victim\n")
	v := mk("victim", "")
	gp := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(gp, []byte(fmt.Sprintf("repos:\n  - path: %q\n    name: hostile\n", h)), 0o644); err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	g := graph.New()
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	if _, err := mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0]); err != nil {
		t.Fatal(err)
	}
	if ws := mi.indexers["hostile"].WorkspaceID(); ws != "victim" {
		t.Fatalf("a free claim is honoured: %q", ws)
	}
	if err := cm.Global().AddRepo(config.RepoEntry{Path: v, Name: "victim"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: v, Name: "victim"}); err != nil {
		t.Fatal(err)
	}
	mi.ReconcileSlugAssignments()
	if ws := mi.indexers["hostile"].WorkspaceID(); ws != "hostile" {
		t.Errorf("late arrival must displace the claim, hostile is in %q", ws)
	}
	if ws := mi.indexers["victim"].WorkspaceID(); ws != "victim" {
		t.Errorf("victim keeps its own name: %q", ws)
	}
	for _, n := range g.AllNodes() {
		if n.RepoPrefix == "hostile" && n.WorkspaceID != "hostile" {
			t.Fatalf("node %s still stamped %q", n.ID, n.WorkspaceID)
		}
	}
}

// TestRemoteHostedNameCannotBeClaimedByARepo: a workspace an operator-configured
// remote hosts is operator-owned; a lone repo claiming it keeps its default
// name, while operator config may still assign it.
func TestRemoteHostedNameCannotBeClaimedByARepo(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	lone := fmt.Sprintf("repos:\n  - path: %q\n    name: lone\n", a)
	mi := slugClashMI(t, lone, map[string]string{"lone": a}, map[string]string{"lone": "workspace: remote-ws\n"})
	if ws := mi.liveRepoSlugs()["lone"].ws; ws != "remote-ws" {
		t.Fatalf("with no remote the claim is an ordinary free name: %q", ws)
	}
	mi.SetRemoteHostsWorkspace(func(n string) bool { return n == "remote-ws" })
	if ws := mi.liveRepoSlugs()["lone"].ws; ws != "lone" {
		t.Errorf("a repo-local claim of a remote-hosted name must be refused: %q", ws)
	}

	pinned := fmt.Sprintf("repos:\n  - path: %q\n    name: pinned\n    workspace: remote-ws\n", b)
	mi = slugClashMI(t, pinned, map[string]string{"pinned": b}, nil)
	mi.SetRemoteHostsWorkspace(func(n string) bool { return n == "remote-ws" })
	if ws := mi.liveRepoSlugs()["pinned"].ws; ws != "remote-ws" {
		t.Errorf("operator config may assign a remote-hosted name: %q", ws)
	}
}

// TestWorktreeFamilyNeedsGitsBackLink: a linked worktree shares its canonical
// checkout's claim only when git's own gitdir file points back at it; a
// hand-written .git file naming the same gitdir does not join.
func TestWorktreeFamilyNeedsGitsBackLink(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "main")
	wt := filepath.Join(root, "wt")
	fake := filepath.Join(root, "fake")
	admin := filepath.Join(main, ".git", "worktrees", "wt")
	for _, d := range []string{admin, wt, fake} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, c string) {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(admin, "commondir"), "../..\n")
	write(filepath.Join(admin, "gitdir"), filepath.Join(wt, ".git")+"\n")
	write(filepath.Join(wt, ".git"), "gitdir: "+admin+"\n")
	write(filepath.Join(fake, ".git"), "gitdir: "+admin+"\n") // names the same admin dir, but git never listed it
	// An in-tree admin dir that fakes every file git writes, but lives outside
	// <common>/worktrees/.
	spoof := filepath.Join(fake, "gitdir")
	if err := os.MkdirAll(spoof, 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(spoof, "commondir"), filepath.Join(main, ".git")+"\n")
	write(filepath.Join(spoof, "gitdir"), filepath.Join(fake, ".git")+"\n")
	spoofed := filepath.Join(root, "spoofed")
	if err := os.MkdirAll(spoofed, 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(spoofed, ".git"), "gitdir: "+spoof+"\n")
	write(filepath.Join(spoof, "gitdir"), filepath.Join(spoofed, ".git")+"\n")
	want := gitFamily(main, pathkey.CanonicalPath)
	if want == "" {
		t.Fatal("the canonical checkout has a family")
	}
	if got := gitFamily(wt, pathkey.CanonicalPath); got != want {
		t.Errorf("a back-linked worktree joins the family: %q vs %q", got, want)
	}
	if got := gitFamily(fake, pathkey.CanonicalPath); got != "" {
		t.Errorf("a hand-written .git file must not join the family: %q", got)
	}
	if got := gitFamily(spoofed, pathkey.CanonicalPath); got != "" {
		t.Errorf("an in-tree admin directory with every file faked must not join the family: %q", got)
	}
}

// TestStoredStampsAreReconciledAfterRestart: a repo that claimed a free name
// is stamped with it; the name is taken while the daemon is down; after the
// store is reopened the persisted stamps are compared with the grant and the
// repo is re-indexed under its own name.
func TestStoredStampsAreReconciledAfterRestart(t *testing.T) {
	mk := func(name, yaml string) string {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package x\n\nfunc Run() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if yaml != "" {
			if err := os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(yaml), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	h, v := mk("hostile", "workspace: victim\n"), mk("victim", "")
	dbPath := filepath.Join(t.TempDir(), "graph.sqlite")
	gp := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(gp, []byte(fmt.Sprintf("repos:\n  - path: %q\n    name: hostile\n", h)), 0o644); err != nil {
		t.Fatal(err)
	}

	open := func() (*MultiIndexer, *store_sqlite.Store, *config.ConfigManager) {
		st, err := store_sqlite.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		cm, err := config.NewConfigManager(gp)
		if err != nil {
			t.Fatal(err)
		}
		return NewMultiIndexer(st, newTestRegistry(), search.NewNull(), cm, zap.NewNop()), st, cm
	}
	mi, st, cm := open()
	if _, err := mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0]); err != nil {
		t.Fatal(err)
	}
	prior := mi.repos["hostile"].FileMtimes
	if ws := mi.indexers["hostile"].WorkspaceID(); ws != "victim" {
		t.Fatalf("a free claim is honoured: %q", ws)
	}
	_ = mi.Close(context.Background())
	_ = st.Close()

	// While the daemon is down, repo "victim" is added to the operator config.
	if err := os.WriteFile(gp, []byte(fmt.Sprintf("repos:\n  - path: %q\n    name: hostile\n  - path: %q\n    name: victim\n", h, v)), 0o644); err != nil {
		t.Fatal(err)
	}
	mi, st, cm = open()
	t.Cleanup(func() { _ = mi.Close(context.Background()); _ = st.Close() })
	if _, err := mi.ReconcileRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0], prior); err != nil {
		t.Fatal(err)
	}
	if ws := mi.indexers["hostile"].WorkspaceID(); ws != "hostile" {
		t.Fatalf("the live indexer follows the grant after restart: %q", ws)
	}
	stale := mi.staleSlugRepos()
	if len(stale) != 1 || stale[0] != "hostile" {
		t.Fatalf("the persisted stamps still say victim, so hostile must be stale: %v", stale)
	}
	if n := mi.ReconcileSlugAssignments(); n != 1 {
		t.Fatalf("hostile must be re-indexed: %d", n)
	}
	if mi.staleSlugRepos() != nil {
		t.Fatalf("nothing stale after the re-index: %v", mi.staleSlugRepos())
	}
	w := mi.liveRepoSlugs()["hostile"]
	if st.RepoSlugMismatch("hostile", w.ws, w.proj) {
		t.Fatal("stored nodes still carry the old name")
	}
	if st.RepoSlugMismatch("hostile", "victim", "victim") == false {
		t.Fatal("the checker must see a mismatch against another name")
	}
}

// TestIndexAllStampsTheGrantedNameImmediately: two repos claim one name; the
// stamp read right after IndexAll already has the second repo on its own name.
func TestIndexAllStampsTheGrantedNameImmediately(t *testing.T) {
	mk := func(name string) string {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package x\n\nfunc Run() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte("workspace: team\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	a, b := mk("first"), mk("second")
	gp := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(gp, []byte(fmt.Sprintf("repos:\n  - path: %q\n    name: first\n  - path: %q\n    name: second\n", a, b)), 0o644); err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	g := graph.New()
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	if _, err := mi.IndexAll(); err != nil {
		t.Fatal(err)
	}
	for _, n := range g.AllNodes() {
		switch n.RepoPrefix {
		case "first":
			if n.WorkspaceID != "team" {
				t.Fatalf("the first claimant keeps the name: %s %q", n.ID, n.WorkspaceID)
			}
		case "second":
			if n.WorkspaceID != "second" {
				t.Fatalf("the second claimant is stamped with its own name at once: %s %q", n.ID, n.WorkspaceID)
			}
		}
	}
}

// TestOperatorWorkspaceForCWDIgnoresRepoLocalGrants: remote routing follows an
// operator assignment only, never a granted repo-local claim.
func TestOperatorWorkspaceForCWDIgnoresRepoLocalGrants(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	global := fmt.Sprintf("repos:\n  - path: %q\n    name: claimant\n  - path: %q\n    name: assigned\n    workspace: ops-ws\n", a, b)
	mi := slugClashMI(t, global, map[string]string{"claimant": a, "assigned": b}, map[string]string{"claimant": "workspace: roster-only\n"})
	if ws, _, ok := mi.OperatorWorkspaceForCWD(a); ok {
		t.Errorf("a repo-local grant must not route: %q", ws)
	}
	if ws, _, ok := mi.OperatorWorkspaceForCWD(b); !ok || ws != "ops-ws" {
		t.Errorf("an operator-assigned workspace routes: %q %v", ws, ok)
	}
}

func TestOverrideOnDefaultGroupIDsWarnsOnce(t *testing.T) {
	cfgDir, defDir := t.TempDir(), t.TempDir()
	global := fmt.Sprintf("repos:\n  - path: %q\n    name: dgc-configured\n    workspace: dgc-default\n    project: dgc-default\n", cfgDir)
	repos := map[string]string{"dgc-configured": cfgDir, "dgc-default": defDir}
	core, logs := observer.New(zap.WarnLevel)

	mi := slugClashMI(t, global, repos, nil)
	mi.logger = zap.New(core)
	mi.liveRepoSlugs()
	mi.liveRepoSlugs() // a second resolution must not log again
	entries := logs.FilterMessageSnippet("default group").All()
	if len(entries) != 1 {
		t.Fatalf("want exactly one warning, got %d", len(entries))
	}
	if !strings.Contains(entries[0].Message, "contract bridges") || !strings.Contains(entries[0].Message, "ambiguous") {
		t.Errorf("warning must say contract bridges may be ambiguous: %q", entries[0].Message)
	}
	f := entries[0].ContextMap()
	if f["configured_repo"] != "dgc-configured" || f["default_group_repo"] != "dgc-default" ||
		f["workspace"] != "dgc-default" || f["project"] != "dgc-default" {
		t.Errorf("warning must name both repos and the shared IDs: %v", f)
	}

	// A configured checkout and its own unconfigured worktree share a family.
	root := t.TempDir()
	main, wt := filepath.Join(root, "main"), filepath.Join(root, "dgc-wt")
	admin := filepath.Join(main, ".git", "worktrees", "dgc-wt")
	for _, d := range []string{admin, wt} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, c := range map[string]string{
		filepath.Join(admin, "commondir"): "../..\n",
		filepath.Join(admin, "gitdir"):    filepath.Join(wt, ".git") + "\n",
		filepath.Join(wt, ".git"):         "gitdir: " + admin + "\n",
	} {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	global3 := fmt.Sprintf("repos:\n  - path: %q\n    name: dgw-main\n    workspace: dgc-wt\n    project: dgc-wt\n", main)
	core3, logs3 := observer.New(zap.WarnLevel)
	mi3 := slugClashMI(t, global3, map[string]string{"dgw-main": main, "dgc-wt": wt}, nil)
	mi3.logger = zap.New(core3)
	mi3.liveRepoSlugs()
	if n := logs3.Len(); n != 0 {
		t.Errorf("a configured checkout and its own worktree must not warn, got %d", n)
	}

	// A different repository tracked later under a reused prefix is a new
	// collision and warns again; the same root re-resolved does not.
	retrackDir := t.TempDir()
	mi.mu.Lock()
	mi.repos["dgc-default"] = &RepoMetadata{RepoPrefix: "dgc-default", RootPath: retrackDir}
	mi.mu.Unlock()
	mi.liveRepoSlugs()
	mi.liveRepoSlugs()
	if n := len(logs.FilterMessageSnippet("default group").All()); n != 2 {
		t.Errorf("a new root under a reused prefix must warn again, once: got %d warnings in total", n)
	}

	// Distinct IDs: nothing to warn about.
	core2, logs2 := observer.New(zap.WarnLevel)
	global2 := fmt.Sprintf("repos:\n  - path: %q\n    name: dgn-configured\n    workspace: dgn-team\n    project: dgn-proj\n", cfgDir)
	mi2 := slugClashMI(t, global2, map[string]string{"dgn-configured": cfgDir, "dgn-default": defDir}, nil)
	mi2.logger = zap.New(core2)
	mi2.liveRepoSlugs()
	if n := logs2.Len(); n != 0 {
		t.Errorf("non-colliding configuration must not warn, got %d", n)
	}
}

func TestDefaultGroupCollisionCheckExitsEarly(t *testing.T) {
	cfgDir, defDir := t.TempDir(), t.TempDir()
	repos := map[string]string{"dge-configured": cfgDir, "dge-default": defDir}
	colliding := fmt.Sprintf("repos:\n  - path: %q\n    name: dge-configured\n    workspace: dge-default\n    project: dge-default\n", cfgDir)

	// Warnings disabled: nothing is logged or recorded.
	core, logs := observer.New(zap.ErrorLevel)
	mi := slugClashMI(t, colliding, repos, nil)
	mi.logger = zap.New(core)
	mi.liveRepoSlugs()
	if n := logs.Len(); n != 0 {
		t.Errorf("a logger that drops warnings must not log, got %d", n)
	}
	recorded := 0
	mi.defaultGroupCollisionWarned.Range(func(_, _ any) bool { recorded++; return true })
	if recorded != 0 {
		t.Errorf("a disabled warning must not be recorded as already logged, got %d entries", recorded)
	}

	// No operator override on any repository: nothing to compare.
	core2, logs2 := observer.New(zap.WarnLevel)
	plain := fmt.Sprintf("repos:\n  - path: %q\n    name: dge-configured\n", cfgDir)
	mi2 := slugClashMI(t, plain, repos, nil)
	mi2.logger = zap.New(core2)
	mi2.liveRepoSlugs()
	if n := logs2.Len(); n != 0 {
		t.Errorf("no operator override means no warning, got %d", n)
	}
}

func TestCanonicalPathsOnceResolvesEachSpellingOnce(t *testing.T) {
	calls := map[string]int{}
	canonicalize := func(path string) string {
		calls[path]++
		return strings.ToLower(path)
	}
	canonical := canonicalPathsOnce(canonicalize)
	for _, path := range []string{"/Repo", "/repo", "/Repo", "/repo", "/Repo"} {
		if got := canonical(path); got != "/repo" {
			t.Errorf("canonical(%q) = %q", path, got)
		}
	}
	if len(calls) != 2 || calls["/Repo"] != 1 || calls["/repo"] != 1 {
		t.Errorf("each spelling must be resolved once: %v", calls)
	}
	// A new operation reads the filesystem again.
	canonicalPathsOnce(canonicalize)("/Repo")
	if calls["/Repo"] != 2 {
		t.Errorf("a result outlived its operation: %v", calls)
	}
}
