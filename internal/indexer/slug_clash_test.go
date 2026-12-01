package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/config"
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
	if got["repo-a"] != (slugPair{"shared", "pshared"}) {
		t.Errorf("first configured owner must keep the name: %+v", got["repo-a"])
	}
	if got["repo-b"] != (slugPair{"repo-b", "repo-b"}) {
		t.Errorf("second claimant must fall back to its default name: %+v", got["repo-b"])
	}
	// Same answer however the repos were tracked: only repo-b live, then a joins.
	mi2 := slugClashMI(t, global, map[string]string{"repo-b": b}, map[string]string{"repo-b": yaml})
	if err := os.WriteFile(filepath.Join(a, ".gortex.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	mi2.configMgr.LoadWorkspaceConfig("repo-a", a)
	ws, _ := mi2.resolveRepoSlugs(nil, mi2.configMgr.GetRepoConfig("repo-a"), "repo-a", a)
	wsB, _ := mi2.resolveRepoSlugs(nil, mi2.configMgr.GetRepoConfig("repo-b"), "repo-b", b)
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

// pinRepoYAMLSlugs moves each repo's .gortex.yaml workspace/project into its
// global-config entry. Repositories are co-located by operator config only, so
// fixtures that pair repos through a shared name must pin it there.
func pinRepoYAMLSlugs(gc *config.GlobalConfig) {
	for i := range gc.Repos {
		cfg, err := config.ParseWorkspaceFile(filepath.Join(gc.Repos[i].Path, ".gortex.yaml"))
		if err != nil {
			continue
		}
		if gc.Repos[i].Workspace == "" {
			gc.Repos[i].Workspace = cfg.Workspace
		}
		if gc.Repos[i].Project == "" {
			gc.Repos[i].Project = cfg.Project
		}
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
	pinned := config.PinSharedRepoLocalSlugs(cm.Global(), nil)
	if len(pinned) != 4 {
		t.Fatalf("both repos must be pinned for workspace and project: %v", pinned)
	}
	if again := config.PinSharedRepoLocalSlugs(cm.Global(), nil); len(again) != 0 {
		t.Errorf("migration must be idempotent: %v", again)
	}
	reloaded, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Global().RepoSlugPinningMigrated || len(reloaded.Global().Repos) != 2 || reloaded.Global().Repos[0].Workspace != "team" || reloaded.Global().Repos[1].Project != "pteam" {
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
	ws, proj := mi.resolveRepoSlugs(nil, reloaded.GetRepoConfig("repo-c"), "repo-c", c)
	if ws != "repo-c" || proj != "repo-c" {
		t.Errorf("a repo tracked after the migration must not join: ws=%q proj=%q", ws, proj)
	}
}
