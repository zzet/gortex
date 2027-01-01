package tsalias

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/gitstate"
)

// generatedGitRepo is a checkout with one committed config and a gitignored
// generated file on disk.
func generatedGitRepo(t *testing.T, committed, ignored map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %s: %s", args, out)
	}
	git("init", "--initial-branch=main")
	write := func(files map[string]string) {
		t.Helper()
		for rel, body := range files {
			abs := filepath.Join(root, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
			require.NoError(t, os.WriteFile(abs, []byte(body), 0o644))
		}
	}
	write(committed)
	git("add", "-A")
	git("commit", "-m", "configs")
	write(ignored)
	return root
}

func TestReadGeneratedInputsReadsOnlyIgnoredGeneratedFiles(t *testing.T) {
	const generated = `{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}`
	root := generatedGitRepo(t,
		map[string]string{
			".gitignore":    ".svelte-kit/\n",
			"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}`,
		},
		map[string]string{".svelte-kit/tsconfig.json": generated})

	committed := memTree{files: map[string]string{
		"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}`,
	}}
	got := ReadGeneratedInputs(root, committed)
	require.Len(t, got.Files, 1)
	require.Equal(t, gitstate.BlobSHA256([]byte(generated)), got.Files[".svelte-kit/tsconfig.json"])
	require.Equal(t, []byte(generated), got.Reads[".svelte-kit/tsconfig.json"])
	require.NotEmpty(t, got.Identity())

	// A supported generated config that is tracked in the Git index is not read
	// from disk, even when the commit being inspected lacks it and .gitignore matches.
	trackedRoot := generatedGitRepo(t,
		map[string]string{
			".gitignore":                ".svelte-kit/\n",
			"tsconfig.json":             `{"extends":"./.svelte-kit/tsconfig.json"}`,
			".svelte-kit/tsconfig.json": generated,
		},
		nil)
	forceAdd := exec.Command("git", "-C", trackedRoot, "add", "-f", ".svelte-kit/tsconfig.json")
	forceAdd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	forceOut, err := forceAdd.CombinedOutput()
	require.NoError(t, err, "git add -f: %s", forceOut)
	require.Empty(t, ReadGeneratedInputs(trackedRoot, committed).Files)

	// Force-adding a generated file to the Git index also blocks reading it.
	cmd := exec.Command("git", "-C", root, "add", "-f", ".svelte-kit/tsconfig.json")
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git add -f: %s", out)
	require.Empty(t, ReadGeneratedInputs(root, committed).Files)

	// A tree that holds every config it names reads nothing.
	held := memTree{files: map[string]string{
		"tsconfig.json":             `{"compilerOptions":{"paths":{"~/*":["src/*"]}}}`,
		".svelte-kit/tsconfig.json": generated,
	}}
	require.Empty(t, ReadGeneratedInputs(root, held).Identity())
}

func TestReadGeneratedInputsRecordsAbsence(t *testing.T) {
	root := generatedGitRepo(t,
		map[string]string{
			".gitignore":    ".svelte-kit/\n",
			"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}`,
		}, nil)
	committed := memTree{files: map[string]string{"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}`}}
	got := ReadGeneratedInputs(root, committed)
	require.Equal(t, map[string]string{".svelte-kit/tsconfig.json": gitstate.ReadAbsent}, got.Files)
	require.Empty(t, got.Reads)
	require.NotEmpty(t, got.Identity())
	require.NotEqual(t, got.Identity(), ReadGeneratedInputs(root, memTree{files: nil}).Identity())
}

func TestGeneratedIdentityChangesWithTheBytes(t *testing.T) {
	first := GeneratedInputs{Files: map[string]string{".svelte-kit/tsconfig.json": "aaa"}}
	same := GeneratedInputs{Files: map[string]string{".svelte-kit/tsconfig.json": "aaa"}}
	changed := GeneratedInputs{Files: map[string]string{".svelte-kit/tsconfig.json": "bbb"}}
	absent := GeneratedInputs{Files: map[string]string{".svelte-kit/tsconfig.json": gitstate.ReadAbsent}}
	none := GeneratedInputs{}
	require.Equal(t, first.Identity(), same.Identity())
	require.NotEqual(t, first.Identity(), changed.Identity())
	require.NotEqual(t, first.Identity(), absent.Identity())
	require.Empty(t, none.Identity(), "a tree that names nothing keeps the caller's identity")
}

func TestGeneratedPathsNamedFollowsReferencesAndNuxtImports(t *testing.T) {
	tree := memTree{files: map[string]string{
		"tsconfig.json":  `{"references":[{"path":"./.nuxt/tsconfig.json"}]}`,
		"nuxt.config.ts": `export default {}`,
	}}
	require.Equal(t, []string{".nuxt/imports.d.ts", ".nuxt/tsconfig.json"}, generatedPathsNamed(tree))
}

func TestOverlayResolvesTheGeneratedAlias(t *testing.T) {
	committed := memTree{files: map[string]string{
		"tsconfig.json":   `{"extends":"./.svelte-kit/tsconfig.json"}`,
		"src/lib/util.ts": "export const util = 1;\n",
	}}
	reads := map[string][]byte{
		".svelte-kit/tsconfig.json": []byte(`{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}`),
	}
	bare, missing := LoadTreeMissing(committed)
	require.Nil(t, bare)
	require.Equal(t, []MissingParent{{Config: "tsconfig.json", Parent: ".svelte-kit/tsconfig.json"}}, missing)

	overlaid, missing := LoadTreeMissing(Overlay(committed, reads))
	require.Empty(t, missing)
	require.Equal(t, "src/lib/util", Resolve(overlaid.FindForFile("src/app.ts"), "$lib/util"))

	var listed []string
	Overlay(committed, reads).Files(func(rel string) { listed = append(listed, rel) })
	require.Contains(t, listed, ".svelte-kit/tsconfig.json")
}

func TestReferencesFollowAGeneratedNuxtConfig(t *testing.T) {
	files := map[string]string{
		"tsconfig.json":       `{"references":[{"path":"./.nuxt/tsconfig.json"}]}`,
		".nuxt/tsconfig.json": `{"compilerOptions":{"paths":{"~/*":["../app/*"]}}}`,
	}
	m := LoadTree(memTree{files: files}).FindForFile("pages/index.ts")
	require.Equal(t, "app/composables/auth", Resolve(m, "~/composables/auth"))
}

func TestReadGeneratedInputsTracksCoreExcludesFileAndIncludedConfig(t *testing.T) {
	const generated = `{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}`
	committed := memTree{files: map[string]string{
		"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}`,
	}}

	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	// Case 1: changing the file already named by core.excludesFile.
	t.Run("core.excludesFile", func(t *testing.T) {
		root := generatedGitRepo(t,
			map[string]string{
				"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}`,
			},
			map[string]string{
				".svelte-kit/tsconfig.json": generated,
			})
		excludes := filepath.Join(t.TempDir(), "excludes")
		require.NoError(t, os.WriteFile(excludes, nil, 0o644))
		cfgCmd := exec.Command("git", "-C", root, "config", "core.excludesFile", filepath.ToSlash(excludes))
		cfgCmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cfgCmd.CombinedOutput()
		require.NoError(t, err, "git config core.excludesFile: %s", out)

		// Warm cache while unignored.
		require.Empty(t, ReadGeneratedInputs(root, committed).Files)

		// Adding a rule to core.excludesFile invalidates the cache.
		require.NoError(t, os.WriteFile(excludes, []byte(".svelte-kit/\n"), 0o644))
		got := ReadGeneratedInputs(root, committed)
		require.Equal(t, gitstate.BlobSHA256([]byte(generated)), got.Files[".svelte-kit/tsconfig.json"])

		// Removing the rule invalidates the cache again.
		require.NoError(t, os.WriteFile(excludes, nil, 0o644))
		require.Empty(t, ReadGeneratedInputs(root, committed).Files)
	})

	// Case 2: editing an included git config to select an excludes file.
	t.Run("included config", func(t *testing.T) {
		root := generatedGitRepo(t,
			map[string]string{
				"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}`,
			},
			map[string]string{
				".svelte-kit/tsconfig.json": generated,
			})
		extDir := t.TempDir()
		included := filepath.Join(extDir, "included.gitconfig")
		excludes := filepath.Join(extDir, "excludes")
		require.NoError(t, os.WriteFile(included, nil, 0o644))
		require.NoError(t, os.WriteFile(excludes, []byte(".svelte-kit/\n"), 0o644))
		cfgCmd := exec.Command("git", "-C", root, "config", "include.path", filepath.ToSlash(included))
		cfgCmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cfgCmd.CombinedOutput()
		require.NoError(t, err, "git config include.path: %s", out)

		// Warm cache while included config selects no excludes file.
		require.Empty(t, ReadGeneratedInputs(root, committed).Files)

		// Editing the included config to set core.excludesFile invalidates the cache.
		require.NoError(t, os.WriteFile(included, []byte("[core]\n\texcludesFile = "+filepath.ToSlash(excludes)+"\n"), 0o644))
		got := ReadGeneratedInputs(root, committed)
		require.Equal(t, gitstate.BlobSHA256([]byte(generated)), got.Files[".svelte-kit/tsconfig.json"])

		// Clearing the newly selected excludes file invalidates the cache too.
		require.NoError(t, os.WriteFile(excludes, nil, 0o644))
		require.Empty(t, ReadGeneratedInputs(root, committed).Files)
	})

	// Case 3: switching branches on the same tree activates includeIf.onbranch.
	t.Run("includeIf.onbranch", func(t *testing.T) {
		root := generatedGitRepo(t,
			map[string]string{
				"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}`,
			},
			map[string]string{
				".svelte-kit/tsconfig.json": generated,
			})
		extDir := t.TempDir()
		branchCfg := filepath.Join(extDir, "branch.gitconfig")
		excludes := filepath.Join(extDir, "excludes")
		require.NoError(t, os.WriteFile(excludes, []byte(".svelte-kit/\n"), 0o644))
		require.NoError(t, os.WriteFile(branchCfg, []byte("[core]\n\texcludesFile = "+filepath.ToSlash(excludes)+"\n"), 0o644))
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "git %s: %s", args, out)
		}
		runGit("config", "includeIf.onbranch:ignored-branch.path", filepath.ToSlash(branchCfg))
		runGit("branch", "ignored-branch")

		// On main, the branch-conditional rule is inactive.
		require.Empty(t, ReadGeneratedInputs(root, committed).Files)

		// Switching to ignored-branch at the same tree activates the rule.
		runGit("switch", "ignored-branch")
		got := ReadGeneratedInputs(root, committed)
		require.Equal(t, gitstate.BlobSHA256([]byte(generated)), got.Files[".svelte-kit/tsconfig.json"])

		// Switching back to main deactivates the rule again.
		runGit("switch", "main")
		require.Empty(t, ReadGeneratedInputs(root, committed).Files)
	})
}
