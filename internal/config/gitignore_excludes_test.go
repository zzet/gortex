package config

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeInfoExclude plants the repository's private exclude file, the mechanism
// `.gitignore` cannot express for a directory the user never meant to commit.
func writeInfoExclude(t *testing.T, gitRoot, content string) string {
	t.Helper()
	dir := filepath.Join(gitRoot, ".git", "info")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "exclude")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

// writeGlobalIgnore plants the user's global ignores at git's default location.
// mkGitRepo points XDG_CONFIG_HOME at an empty directory, so this is the only
// global source in play.
func writeGlobalIgnore(t *testing.T, content string) string {
	t.Helper()
	xdg := os.Getenv("XDG_CONFIG_HOME")
	require.NotEmpty(t, xdg)
	dir := filepath.Join(xdg, "git")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "ignore")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

// setCoreExcludesFile writes core.excludesFile into the repository's config.
func setCoreExcludesFile(t *testing.T, gitRoot, value string) {
	t.Helper()
	dir := filepath.Join(gitRoot, ".git")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	entry := "[core]\n\texcludesFile = " + value + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), []byte(entry), 0o644))
}

// The F1 repro: a scratch tree excluded through `.git/info/exclude` and by
// nothing else. Before this change Gortex walked it in full.
func TestEffectiveExclude_InfoExcludeExcludesDirectory(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	writeInfoExclude(t, root, "/.migration/\n/R/\n")
	writeGitignore(t, root, "*.log\n")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)

	m := excludeMatcher(t, cm, "r")
	assert.True(t, m.MatchRel(".migration/2026/lane/parser.c"),
		"a directory .git/info/exclude names must not be indexed")
	assert.True(t, m.MatchRel("R/scratch.go"),
		"a second .git/info/exclude entry applies the same way")
	assert.False(t, m.MatchRel("deep/nested/.migration/x.go"),
		"the leading slash anchors the exclude at the git root, so only that directory matches")
	assert.False(t, m.MatchRel("internal/config/x.go"), "real source stays indexable")
	assert.True(t, m.MatchRel("build.log"), "the .gitignore layer still applies")
}

// gitignore(5) ranks `.gitignore` above `$GIT_DIR/info/exclude`, so a negation
// in the committed file must win over the repository's private exclude.
func TestEffectiveExclude_GitignoreBeatsInfoExclude(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	writeInfoExclude(t, root, "keep.txt\n")
	writeGitignore(t, root, "!keep.txt\n")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)

	m := excludeMatcher(t, cm, "r")
	assert.False(t, m.MatchRel("keep.txt"),
		"a .gitignore negation must override .git/info/exclude, as in git")
	assert.False(t, m.MatchRel("other.txt"),
		"neither layer names it, so it is indexable")
}

// And `$GIT_DIR/info/exclude` ranks above `core.excludesFile`.
func TestEffectiveExclude_InfoExcludeBeatsCoreExcludesFile(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	writeGlobalIgnore(t, "shared.txt\nother.txt\n")
	writeInfoExclude(t, root, "!shared.txt\n")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)

	m := excludeMatcher(t, cm, "r")
	assert.False(t, m.MatchRel("shared.txt"),
		"the repository's private exclude outranks the user's global one")
	assert.True(t, m.MatchRel("other.txt"),
		"a global-only entry still applies where nothing overrides it")
}

func TestEffectiveExclude_CoreExcludesFileFromRepoConfig(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	custom := filepath.Join(root, "my-ignore")
	require.NoError(t, os.WriteFile(custom, []byte("vendor-cache/\n"), 0o644))
	setCoreExcludesFile(t, root, "my-ignore")
	// A global file that must NOT be read: an explicit core.excludesFile
	// replaces the default location rather than adding to it.
	writeGlobalIgnore(t, "global-only/\n")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)

	m := excludeMatcher(t, cm, "r")
	assert.True(t, m.MatchRel("vendor-cache/x.go"))
	assert.False(t, m.MatchRel("global-only/x.go"),
		"an explicit core.excludesFile replaces the default location")
}

// A relative core.excludesFile is anchored at the git root, which is where
// Gortex's own git invocations run from.
func TestEffectiveExclude_CoreExcludesFileRelativePath(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(root, "ign"), []byte("rel/\n"), 0o644))
	setCoreExcludesFile(t, root, "ign")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)

	assert.True(t, excludeMatcher(t, cm, "r").MatchRel("rel/x.go"))
}

// An explicit core.excludesFile naming a missing file does not fall back to
// the default location — git does not either.
func TestEffectiveExclude_CoreExcludesFileMissingDoesNotFallBack(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	setCoreExcludesFile(t, root, "nope/ignore")
	writeGlobalIgnore(t, "global-only/\n")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)

	m := excludeMatcher(t, cm, "r")
	assert.False(t, m.MatchRel("global-only/x.go"))
}

// include.path is followed, so a config split across files still resolves.
func TestEffectiveExclude_CoreExcludesFileViaInclude(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	// Git resolves include.path against the directory of the config file that
	// names it, so an include from .git/config lands beside it.
	inc := filepath.Join(root, ".git", "inc.cfg")
	require.NoError(t, os.WriteFile(inc, []byte("[core]\n\texcludesFile = inc-ignore\n"), 0o644))
	// core.excludesFile is not resolved relative to the config file, so the
	// ignore file it names lives at the worktree top.
	require.NoError(t, os.WriteFile(filepath.Join(root, "inc-ignore"), []byte("via-include/\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"),
		[]byte("[include]\n\tpath = inc.cfg\n"), 0o644))

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)

	assert.True(t, excludeMatcher(t, cm, "r").MatchRel("via-include/x.go"))
}

func TestEffectiveExclude_GlobalIgnoreDefaultLocation(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	writeGlobalIgnore(t, ".idea/\n")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)

	m := excludeMatcher(t, cm, "r")
	assert.True(t, m.MatchRel(".idea/workspace.xml"))
	assert.False(t, m.MatchRel("cmd/gortex/main.go"))
}

// A tracked root below the git root: the private exclude file's patterns are
// relative to the git root, so they must be re-anchored through the subdirectory
// exactly like an ancestor `.gitignore`.
func TestEffectiveExclude_InfoExcludeBelowGitRootReanchors(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	// An anchored pattern must be able to consume the whole of the subdirectory
	// before it re-anchors; an unanchored one carries over at any depth. A
	// pattern naming a sibling of the tracked root (`/.migration/` when the
	// tracked root is projects/app) describes nothing underneath it and is
	// dropped, exactly as reanchorPattern documents.
	writeInfoExclude(t, root, "/projects/app/obj/\ndeep/\n")
	app := mkDir(t, root, "projects", "app")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", app)

	m := excludeMatcher(t, cm, "r")
	assert.True(t, m.MatchRel("obj/x.o"),
		"an anchored ancestor exclude must survive re-anchoring")
	assert.True(t, m.MatchRel("nested/deep/x.txt"),
		"an unanchored ancestor exclude applies at any depth")
	assert.False(t, m.MatchRel("projects/app/internal/x.go"))
}

// A linked worktree's `.git` is a file naming the real Git directory, and git
// reads the *common* dir's info/exclude — the per-worktree one is never read.
func TestEffectiveExclude_LinkedWorktreeUsesCommonDirInfoExclude(t *testing.T) {
	main := t.TempDir()
	mkGitRepo(t, main)
	writeInfoExclude(t, main, "/from-common/\n")

	gitDir := filepath.Join(main, ".git", "worktrees", "wt")
	require.NoError(t, os.MkdirAll(gitDir, 0o755))
	// config.worktree's presence is what marks a gitdir as a worktree's.
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o644))
	// A per-worktree info/exclude that must NOT be honoured.
	require.NoError(t, os.MkdirAll(filepath.Join(gitDir, "info"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "info", "exclude"), []byte("/from-worktree/\n"), 0o644))

	worktree := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"),
		[]byte("gitdir: "+gitDir+"\n"), 0o644))

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", worktree)

	m := excludeMatcher(t, cm, "r")
	assert.True(t, m.MatchRel("from-common/x.go"),
		"the common dir's info/exclude must apply to a linked worktree")
	assert.False(t, m.MatchRel("from-worktree/x.go"),
		"the per-worktree info/ directory is not consulted")
}

// A linked worktree's `.git` file points at a per-worktree gitdir that has no
// config of its own; git reads the shared config in the common dir.
func TestEffectiveExclude_LinkedWorktreeHonoursCommonConfigCoreExcludesFile(t *testing.T) {
	main := t.TempDir()
	mkGitRepo(t, main)
	ignoreFile := filepath.Join(main, "common-ignore")
	require.NoError(t, os.WriteFile(ignoreFile, []byte("/from-common-config/\n"), 0o644))
	setCoreExcludesFile(t, main, ignoreFile)

	gitDir := filepath.Join(main, ".git", "worktrees", "wt")
	require.NoError(t, os.MkdirAll(gitDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o644))
	worktree := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"),
		[]byte("gitdir: "+gitDir+"\n"), 0o644))

	got, ok := coreExcludesFileSetting(worktree)
	require.True(t, ok, "core.excludesFile from common config must be seen")
	require.Equal(t, ignoreFile, got)

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", worktree)
	require.True(t, excludeMatcher(t, cm, "r").MatchRel("from-common-config/x.go"))
}

// `respect_gitignore: false` opts out of the whole layer, the extra sources
// included: the flag says "do not read git's ignore files", not "read fewer".
func TestEffectiveExclude_RespectGitignoreFalseSkipsExtraSources(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	writeInfoExclude(t, root, "scratch/\n")
	writeGlobalIgnore(t, "global/\n")
	writeGitignore(t, root, "junk/\n")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)
	require.True(t, excludeMatcher(t, cm, "r").MatchRel("scratch/a.txt"))

	writeWorkspace(t, root, "respect_gitignore: false\n")
	cm2 := newTestConfigManager(t)
	cm2.LoadWorkspaceConfig("r", root)

	m := excludeMatcher(t, cm2, "r")
	assert.False(t, m.MatchRel("scratch/a.txt"))
	assert.False(t, m.MatchRel("global/a.txt"))
	assert.False(t, m.MatchRel("junk/a.txt"))
}

// A tracked root outside any repository has no `.git` to resolve an exclude
// file from, so neither source applies.
func TestEffectiveExclude_NoRepositoryNoExtraSources(t *testing.T) {
	outer := t.TempDir()
	app := mkDir(t, outer, "projects", "app")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", app)

	assert.Nil(t, extraExcludeLayers("", false, app))
	assert.Len(t, gitignoreChain(app), 1)
}

// A layer names its file before the file exists, so creating it later is
// picked up on the next call without rediscovering the chain shape.
func TestExcludeCache_InfoExcludeCreatedAfterDiscoveryIsPickedUp(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)
	reads := countingReader(cm)

	require.False(t, excludeMatcher(t, cm, "r").MatchRel("later/x.go"),
		"nothing excludes it before the file exists")
	before := atomic.LoadInt64(reads)

	path := writeInfoExclude(t, root, "later/\n")
	bumpMtime(t, path)

	after := excludeMatcher(t, cm, "r")
	assert.True(t, after.MatchRel("later/x.go"),
		"an info/exclude created after discovery must take effect")
	assert.Greater(t, atomic.LoadInt64(reads), before,
		"the new file must be read once it appears")
}

// Editing the private exclude file invalidates the merged list, the same way
// editing any chain member does.
func TestExcludeCache_InfoExcludeEditInvalidatesCache(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	path := writeInfoExclude(t, root, "old-only/\n")

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)
	countingReader(cm)

	require.True(t, excludeMatcher(t, cm, "r").MatchRel("old-only/a.txt"))

	writeInfoExclude(t, root, "new-only/\n")
	bumpMtime(t, path)

	m := excludeMatcher(t, cm, "r")
	assert.True(t, m.MatchRel("new-only/a.txt"))
	assert.False(t, m.MatchRel("old-only/a.txt"), "stale patterns must be dropped")
}

func TestGitInfoExcludePath(t *testing.T) {
	root := t.TempDir()

	// No `.git` at all.
	assert.Empty(t, gitInfoExcludePath(root))

	// A `.git` directory: the ordinary case.
	mkGitRepo(t, root)
	assert.Equal(t, filepath.Join(root, ".git", "info", "exclude"), gitInfoExcludePath(root))

	// A `.git` file with no readable pointer.
	other := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(other, ".git"), []byte("nonsense\n"), 0o644))
	assert.Empty(t, gitInfoExcludePath(other), "a `.git` file git cannot parse names no exclude file")

	// A `.git` file pointing at a gitdir with a commondir: the common dir wins.
	gitDir := filepath.Join(other, "real", ".git")
	require.NoError(t, os.MkdirAll(gitDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(other, ".git"),
		[]byte("gitdir: "+gitDir+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o644))
	assert.Equal(t, filepath.Join(other, "info", "exclude"), gitInfoExcludePath(other))
}

func TestCoreExcludesFileSetting(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)

	// Unset: the resolver reports nothing and the caller falls back to git's
	// default location.
	_, ok := coreExcludesFileSetting(root)
	assert.False(t, ok)

	setCoreExcludesFile(t, root, "~/dot-ignore")
	got, ok := coreExcludesFileSetting(root)
	require.True(t, ok)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "dot-ignore"), got, "~/ must expand")

	// A later file wins, as git's precedence does.
	setCoreExcludesFile(t, root, "second")
	got, ok = coreExcludesFileSetting(root)
	require.True(t, ok)
	assert.Equal(t, filepath.Join(root, "second"), got)
}

// Git section names are not case-sensitive, and its documentation writes
// `includeIf` in camel case.
func TestCoreExcludesFile_SectionNameCase(t *testing.T) {
	for name, config := range map[string]string{
		"core":      "[Core]\n\texcludesFile = case-ignore\n",
		"include":   "[Include]\n\tpath = extra.cfg\n",
		"includeIf": "[includeIf \"gitdir:/Some/Path/\"]\n\tpath = extra.cfg\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			mkGitRepo(t, root)
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte(config), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "extra.cfg"),
				[]byte("[core]\n\texcludesFile = case-ignore\n"), 0o644))

			got, ok := coreExcludesFileSetting(root)
			require.True(t, ok)
			assert.Equal(t, filepath.Join(root, "case-ignore"), got)
		})
	}
}

// A self-referential include chain must terminate rather than spin.
func TestCoreExcludesFile_IncludeLoopTerminates(t *testing.T) {
	root := t.TempDir()
	mkGitRepo(t, root)
	cfg := filepath.Join(root, ".git", "config")
	require.NoError(t, os.WriteFile(cfg, []byte("[include]\n\tpath = loop.cfg\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "loop.cfg"),
		[]byte("[include]\n\tpath = loop.cfg\n[core]\n\texcludesFile = loop-ignore\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "loop-ignore"), []byte("looped/\n"), 0o644))

	cm := newTestConfigManager(t)
	cm.LoadWorkspaceConfig("r", root)

	assert.True(t, excludeMatcher(t, cm, "r").MatchRel("looped/x.go"))
}
