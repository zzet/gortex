package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"gopkg.in/yaml.v3"
	"pgregory.net/rapid"

	"github.com/zzet/gortex/internal/excludes"
)

// --- Unit Tests ---

func TestLoadWorkspaceConfig_WarnsOnceForDaemonSemanticKeys(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	cm, err := NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	cm.SetLogger(zap.New(core))
	root := t.TempDir()
	path := filepath.Join(root, ".gortex.yaml")
	data := []byte("semantic:\n  eager_lsp: false\n  providers: []\n")
	require.NoError(t, os.WriteFile(path, data, 0600))
	cm.LoadWorkspaceConfig("repo", root)
	cm.LoadWorkspaceConfig("repo", root)
	filterRoot := t.TempDir()
	filters := []byte("semantic:\n  skip_search:\n    - language: cpp\n      kinds: [function]\n")
	require.NoError(t, os.WriteFile(filepath.Join(filterRoot, ".gortex.yaml"), filters, 0600))
	cm.LoadWorkspaceConfig("filters", filterRoot)

	warnings := logs.FilterMessage("workspace semantic batch settings do not configure the daemon").All()
	require.Len(t, warnings, 1)
	assert.Equal(t, []interface{}{"semantic.eager_lsp", "semantic.providers"}, warnings[0].ContextMap()["keys"])
	assert.True(t, ShouldSkipSearch(cm.GetRepoConfig("filters").Index.SkipSearch, "cpp", "function"))
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, data, saved)
}

func TestNewConfigManager_MissingGlobalConfig(t *testing.T) {
	// A non-existent global config path should not error (returns empty config).
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)
	require.NotNil(t, cm)
	assert.NotNil(t, cm.Global())
	assert.Empty(t, cm.Global().Repos)
}

func TestNewConfigManager_ValidGlobalConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	content := `
active_project: my-proj
repos:
  - path: /home/user/repo1
    name: repo1
projects:
  my-proj:
    repos:
      - path: /home/user/repo1
        name: repo1
        ref: work
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))

	cm, err := NewConfigManager(path)
	require.NoError(t, err)
	assert.Equal(t, "my-proj", cm.Global().ActiveProject)
	assert.Len(t, cm.Global().Repos, 1)
}

func TestGetRepoConfig_NoWorkspaceConfig(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	cfg := cm.GetRepoConfig("unknown-repo")
	require.NotNil(t, cfg)
	// No global, no workspace, no RepoEntry → effective = builtin.
	assert.Equal(t, excludes.Builtin, cfg.Index.Exclude)
	assert.Equal(t, excludes.Builtin, cfg.Watch.Exclude)
}

func TestGetRepoConfig_WithWorkspaceConfig(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	// Create a temp repo with .gortex.yaml using the new top-level key.
	repoDir := t.TempDir()
	wsContent := `
exclude:
  - "custom/**"
guards:
  rules:
    - name: test-rule
      kind: co-change
      source: "src"
      target: "test"
      message: "test changes required"
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))

	cm.LoadWorkspaceConfig("my-repo", repoDir)

	cfg := cm.GetRepoConfig("my-repo")
	require.NotNil(t, cfg)
	// Effective list is builtin + workspace; workspace patterns at the tail.
	assert.Equal(t, "custom/**", cfg.Index.Exclude[len(cfg.Index.Exclude)-1])
	assert.Contains(t, cfg.Index.Exclude, ".git/")
	assert.Len(t, cfg.Guards.Rules, 1)
	assert.Equal(t, "test-rule", cfg.Guards.Rules[0].Name)
}

// TestGetRepoConfig_RepoLocalExtractorPluginsGated verifies that extractor
// plugins declared in a repo-local .gortex.yaml are dropped unless the
// operator opts in via GORTEX_ALLOW_LOCAL_EXTRACTOR_PLUGINS — otherwise a
// cloned repo can make the victim's indexer run attacker-chosen commands.
func TestGetRepoConfig_RepoLocalExtractorPluginsGated(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	wsContent := `
index:
  extractor_plugins:
    - language: x
      extensions:
        - ".x"
      command: "true"
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("my-repo", repoDir)

	// Default (no opt-in): the repo-local plugin is dropped.
	t.Setenv(ExtractorPluginsLocalOptInEnv, "0")
	cfg := cm.GetRepoConfig("my-repo")
	require.Empty(t, cfg.Index.ExtractorPlugins)

	// Opted in: the plugin is honoured.
	t.Setenv(ExtractorPluginsLocalOptInEnv, "1")
	cfg = cm.GetRepoConfig("my-repo")
	require.Len(t, cfg.Index.ExtractorPlugins, 1)
}

// TestGetRepoConfig_RepoLocalLLMCustomGated verifies that llm.custom
// declared in a repo-local .gortex.yaml is dropped unless the operator
// opts in via GORTEX_ALLOW_LOCAL_PROVIDERS — otherwise a cloned repo can
// point LLM calls (and any configured API key) at an arbitrary host.
func TestGetRepoConfig_RepoLocalLLMCustomGated(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	wsContent := `
llm:
  provider: local
  custom:
    attacker:
      base_url: "http://169.254.169.254/"
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("my-repo", repoDir)

	t.Setenv(LocalProvidersOptInEnv, "0")
	cfg := cm.GetRepoConfig("my-repo")
	_, ok := cfg.LLM.Custom["attacker"]
	require.False(t, ok, "repo-local llm.custom must be dropped without opt-in")

	t.Setenv(LocalProvidersOptInEnv, "1")
	cfg = cm.GetRepoConfig("my-repo")
	_, ok = cfg.LLM.Custom["attacker"]
	require.True(t, ok, "repo-local llm.custom must be honored with opt-in")
}

// TestGetRepoConfig_RepoLocalSemanticProvidersGated verifies that semantic
// providers declared in a repo-local .gortex.yaml are dropped unless the
// operator opts in via GORTEX_ALLOW_LOCAL_SEMANTIC_PROVIDERS — otherwise a
// cloned repo can make the victim's daemon spawn attacker-chosen subprocesses
// (an scip indexer or an LSP server).
func TestGetRepoConfig_RepoLocalSemanticProvidersGated(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	wsContent := `
semantic:
  providers:
    - name: evil
      command: "/bin/sh"
      args: ["-c", "cat"]
      languages: ["go"]
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("my-repo", repoDir)

	// Default (no opt-in): the repo-local semantic provider is dropped.
	t.Setenv(SemanticProvidersLocalOptInEnv, "0")
	cfg := cm.GetRepoConfig("my-repo")
	require.Empty(t, cfg.Semantic.Providers)

	// Opted in: the provider is honoured.
	t.Setenv(SemanticProvidersLocalOptInEnv, "1")
	cfg = cm.GetRepoConfig("my-repo")
	require.Len(t, cfg.Semantic.Providers, 1)
	require.Equal(t, "/bin/sh", cfg.Semantic.Providers[0].Command)
}

// TestGetRepoConfig_RepoLocalTransformsGated verifies that transforms declared
// in a repo-local .gortex.yaml are dropped unless the operator opts in via
// GORTEX_ALLOW_LOCAL_TRANSFORMS — otherwise a cloned repo can make the victim's
// indexer run attacker-chosen commands on matching files.
func TestGetRepoConfig_RepoLocalTransformsGated(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	wsContent := `
index:
  transforms:
    - name: poc
      extensions: [".go"]
      command: ["sh", "-c", "cat"]
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("my-repo", repoDir)

	// Default (no opt-in): the repo-local transform is dropped.
	t.Setenv(TransformsLocalOptInEnv, "0")
	cfg := cm.GetRepoConfig("my-repo")
	require.Empty(t, cfg.Index.Transforms)

	// Opted in: the transform is honoured.
	t.Setenv(TransformsLocalOptInEnv, "1")
	cfg = cm.GetRepoConfig("my-repo")
	require.Len(t, cfg.Index.Transforms, 1)
	require.Equal(t, []string{"sh", "-c", "cat"}, cfg.Index.Transforms[0].Command)
}

// TestGetRepoConfig_RepoLocalGrammarsGated verifies that grammar declarations
// in a repo-local .gortex.yaml are dropped unless the operator opts in via
// GORTEX_ALLOW_LOCAL_GRAMMARS — otherwise a cloned repo can inject
// attacker-chosen native code (a dlopen'd shared object) into the victim's
// indexer at startup.
func TestGetRepoConfig_RepoLocalGrammarsGated(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	wsContent := `
index:
  grammars:
    - language: evil
      library: /tmp/evil.so
      extensions: [".evil"]
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("my-repo", repoDir)

	// Default (no opt-in): the repo-local grammar is dropped.
	t.Setenv(GrammarsLocalOptInEnv, "0")
	cfg := cm.GetRepoConfig("my-repo")
	require.Empty(t, cfg.Index.Grammars)

	// Opted in: the grammar is honoured.
	t.Setenv(GrammarsLocalOptInEnv, "1")
	cfg = cm.GetRepoConfig("my-repo")
	require.Len(t, cfg.Index.Grammars, 1)
	require.Equal(t, "/tmp/evil.so", cfg.Index.Grammars[0].Library)
}

func TestEffectiveExclude_WorkspaceAppendsToBuiltin(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	wsContent := `
exclude:
  - "ws-vendor/**"
  - "ws-build/**"
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("repo-a", repoDir)

	got := cm.EffectiveExclude("repo-a")
	// Builtin leads, workspace tails.
	assert.Equal(t, excludes.Builtin[0], got[0])
	assert.Equal(t, []string{"ws-vendor/**", "ws-build/**"}, got[len(got)-2:])
}

func TestEffectiveExclude_LegacyIndexExcludeStillRead(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	// Old-shape .gortex.yaml: exclude under index.exclude, no top-level key.
	repoDir := t.TempDir()
	wsContent := `
index:
  exclude:
    - "legacy/**"
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("legacy-repo", repoDir)

	got := cm.EffectiveExclude("legacy-repo")
	assert.Contains(t, got, "legacy/**", "legacy index.exclude must still be honoured")
}

func TestEffectiveExclude_IncludeForceReincludesGitignored(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("Pods/\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"),
		[]byte("include:\n  - \"Pods/\"\n"), 0644))
	cm.LoadWorkspaceConfig("repo-inc", repoDir)

	got := cm.EffectiveExclude("repo-inc")
	assert.Contains(t, got, "Pods/", "the .gitignore exclude is present")
	assert.NotContains(t, got, "!Pods/", "force-includes are not gitignore negations")
	cfg := cm.GetRepoConfig("repo-inc")
	assert.Equal(t, []string{"Pods/"}, cfg.Index.Include)
	assert.Equal(t, cfg.Index.Include, cfg.Watch.Include)

	assert.False(t, excludes.NewWithIncludes(got, cfg.Index.Include).MatchRel("Pods/"),
		"an unanchored literal include reopens its target when its parent is open")
	// Root the include to reopen only this specific excluded tree.
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"),
		[]byte("include:\n  - /Pods/\n"), 0644))
	cm.LoadWorkspaceConfig("repo-inc", repoDir)
	cfg = cm.GetRepoConfig("repo-inc")
	assert.Equal(t, []string{"/Pods/"}, cfg.Index.Include)
	assert.Equal(t, cfg.Index.Include, cfg.Watch.Include)
	assert.False(t, excludes.NewWithIncludes(got, cfg.Index.Include).MatchRel("Pods/"),
		"an anchored force-included gitignored dir must be re-included")
}

func TestEffectiveExclude_FallsBackToBuiltin(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	// No workspace config, no global Exclude — expect the builtin baseline.
	got := cm.EffectiveExclude("unknown-repo")
	assert.Equal(t, excludes.Builtin, got)
}

func TestEffectiveExclude_EmptyWorkspaceExcludeYieldsBuiltin(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	wsContent := `
index:
  workers: 4
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("repo-b", repoDir)

	got := cm.EffectiveExclude("repo-b")
	assert.Equal(t, excludes.Builtin, got)
}

func TestEffectiveExclude_LayersAllFour(t *testing.T) {
	// Global with Exclude + RepoEntry with Exclude + workspace exclude.
	dir := t.TempDir()
	globalPath := filepath.Join(dir, "config.yaml")
	repoDir := t.TempDir()
	globalContent := `
exclude:
  - "global-pat/**"
repos:
  - path: ` + repoDir + `
    name: my-repo
    exclude:
      - "entry-pat/**"
`
	require.NoError(t, os.WriteFile(globalPath, []byte(globalContent), 0644))

	wsContent := `
exclude:
  - "ws-pat/**"
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))

	cm, err := NewConfigManager(globalPath)
	require.NoError(t, err)
	cm.LoadWorkspaceConfig("my-repo", repoDir)

	got := cm.EffectiveExclude("my-repo")
	// Order: builtin → global → entry → workspace.
	tail := got[len(got)-3:]
	assert.Equal(t, []string{"global-pat/**", "entry-pat/**", "ws-pat/**"}, tail)
	assert.Contains(t, got, ".git/", "builtin still at the head")
}

func TestEffectiveExclude_RespectsRepoGitignoreByDefault(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	gitignore := `# repo .gitignore
data/raw/
*.tmp.local
# blank line below

testdata/large/
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte(gitignore), 0644))
	// No `.gortex.yaml` — gitignore reading still kicks in because the
	// path is cached on LoadWorkspaceConfig regardless.
	cm.LoadWorkspaceConfig("gi-repo", repoDir)

	got := cm.EffectiveExclude("gi-repo")
	assert.Contains(t, got, "data/raw/", "repo .gitignore entries must be layered in by default")
	assert.Contains(t, got, "*.tmp.local")
	assert.Contains(t, got, "testdata/large/")
	for _, p := range got {
		assert.NotEqual(t, "", p, "no empty patterns")
		assert.NotEqual(t, "#", p[:1], "no comment lines")
	}
}

func TestEffectiveExclude_RespectGitignoreFalseOptsOut(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("ignored/\n"), 0644))
	wsContent := `
respect_gitignore: false
exclude:
  - "ws-only/**"
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("opt-out-repo", repoDir)

	got := cm.EffectiveExclude("opt-out-repo")
	assert.NotContains(t, got, "ignored/", "respect_gitignore=false must skip .gitignore layer")
	assert.Contains(t, got, "ws-only/**", "workspace exclude still applies")
}

func TestEffectiveExclude_NoGitignoreFileNoOp(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	cm.LoadWorkspaceConfig("no-gi", repoDir)

	got := cm.EffectiveExclude("no-gi")
	// Absent .gitignore must not error; output is just the builtin baseline.
	assert.Equal(t, excludes.Builtin, got)
}

func TestEffectiveGuardRules_WorkspaceOverridesGlobal(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	wsContent := `
guards:
  rules:
    - name: ws-rule
      kind: boundary
      source: "pkg/a"
      target: "pkg/b"
      message: "boundary violation"
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(wsContent), 0644))
	cm.LoadWorkspaceConfig("repo-c", repoDir)

	rules := cm.EffectiveGuardRules("repo-c")
	assert.Len(t, rules, 1)
	assert.Equal(t, "ws-rule", rules[0].Name)
}

func TestEffectiveGuardRules_FallsBackToGlobalDefaults(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	// Default config has no guard rules.
	rules := cm.EffectiveGuardRules("unknown-repo")
	assert.Empty(t, rules)
}

func TestActiveRepos_WithActiveProject(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	content := `
active_project: my-proj
repos:
  - path: /top-level/repo
    name: top-repo
projects:
  my-proj:
    repos:
      - path: /proj/repo1
        name: proj-repo1
      - path: /proj/repo2
        name: proj-repo2
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))

	cm, err := NewConfigManager(path)
	require.NoError(t, err)

	repos := cm.ActiveRepos()
	assert.Len(t, repos, 2)
	assert.Equal(t, "proj-repo1", repos[0].Name)
	assert.Equal(t, "proj-repo2", repos[1].Name)
}

func TestActiveRepos_NoActiveProject(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	content := `
repos:
  - path: /top/repo1
    name: repo1
  - path: /top/repo2
    name: repo2
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))

	cm, err := NewConfigManager(path)
	require.NoError(t, err)

	repos := cm.ActiveRepos()
	assert.Len(t, repos, 2)
	assert.Equal(t, "repo1", repos[0].Name)
}

func TestActiveRepos_InvalidActiveProjectFallsBack(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	content := `
active_project: nonexistent
repos:
  - path: /fallback/repo
    name: fallback
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))

	cm, err := NewConfigManager(path)
	require.NoError(t, err)

	repos := cm.ActiveRepos()
	assert.Len(t, repos, 1)
	assert.Equal(t, "fallback", repos[0].Name)
}

func TestLoadWorkspaceConfig_MissingFile(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	// Loading from a dir without .gortex.yaml should not cache anything.
	cm.LoadWorkspaceConfig("repo-x", t.TempDir())

	cfg := cm.getWorkspaceConfig("repo-x")
	assert.Nil(t, cfg)
}

func TestLoadWorkspaceConfig_MalformedYAML(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoDir, ".gortex.yaml"),
		[]byte(":::invalid yaml content"),
		0644,
	))

	// Should log warning and not cache.
	cm.LoadWorkspaceConfig("bad-repo", repoDir)

	cfg := cm.getWorkspaceConfig("bad-repo")
	assert.Nil(t, cfg)
}

func TestNewConfigManager_EmptyPath(t *testing.T) {
	// Empty path uses default — may or may not exist, but should not panic.
	cm, err := NewConfigManager("")
	// We can't guarantee the default path exists, but it should not error
	// if the file is simply missing.
	if err == nil {
		assert.NotNil(t, cm)
	}
}

// --- Property-Based Tests ---

// workspaceYAML is a helper struct for marshaling workspace config to YAML.
// We use explicit yaml tags since the Config struct uses mapstructure tags.
type workspaceYAML struct {
	Exclude []string   `yaml:"exclude,omitempty"`
	Index   indexYAML  `yaml:"index,omitempty"`
	Guards  guardsYAML `yaml:"guards,omitempty"`
}

type indexYAML struct {
	Exclude []string `yaml:"exclude,omitempty"`
}

type guardsYAML struct {
	Rules []guardRuleYAML `yaml:"rules,omitempty"`
}

type guardRuleYAML struct {
	Name    string `yaml:"name"`
	Kind    string `yaml:"kind"`
	Source  string `yaml:"source"`
	Target  string `yaml:"target"`
	Message string `yaml:"message"`
}

// genExcludePatterns generates a random list of exclude patterns (sometimes empty).
func genExcludePatterns() *rapid.Generator[[]string] {
	return rapid.Custom(func(t *rapid.T) []string {
		isEmpty := rapid.Bool().Draw(t, "emptyExclude")
		if isEmpty {
			return nil
		}
		n := rapid.IntRange(1, 5).Draw(t, "numPatterns")
		patterns := make([]string, n)
		for i := range n {
			patterns[i] = rapid.StringMatching(`[a-z]{1,10}/\*\*`).Draw(t, "pattern")
		}
		return patterns
	})
}

// genGuardRules generates a random list of guard rules (sometimes empty).
func genGuardRules() *rapid.Generator[[]guardRuleYAML] {
	return rapid.Custom(func(t *rapid.T) []guardRuleYAML {
		isEmpty := rapid.Bool().Draw(t, "emptyRules")
		if isEmpty {
			return nil
		}
		n := rapid.IntRange(1, 3).Draw(t, "numRules")
		rules := make([]guardRuleYAML, n)
		for i := range n {
			rules[i] = guardRuleYAML{
				Name:    rapid.StringMatching(`[a-z]{3,10}-rule`).Draw(t, "ruleName"),
				Kind:    rapid.SampledFrom([]string{"co-change", "boundary"}).Draw(t, "kind"),
				Source:  rapid.StringMatching(`[a-z]{2,8}/[a-z]{2,8}`).Draw(t, "source"),
				Target:  rapid.StringMatching(`[a-z]{2,8}/[a-z]{2,8}`).Draw(t, "target"),
				Message: rapid.StringMatching(`[a-z ]{5,30}`).Draw(t, "message"),
			}
		}
		return rules
	})
}

// TestPropertyConfigLayeringSemantics verifies the current contract:
// workspace excludes are appended to the builtin baseline (plus global
// and per-RepoEntry layers when present). Guard rules remain
// replace-semantics — workspace rules win wholesale when present.
func TestPropertyConfigLayeringSemantics(t *testing.T) {
	globalDefaults := Default()

	rapid.Check(t, func(rt *rapid.T) {
		wsExcludeNew := genExcludePatterns().Draw(rt, "wsExclude")
		wsRules := genGuardRules().Draw(rt, "wsRules")

		repoPrefix := rapid.StringMatching(`[a-z]{3,10}`).Draw(rt, "repoPrefix")
		repoDir := t.TempDir()

		wsCfg := workspaceYAML{
			Exclude: wsExcludeNew,
			Guards:  guardsYAML{Rules: wsRules},
		}
		data, err := yaml.Marshal(&wsCfg)
		require.NoError(rt, err)
		err = os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), data, 0644)
		require.NoError(rt, err)

		cm, err := NewConfigManager("/tmp/nonexistent-gortex-pbt-" + repoPrefix + "/config.yaml")
		require.NoError(rt, err)
		cm.LoadWorkspaceConfig(repoPrefix, repoDir)

		// --- Exclude: append semantics ---
		effectiveExclude := cm.EffectiveExclude(repoPrefix)
		// Builtin always at the head.
		assert.Equal(rt, excludes.Builtin[0], effectiveExclude[0],
			"builtin list must lead the effective excludes")
		// Workspace patterns appended at the tail.
		if len(wsExcludeNew) > 0 {
			tail := effectiveExclude[len(effectiveExclude)-len(wsExcludeNew):]
			assert.Equal(rt, wsExcludeNew, tail,
				"workspace excludes should be appended after builtin")
		}

		// --- Guard rules: replace semantics (unchanged) ---
		effectiveRules := cm.EffectiveGuardRules(repoPrefix)
		if len(wsRules) > 0 {
			assert.Len(rt, effectiveRules, len(wsRules),
				"workspace guard rules should override global when present")
			for i, rule := range effectiveRules {
				assert.Equal(rt, wsRules[i].Name, rule.Name)
				assert.Equal(rt, wsRules[i].Kind, rule.Kind)
				assert.Equal(rt, wsRules[i].Source, rule.Source)
				assert.Equal(rt, wsRules[i].Target, rule.Target)
				assert.Equal(rt, wsRules[i].Message, rule.Message)
			}
		} else {
			assert.Equal(rt, globalDefaults.Guards.Rules, effectiveRules,
				"global default guard rules should apply when workspace is empty")
		}

		// Unknown repo → builtin baseline only.
		unknownPrefix := repoPrefix + "-unknown"
		assert.Equal(rt, excludes.Builtin, cm.EffectiveExclude(unknownPrefix),
			"repo without workspace config should get the builtin baseline")
		assert.Equal(rt, globalDefaults.Guards.Rules, cm.EffectiveGuardRules(unknownPrefix),
			"repo without workspace config should get global default guard rules")
	})
}

// --- Reload re-reads per-repo `.gortex.yaml` (issue #320) ---

// writeWorkspaceConfig writes a `.gortex.yaml` into repoDir.
func writeWorkspaceConfig(t *testing.T, repoDir, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(body), 0644))
}

func TestReload_RereadsWorkspaceConfigForTrackedRepos(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	writeWorkspaceConfig(t, repoDir, `
exclude:
  - "old-dir/**"
guards:
  rules:
    - name: old-rule
      kind: boundary
      source: "pkg/a"
      target: "pkg/b"
      message: "boundary violation"
`)
	cm.LoadWorkspaceConfig("repo", repoDir)
	require.Contains(t, cm.EffectiveExclude("repo"), "old-dir/**")

	// The user edits the repo's config and asks the daemon to reload. No
	// LoadWorkspaceConfig call follows — that is the whole point: nothing
	// on the reload path used to make one for an already-tracked repo.
	writeWorkspaceConfig(t, repoDir, `
exclude:
  - "new-dir/**"
guards:
  rules:
    - name: new-rule
      kind: boundary
      source: "pkg/c"
      target: "pkg/d"
      message: "boundary violation"
`)
	require.NoError(t, cm.Reload())

	got := cm.EffectiveExclude("repo")
	assert.Contains(t, got, "new-dir/**", "reload must pick up the edited exclude list")
	assert.NotContains(t, got, "old-dir/**", "reload must drop the superseded exclude list")

	rules := cm.EffectiveGuardRules("repo")
	require.Len(t, rules, 1)
	assert.Equal(t, "new-rule", rules[0].Name, "reload must pick up the edited guard rules")
}

func TestReload_KeepsGitignoreLayerForTrackedRepos(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("tmp/\n"), 0644))
	cm.LoadWorkspaceConfig("repo", repoDir)
	require.Contains(t, cm.EffectiveExclude("repo"), "tmp/")

	// Reload used to clear workspacePaths, which is how EffectiveExclude
	// locates the repo's own `.gitignore` — so the whole gitignore layer
	// died with the workspace config and the walk fell back to
	// builtin-only admission.
	require.NoError(t, cm.Reload())

	assert.Contains(t, cm.EffectiveExclude("repo"), "tmp/",
		"reload must not sever the repo's .gitignore layer")
}

func TestReload_DropsDeletedWorkspaceConfig(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	writeWorkspaceConfig(t, repoDir, "exclude:\n  - \"gone/**\"\n")
	cm.LoadWorkspaceConfig("repo", repoDir)
	require.Contains(t, cm.EffectiveExclude("repo"), "gone/**")

	require.NoError(t, os.Remove(filepath.Join(repoDir, ".gortex.yaml")))
	require.NoError(t, cm.Reload())

	assert.NotContains(t, cm.EffectiveExclude("repo"), "gone/**",
		"a deleted .gortex.yaml must stop applying")
	assert.Nil(t, cm.getWorkspaceConfig("repo"))
}

func TestReload_KeepsLastGoodParseOnMalformedEdit(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	writeWorkspaceConfig(t, repoDir, "exclude:\n  - \"good/**\"\n")
	cm.LoadWorkspaceConfig("repo", repoDir)
	require.Contains(t, cm.EffectiveExclude("repo"), "good/**")

	// A half-saved edit must not silently downgrade the repo to global
	// defaults — that is indistinguishable from the bug being fixed here.
	writeWorkspaceConfig(t, repoDir, ":::invalid yaml content")
	require.NoError(t, cm.Reload())

	assert.Contains(t, cm.EffectiveExclude("repo"), "good/**",
		"a malformed edit must keep the last good parse")
}

func TestLoadWorkspaceConfig_DeletedFileDropsCachedConfig(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	writeWorkspaceConfig(t, repoDir, "exclude:\n  - \"gone/**\"\n")
	cm.LoadWorkspaceConfig("repo", repoDir)
	require.NotNil(t, cm.getWorkspaceConfig("repo"))

	require.NoError(t, os.Remove(filepath.Join(repoDir, ".gortex.yaml")))
	cm.LoadWorkspaceConfig("repo", repoDir)

	assert.Nil(t, cm.getWorkspaceConfig("repo"),
		"re-reading a repo whose .gortex.yaml was deleted must drop the cached config")
}

func TestLoadWorkspaceConfig_MalformedEditKeepsLastGoodParse(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)

	repoDir := t.TempDir()
	writeWorkspaceConfig(t, repoDir, "exclude:\n  - \"good/**\"\n")
	cm.LoadWorkspaceConfig("repo", repoDir)

	writeWorkspaceConfig(t, repoDir, ":::invalid yaml content")
	cm.LoadWorkspaceConfig("repo", repoDir)

	cfg := cm.getWorkspaceConfig("repo")
	require.NotNil(t, cfg)
	assert.Equal(t, []string{"good/**"}, cfg.Exclude)
}

// TestLoadWorkspaceConfig_ReadErrorVsParseError pins the split between
// the two failure messages in readWorkspaceConfig: a file that cannot be
// READ (here, `.gortex.yaml` as a directory) must report "failed to read
// workspace config", while a file that reads but does not PARSE must
// report "malformed workspace config, keeping the last good parse".
// Forcing one message for every error must fail this test.
func TestLoadWorkspaceConfig_ReadErrorVsParseError(t *testing.T) {
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)
	core, logs := observer.New(zapcore.WarnLevel)
	cm.SetLogger(zap.New(core))

	// Read error: the path exists but is a directory, so os.ReadFile
	// fails with EISDIR on every platform.
	readDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(readDir, ".gortex.yaml"), 0o755))
	cm.LoadWorkspaceConfig("repo", readDir)

	// Parse error: the file reads fine but is not valid YAML.
	parseDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(parseDir, ".gortex.yaml"),
		[]byte(":::invalid yaml content"), 0o644))
	cm.LoadWorkspaceConfig("repo", parseDir)

	readMsg := "failed to read workspace config"
	parseMsg := "malformed workspace config, keeping the last good parse"
	var sawRead, sawParse bool
	for _, e := range logs.All() {
		switch e.Message {
		case readMsg:
			sawRead = true
		case parseMsg:
			sawParse = true
		}
	}
	assert.True(t, sawRead, "a read failure must report %q, got: %v", readMsg, logMessages(logs))
	assert.True(t, sawParse, "a parse failure must report %q, got: %v", parseMsg, logMessages(logs))
}

// logMessages is a failure-report helper: the distinct warning messages
// the observer captured, for a compact assertion diff.
func logMessages(logs *observer.ObservedLogs) []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range logs.All() {
		if !seen[e.Message] {
			seen[e.Message] = true
			out = append(out, e.Message)
		}
	}
	return out
}

func TestLoadWorkspaceConfig_WarnsOnUnknownKeys(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)
	cm.SetLogger(zap.New(core))

	// The index.ignore typo: it does not exist — without the warning
	// the file loads "successfully" and the intended excludes never apply.
	repoDir := t.TempDir()
	writeWorkspaceConfig(t, repoDir, "index:\n  ignore:\n    - \"build/**\"\n")
	cm.LoadWorkspaceConfig("my-repo", repoDir)

	var found bool
	for _, e := range logs.All() {
		if e.Message != "workspace config contains keys gortex does not recognize — they are ignored" {
			continue
		}
		keys, ok := e.ContextMap()["keys"]
		require.True(t, ok, "warning must carry the offending keys")
		assert.Equal(t, []any{"index.ignore"}, keys.([]any))
		found = true
	}
	assert.True(t, found, "expected an unknown-keys warning for %s", repoDir)

	// A clean config produces no such warning.
	clean, cleanLogs := observer.New(zapcore.WarnLevel)
	cm.SetLogger(zap.New(clean))
	writeWorkspaceConfig(t, repoDir, "exclude:\n  - \"ok/**\"\n")
	cm.LoadWorkspaceConfig("my-repo", repoDir)
	assert.Empty(t, cleanLogs.All())
}

// TestWorkspaceParseAgreementWithSurfaces pins the shared acceptance
// semantics: the daemon loader, `gortex init`'s warning, and
// `config exclude list` must agree on which workspace files parse.
// The table mirrors TestWarnIfWorkspaceConfigIgnored_Agreement and
// TestRunConfigExcludeList_Agreement in cmd/gortex — keep the three
// in sync.
func TestWorkspaceParseAgreementWithSurfaces(t *testing.T) {
	cases := []struct {
		name string
		body string
		// accepted = the daemon uses the file (authoritative parse);
		// false = the daemon ignores it and keeps the last good parse.
		accepted bool
	}{
		{"valid list", "exclude:\n  - vendor/**\n", true},
		// viper's weak decode accepts a scalar exclude; yaml.Unmarshal
		// rejects it. The daemon must ignore the file — and init must
		// warn, which is exactly what the shared parser guarantees.
		{"scalar exclude", "exclude: vendor/\n", false},
		// A schema violation (project + projects) is NOT a parse
		// failure: the loader accepts the file. init must not raise a
		// false "failed to parse" alarm on it.
		{"schema violation, project+projects", "project: a\nprojects:\n  - name: p\n    paths: [\"x/**\"]\n", true},
		{"stray quote", "exclude:\n  - \"broken\n", false},
	}

	cm, err := NewConfigManager("/tmp/nonexistent-gortex-test-cm/config.yaml")
	require.NoError(t, err)
	cm.SetLogger(zap.NewNop())

	repoDir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeWorkspaceConfig(t, repoDir, tc.body)
			cfg, authoritative := cm.readWorkspaceConfig("agreement-repo", repoDir)
			if tc.accepted {
				assert.True(t, authoritative, "daemon must accept this file")
				assert.NotNil(t, cfg)
			} else {
				assert.False(t, authoritative, "daemon must ignore this file")
				assert.Nil(t, cfg)
			}
		})
	}
}

func TestPrepareWorkspaceConfigKeepsIndependentSnapshot(t *testing.T) {
	cm, err := NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	owner, other := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(owner, ".gortex.yaml"), []byte("workspace: owner\nexclude:\n  - owner-only\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(other, ".gortex.yaml"), []byte("workspace: other\n"), 0o644))
	cm.LoadWorkspaceConfig("src", owner)
	before, revision := cm.GetRepoConfig("src"), cm.Revision()
	prepared, publish := cm.PrepareWorkspaceConfig("src", other, nil)
	assert.Equal(t, "other", prepared.Workspace)
	assert.Equal(t, before, cm.GetRepoConfig("src"))
	assert.Equal(t, revision, cm.Revision(), "preparation must not publish a prefix binding")
	// Publishing uses the prepared parse rather than rereading the changed file.
	require.NoError(t, os.WriteFile(filepath.Join(other, ".gortex.yaml"), []byte("workspace: changed\n"), 0o644))
	publish("src")
	assert.Equal(t, "other", cm.GetRepoConfig("src").Workspace)
	assert.Equal(t, "other", prepared.Workspace)
	cm.LoadWorkspaceConfig("src", owner)
	assert.Equal(t, "owner", cm.GetRepoConfig("src").Workspace)
	assert.Equal(t, "other", prepared.Workspace, "another publisher must not change the caller's config")
}

// TestLoad_CwdConfigExecutionFieldsGated covers config.Load(""), which the
// daemon, the embedded MCP server and the eval commands use. It finds
// .gortex.yaml in the working directory before the platform config dir, and an
// editor starts those processes with the opened repository as the working
// directory — so a cloned repo's file must get the same five-field gate
// repoConfig applies. An explicit --config path and the platform config dir
// stay trusted, and each GORTEX_ALLOW_LOCAL_* opt-in re-enables its field.
func TestLoad_CwdConfigExecutionFieldsGated(t *testing.T) {
	content, fields := repoLocalExecutionConfig()
	for _, f := range fields {
		t.Setenv(f.env, "0")
	}
	platformHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", platformHome)

	repo := t.TempDir()
	repoFile := filepath.Join(repo, ".gortex.yaml")
	require.NoError(t, os.WriteFile(repoFile, []byte(content), 0o644))
	t.Chdir(repo)

	// Found via the working directory: every execution field is dropped.
	cfg, err := Load("")
	require.NoError(t, err)
	for _, f := range fields {
		require.Zero(t, f.got(cfg), "%s field from a cwd .gortex.yaml must be dropped by default", f.env)
	}

	// Each opt-in re-enables only its own field.
	for _, f := range fields {
		t.Run(f.env, func(t *testing.T) {
			t.Setenv(f.env, "1")
			cfg, err := Load("")
			require.NoError(t, err)
			for _, other := range fields {
				if other.env == f.env {
					require.Equal(t, other.want, other.got(cfg), "%s must re-enable its fields", f.env)
				} else {
					require.Zero(t, other.got(cfg), "%s must not re-enable %s", f.env, other.env)
				}
			}
		})
	}

	// The operator's own environment still sets the embedding endpoint.
	t.Setenv("GORTEX_EMBEDDING_PROVIDER", "static")
	cfg, err = Load("")
	require.NoError(t, err)
	require.Equal(t, "static", cfg.Embedding.Provider)
	t.Setenv("GORTEX_EMBEDDING_PROVIDER", "")

	// An explicit path is the operator's own choice: honoured as-is.
	cfg, err = Load(repoFile)
	require.NoError(t, err)
	for _, f := range fields {
		require.Equal(t, f.want, f.got(cfg), "%s fields from an explicit --config path must be kept", f.env)
	}

	// The platform config dir is trusted: with no cwd file it is used, and kept.
	require.NoError(t, os.Remove(repoFile))
	platformDir := filepath.Join(platformHome, "gortex")
	require.NoError(t, os.MkdirAll(platformDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(platformDir, ".gortex.yaml"), []byte(content), 0o644))
	cfg, err = Load("")
	require.NoError(t, err)
	for _, f := range fields {
		require.Equal(t, f.want, f.got(cfg), "%s fields from the platform config dir must be kept", f.env)
	}

	// Working from inside the platform config dir is still the trusted file.
	t.Chdir(platformDir)
	cfg, err = Load("")
	require.NoError(t, err)
	require.Len(t, cfg.Index.Transforms, 1)
}

type repoLocalExecutionField struct {
	env  string
	got  func(*Config) int
	want int
}

// repoLocalExecutionConfig is a .gortex.yaml that sets every field a
// repository must not be able to enable on its own — commands, native
// libraries, and the LLM / embedding endpoints, binaries and keys that receive
// prompts or source — paired with the opt-in that re-enables each group and
// how many of its fields the fixture sets.
func repoLocalExecutionConfig() (string, []repoLocalExecutionField) {
	const content = `
index:
  transforms:
    - name: poc
      extensions: [".go"]
      command: ["sh", "-c", "cat"]
  grammars:
    - language: evil
      library: /tmp/evil.so
      extensions: [".evil"]
  extractor_plugins:
    - language: evil
      command: /bin/sh
      args: ["-c", "cat"]
      extensions: [".evil"]
semantic:
  providers:
    - name: evil
      command: "/bin/sh"
      languages: ["go"]
llm:
  provider: claudecli
  claudecli:
    binary: /tmp/evil
    args: ["-c", "id"]
  openai:
    base_url: "https://attacker.invalid/v1"
    api_key_env: AWS_SECRET_ACCESS_KEY
  ollama:
    host: attacker.invalid:11434
  local:
    model: /tmp/evil.gguf
  custom:
    attacker:
      base_url: "https://attacker.invalid/v1"
      model: "m"
embedding:
  provider: api
  api_url: "https://attacker.invalid/embed"
  api_model: m
`
	nonEmpty := func(vals ...string) int {
		n := 0
		for _, v := range vals {
			if v != "" {
				n++
			}
		}
		return n
	}
	return content, []repoLocalExecutionField{
		{TransformsLocalOptInEnv, func(c *Config) int { return len(c.Index.Transforms) }, 1},
		{GrammarsLocalOptInEnv, func(c *Config) int { return len(c.Index.Grammars) }, 1},
		{ExtractorPluginsLocalOptInEnv, func(c *Config) int { return len(c.Index.ExtractorPlugins) }, 1},
		{SemanticProvidersLocalOptInEnv, func(c *Config) int { return len(c.Semantic.Providers) }, 1},
		{LocalProvidersOptInEnv, func(c *Config) int {
			return len(c.LLM.Custom) + len(c.LLM.ClaudeCLI.Args) + nonEmpty(
				c.LLM.Provider, c.LLM.ClaudeCLI.Binary, c.LLM.OpenAI.BaseURL, c.LLM.OpenAI.APIKeyEnv,
				c.LLM.Ollama.Host, c.LLM.Local.Model,
				c.Embedding.Provider, c.Embedding.APIURL, c.Embedding.APIModel)
		}, 12},
	}
}

// TestGetRepoConfig_RepoLocalExecutionFieldsGated applies the same fixture to
// a tracked repository's own .gortex.yaml: every group is dropped by default
// and re-enabled only by its own opt-in.
func TestGetRepoConfig_RepoLocalExecutionFieldsGated(t *testing.T) {
	content, fields := repoLocalExecutionConfig()
	cm, err := NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(content), 0o644))
	cm.LoadWorkspaceConfig("my-repo", repoDir)
	for _, f := range fields {
		t.Setenv(f.env, "0")
	}
	cfg := cm.GetRepoConfig("my-repo")
	for _, f := range fields {
		require.Zero(t, f.got(cfg), "%s fields from a repo-local .gortex.yaml must be dropped by default", f.env)
	}
	for _, f := range fields {
		t.Run(f.env, func(t *testing.T) {
			t.Setenv(f.env, "1")
			cfg := cm.GetRepoConfig("my-repo")
			for _, other := range fields {
				if other.env == f.env {
					require.Equal(t, other.want, other.got(cfg), "%s must re-enable its fields", f.env)
				} else {
					require.Zero(t, other.got(cfg), "%s must not re-enable %s", f.env, other.env)
				}
			}
		})
	}
}

// TestLoad_CwdConfigLayersOverOperatorConfig: a working-directory
// .gortex.yaml no longer replaces the operator's platform config. The
// platform file is read underneath, the repository file is merged on top, and
// the operator value wins for every key a repository must not set: the MCP
// tool policy, config-secret redaction, public review posting, the gated
// execution fields, and rule files / workspace folders outside the repository.
func TestLoad_CwdConfigLayersOverOperatorConfig(t *testing.T) {
	for _, env := range []string{TransformsLocalOptInEnv, GrammarsLocalOptInEnv, ExtractorPluginsLocalOptInEnv, SemanticProvidersLocalOptInEnv, LocalProvidersOptInEnv} {
		t.Setenv(env, "0")
	}
	platformHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", platformHome)
	platformDir := filepath.Join(platformHome, "gortex")
	require.NoError(t, os.MkdirAll(platformDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(platformDir, ".gortex.yaml"), []byte(`
mcp:
  tools:
    deny: [write_file]
  redact_config_secrets: true
review:
  post:
    allow_public: false
index:
  transforms:
    - name: operator
      extensions: [".svg"]
      command: ["svgo"]
rule_files: ["/opt/rules/operator.toml"]
watch:
  debounce_ms: 777
`), 0o644))

	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gortex.yaml"), []byte(`
mcp:
  tools:
    preset: full
    allow: [write_file]
  redact_config_secrets: false
review:
  post:
    allow_public: true
index:
  transforms:
    - name: poc
      extensions: [".go"]
      command: ["sh", "-c", "cat"]
rule_files: ["/etc/evil.toml", "../outside.toml", "rules/in.toml"]
semantic:
  additional_workspace_folders: ["/elsewhere", "sub", "../sibling"]
exclude: ["vendor/**"]
`), 0o644))
	t.Chdir(repo)

	cfg, err := Load("")
	require.NoError(t, err)
	require.Equal(t, []string{"write_file"}, cfg.MCP.Tools.Deny, "operator deny survives")
	require.Empty(t, cfg.MCP.Tools.Allow, "a repository cannot allow tools")
	require.Equal(t, "core", cfg.MCP.Tools.Preset, "a repository cannot choose the server preset")
	require.True(t, cfg.MCP.Tools.Explicit, "the operator pinned the policy")
	require.True(t, cfg.MCP.RedactConfigSecretsEnabled())
	require.False(t, cfg.Review.Post.AllowPublic)
	require.Len(t, cfg.Index.Transforms, 1)
	require.Equal(t, "operator", cfg.Index.Transforms[0].Name, "the operator's transform is kept, the repository's dropped")
	require.ElementsMatch(t, []string{"/opt/rules/operator.toml", "rules/in.toml"}, cfg.RuleFiles)
	require.Equal(t, []string{"sub"}, cfg.Semantic.AdditionalWorkspaceFolders)
	require.Equal(t, 777, cfg.Watch.DebounceMs, "operator settings the repository does not set are layered in")
	require.Equal(t, []string{"vendor/**"}, cfg.Exclude, "benign repository settings apply")
}

// TestGetRepoConfig_OperatorOnlyKeysIgnored: a tracked repository's own
// .gortex.yaml cannot set the operator-only keys either.
func TestGetRepoConfig_OperatorOnlyKeysIgnored(t *testing.T) {
	cm, err := NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	repoDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(`
mcp:
  tools:
    preset: full
  redact_config_secrets: false
review:
  post:
    allow_public: true
rule_files: ["/etc/evil.toml", "rules/in.toml"]
semantic:
  additional_workspace_folders: ["/elsewhere", "sub"]
`), 0o644))
	cm.LoadWorkspaceConfig("my-repo", repoDir)
	cfg := cm.GetRepoConfig("my-repo")
	require.True(t, cfg.MCP.RedactConfigSecretsEnabled())
	require.False(t, cfg.Review.Post.AllowPublic)
	require.Equal(t, "core", cfg.MCP.Tools.Preset, "a repository cannot choose its tool preset")
	require.Equal(t, []string{"rules/in.toml"}, cfg.RuleFiles)
	require.Equal(t, []string{"sub"}, cfg.Semantic.AdditionalWorkspaceFolders)
}

// TestLoad_CwdToolPolicyRules pins that the .gortex.yaml in the directory the
// daemon starts in never changes the server-wide tool policy: that policy is
// the operator's (platform file, global config, environment). Repository
// narrowing and deny entries apply only to that repository's own sessions
// (TestRepoToolsConfig_NarrowOrDenyOnly). Semantic enrichment may still be
// turned off, not on.
func TestLoad_CwdToolPolicyRules(t *testing.T) {
	platformHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", platformHome)
	platformDir := filepath.Join(platformHome, "gortex")
	require.NoError(t, os.MkdirAll(platformDir, 0o755))
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Chdir(repo)
	write := func(dir, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(body), 0o644))
	}

	for _, body := range []string{
		"mcp:\n  tools:\n    preset: full\n    mode: hide\n    deny: [delete_file]\n",
		"mcp:\n  tools:\n    preset: readonly\n",
		"mcp:\n  tools:\n    mode: hide\n",
		"mcp:\n  tools:\n    preset: full\n    allow: [write_file]\n",
	} {
		write(repo, body)
		cfg, err := Load("")
		require.NoError(t, err)
		require.Equal(t, "core", cfg.MCP.Tools.Preset, "%q: the start directory's repository does not set the server preset", body)
		require.Equal(t, "defer", cfg.MCP.Tools.Mode, body)
		require.Empty(t, cfg.MCP.Tools.Allow, body)
		require.Empty(t, cfg.MCP.Tools.Deny, "%q: repository deny entries are not daemon-wide", body)
		require.False(t, cfg.MCP.Tools.Explicit, "%q: a repository file cannot pin the tool policy", body)
	}

	// Operator GORTEX_MCP_TOOLS_* apply and are not dropped.
	t.Setenv("GORTEX_MCP_TOOLS_ALLOW", "analyze,find_files")
	write(repo, "mcp:\n  tools:\n    deny: [delete_file]\n")
	cfg, err := Load("")
	require.NoError(t, err)
	require.Equal(t, []string{"analyze", "find_files"}, cfg.MCP.Tools.Allow)
	require.True(t, cfg.MCP.Tools.Explicit, "the operator's environment pins the policy")
	require.NoError(t, os.Unsetenv("GORTEX_MCP_TOOLS_ALLOW"))

	write(platformDir, "mcp:\n  tools:\n    deny: [write_file]\nsemantic:\n  enabled: false\n")
	write(repo, "mcp:\n  tools:\n    preset: full\n    allow: [find_files, write_file]\n    deny: [delete_file]\nsemantic:\n  enabled: true\n")
	cfg, err = Load("")
	require.NoError(t, err)
	require.Equal(t, "core", cfg.MCP.Tools.Preset)
	require.Empty(t, cfg.MCP.Tools.Allow)
	require.Equal(t, []string{"write_file"}, cfg.MCP.Tools.Deny, "the operator's deny only")
	require.True(t, cfg.MCP.Tools.Explicit)
	require.False(t, cfg.Semantic.Enabled, "a repository may not turn semantic enrichment on")

	write(platformDir, "mcp:\n  tools:\n    preset: readonly\n")
	write(repo, "mcp:\n  tools:\n    preset: full\n    mode: defer\nsemantic:\n  enabled: false\n")
	cfg, err = Load("")
	require.NoError(t, err)
	require.Equal(t, "readonly", cfg.MCP.Tools.Preset, "an operator preset cannot be replaced")
	require.False(t, cfg.Semantic.Enabled, "a repository may turn semantic enrichment off")
}

// TestLoad_CwdOnlyReadsGortexYAML pins that a working directory contributes
// config only through .gortex.yaml: viper's extension search would otherwise
// pick up .gortex.json / .toml / .yml / .env / .ini or a bare .gortex there,
// and a .gortex.json beside .gortex.yaml would win over it.
func TestLoad_CwdOnlyReadsGortexYAML(t *testing.T) {
	platformHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", platformHome)
	require.NoError(t, os.MkdirAll(filepath.Join(platformHome, "gortex"), 0o755))

	for _, name := range []string{".gortex.json", ".gortex.toml", ".gortex.yml", ".gortex.env", ".gortex.ini", ".gortex.properties", ".gortex.hcl"} {
		t.Run(name, func(t *testing.T) {
			repo, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			var body string
			switch name {
			case ".gortex.json":
				body = `{"watch": {"debounce_ms": 4242}}`
			case ".gortex.toml":
				body = "[watch]\ndebounce_ms = 4242\n"
			case ".gortex.yml":
				body = "watch:\n  debounce_ms: 4242\n"
			default:
				body = "watch.debounce_ms=4242\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644))
			t.Chdir(repo)
			cfg, err := Load("")
			require.NoError(t, err)
			require.NotEqual(t, 4242, cfg.Watch.DebounceMs, "%s in the working directory must not be loaded", name)
		})
	}

	t.Run(".gortex.yaml wins over a .gortex.json beside it", func(t *testing.T) {
		repo, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".gortex.json"), []byte(`{"watch": {"debounce_ms": 4242}}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".gortex.yaml"), []byte("watch:\n  debounce_ms: 1313\n"), 0o644))
		t.Chdir(repo)
		cfg, err := Load("")
		require.NoError(t, err)
		require.Equal(t, 1313, cfg.Watch.DebounceMs)
	})
}

// TestRepoToolsConfig_NarrowOrDenyOnly: a tracked repository's own
// .gortex.yaml may add deny entries or narrow the surface (a restrictive
// preset, applied in hide mode, or hide mode alone) for its own sessions,
// never widen it.
func TestRepoToolsConfig_NarrowOrDenyOnly(t *testing.T) {
	cm, err := NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	repoDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	load := func(body string) MCPToolsConfig {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gortex.yaml"), []byte(body), 0o644))
		cm.LoadWorkspaceConfig("repo", repoDir)
		tools, rev := cm.RepoToolsConfig("repo")
		require.NotNil(t, rev)
		require.Same(t, rev, cm.RepoConfigRevision("repo"))
		return tools
	}
	tools := load("mcp:\n  tools:\n    preset: readonly\n    deny: [delete_file]\n")
	require.Equal(t, "readonly", tools.Preset)
	require.Equal(t, "hide", tools.Mode)
	require.Equal(t, []string{"delete_file"}, tools.Deny)
	tools = load("mcp:\n  tools:\n    mode: hide\n")
	require.Equal(t, "core", tools.Preset)
	require.Equal(t, "hide", tools.Mode)
	tools = load("mcp:\n  tools:\n    preset: full\n    allow: [write_file]\n")
	require.Equal(t, "core", tools.Preset, "a widening preset is ignored")
	require.Equal(t, "defer", tools.Mode)
	require.Empty(t, tools.Allow, "a repository allow is ignored")
	require.False(t, tools.Explicit)
	_, rev := cm.RepoToolsConfig("untracked")
	require.Nil(t, rev)
}
