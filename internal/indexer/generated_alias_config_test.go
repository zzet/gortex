//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser/tsalias"
)

// gitTreeOf opens the committed tree a checkout names.
func gitTreeOf(t *testing.T, dir, tree string) source.ContentSource {
	t.Helper()
	src, err := source.NewGitTreeSource(context.Background(), dir, tree)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })
	return src
}

// headTree is the checkout's current committed tree.
func headTree(t *testing.T, dir string) string {
	t.Helper()
	return builderGit(t, dir, "rev-parse", "HEAD^{tree}")
}

// TestCommittedAliasAgreesWithTheLiveIndex is the SvelteKit case: a base
// parsed from git and the live index of the same checkout resolve $lib the
// same way, and a commit layer that re-derives the importing file keeps the
// edge.
func TestCommittedAliasAgreesWithTheLiveIndex(t *testing.T) {
	const (
		generated = ".svelte-kit/tsconfig.json"
		alias     = `{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}` + "\n"
		config    = `{"extends":"./.svelte-kit/tsconfig.json"}` + "\n"
	)
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	first := map[string]string{
		".gitignore":      ".svelte-kit/\n",
		"tsconfig.json":   config,
		"src/lib/util.ts": "export function Render() { return 1; }\n",
		"src/app.ts":      "import { Render } from '$lib/util';\nexport const view = Render();\n",
	}
	builderWriteTree(t, dir, first)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "base")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".svelte-kit"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, generated), []byte(alias), 0o644))
	treeA := headTree(t, dir)

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)
	live := importTarget(t, store.AtGeneration(0), builderRepoPrefix+"/src/app.ts", "src/lib/util")

	parsed := resolutionInputsForTree(sourceManifestTree{rootPath: dir, src: gitTreeOf(t, dir, treeA)})
	require.NotNil(t, parsed.generated)
	require.Empty(t, parsed.missingParents, "the generated config was found, so nothing is missing")
	require.Equal(t, "src/lib/util", resolveTSPathAlias(parsed.aliases, "", "src/app.ts", "$lib/util"),
		"a base parsed from git resolves the alias the live index resolves")
	require.NotEmpty(t, parsed.generated.Identity())
	require.Equal(t, live, builderRepoPrefix+"/"+resolveTSPathAlias(parsed.aliases, "", "src/app.ts", "$lib/util")+".ts")

	second := map[string]string{
		".gitignore":      ".svelte-kit/\n",
		"tsconfig.json":   config,
		"src/lib/util.ts": "export function Render() { return 2; }\n",
		"src/app.ts":      "import { Render } from '$lib/util';\nexport const view = Render() + 1;\n",
	}
	builderWriteTree(t, dir, second)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".svelte-kit"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, generated), []byte(alias), 0o644))
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "edit the caller")
	treeB := headTree(t, dir)

	generationID, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture",
			LayerID: "layer-" + treeB, CheckoutID: "checkout-fixture"},
		Base: store, RepoDir: dir, BaseTreeOID: treeA, TargetTreeOID: treeB,
		RootPath: dir, RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	require.NoError(t, err)
	assert.Empty(t, report.MissingExtendedConfigs, "a view that found the file carries no incomplete mark")
	got := importTarget(t, builderComposed(t, store, generationID), builderRepoPrefix+"/src/app.ts", "src/lib/util")
	require.Equal(t, live, got, "the commit layer keeps the alias edge the live index has")
}

// importTarget returns the imports edge out of from whose target contains stem.
func importTarget(t *testing.T, r graph.Reader, from, stem string) string {
	t.Helper()
	for _, e := range r.AllEdges() {
		if e != nil && e.From == from && e.Kind == graph.EdgeImports && strings.Contains(e.To, stem) {
			return e.To
		}
	}
	t.Fatalf("no import of %s out of %s", stem, from)
	return ""
}

// TestNuxtAliasesAndAutoImports resolves a Nuxt path alias declared through
// project references and an auto-imported name from the generated list.
func TestNuxtAliasesAndAutoImports(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, map[string]string{
		".gitignore":             ".nuxt/\n",
		"tsconfig.json":          `{"references":[{"path":"./.nuxt/tsconfig.json"}]}` + "\n",
		"nuxt.config.ts":         "export default {}\n",
		"app/composables/foo.ts": "export function useFoo() { return 1; }\n",
		"app/page.ts":            "export const page = useFoo();\n",
	})
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "nuxt")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".nuxt"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".nuxt", "tsconfig.json"),
		[]byte(`{"compilerOptions":{"paths":{"~/*":["../app/*"]}}}`+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".nuxt", "imports.d.ts"),
		[]byte("export { useFoo } from '../app/composables/foo';\n"), 0o644))

	inputs := resolutionInputsForTree(sourceManifestTree{rootPath: dir, src: gitTreeOf(t, dir, headTree(t, dir))})
	require.Equal(t, "app/composables/foo",
		resolveTSPathAlias(inputs.aliases, "", "app/page.ts", "~/composables/foo"),
		"a Nuxt alias declared through references resolves")
	require.NotNil(t, inputs.nuxt)
	require.Equal(t, "app/composables/foo", inputs.nuxt.Resolve("app/page.ts", "useFoo").File,
		"an auto-imported name resolves through the generated list")
	require.Contains(t, inputs.generated.Files, ".nuxt/tsconfig.json")
	require.Contains(t, inputs.generated.Files, ".nuxt/imports.d.ts")
}

// TestProjectReferenceDoesNotInheritLibraryAliases verifies that an ordinary
// committed project reference does not leak the referenced library's paths into
// the parent project, matching TypeScript.
func TestProjectReferenceDoesNotInheritLibraryAliases(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, map[string]string{
		"tsconfig.json":       `{"references":[{"path":"./lib"}]}` + "\n",
		"lib/tsconfig.json":   `{"compilerOptions":{"paths":{"@fixture/internal":["./src/internal.ts"]}}}` + "\n",
		"lib/src/internal.ts": "export const internal = 1;\n",
		"lib/use.ts":          "import { internal } from '@fixture/internal';\nexport const v = internal;\n",
		"app/use.ts":          "import { internal } from '@fixture/internal';\nexport const v = internal;\n",
	})
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "project reference")

	inputs := resolutionInputsForTree(sourceManifestTree{rootPath: dir, src: gitTreeOf(t, dir, headTree(t, dir))})
	require.Empty(t, resolveTSPathAlias(inputs.aliases, "", "app/use.ts", "@fixture/internal"),
		"ordinary project references must not expose library paths to the parent")
	require.Equal(t, "lib/src/internal",
		resolveTSPathAlias(inputs.aliases, "", "lib/use.ts", "@fixture/internal"),
		"library paths still resolve inside the library")
}

// TestTrackedConfigMissingFromTheCommitIsNotRead plants a supported generated
// config that is tracked in the Git index while absent from the commit being
// inspected, and checks the build never reads it from disk.
func TestTrackedConfigMissingFromTheCommitIsNotRead(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, map[string]string{
		".gitignore":    ".svelte-kit/\n",
		"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}` + "\n",
		"src/app.ts":    "export const a = 1;\n",
	})
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "no generated config")
	baseTree := headTree(t, dir)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".svelte-kit"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".svelte-kit", "tsconfig.json"),
		[]byte(`{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}`), 0o644))
	builderGit(t, dir, "add", "-f", ".svelte-kit/tsconfig.json")

	inputs := resolutionInputsForTree(sourceManifestTree{rootPath: dir, src: gitTreeOf(t, dir, baseTree)})
	require.Equal(t, []tsalias.MissingParent{{Config: "tsconfig.json", Parent: ".svelte-kit/tsconfig.json"}}, inputs.missingParents,
		"a tracked config the commit lacks stays missing")
	require.NotNil(t, inputs.generated)
	require.Empty(t, inputs.generated.Files, "nothing was read from disk")
}

// TestAbsentGeneratedConfigStaysIncomplete marks the view when the generated
// file git ignores is not on disk either.
func TestAbsentGeneratedConfigStaysIncomplete(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	base := map[string]string{
		".gitignore":      ".svelte-kit/\n",
		"tsconfig.json":   `{"extends":"./.svelte-kit/tsconfig.json"}` + "\n",
		"src/lib/util.ts": "export const util = 1;\n",
		"src/app.ts":      "import { util } from '$lib/util';\nexport const view = util;\n",
	}
	builderWriteTree(t, dir, base)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "base")
	treeA := headTree(t, dir)

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)
	builderWriteTree(t, dir, map[string]string{
		".gitignore":      ".svelte-kit/\n",
		"tsconfig.json":   `{"extends":"./.svelte-kit/tsconfig.json"}` + "\n",
		"src/lib/util.ts": "export const util = 2;\n",
		"src/app.ts":      "import { util } from '$lib/util';\nexport const view = util + 1;\n",
	})
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "still no generated file")
	treeB := headTree(t, dir)

	generationID, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture",
			LayerID: "layer-missing", CheckoutID: "checkout-fixture"},
		Base: store, RepoDir: dir, BaseTreeOID: treeA, TargetTreeOID: treeB,
		RootPath: dir, RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	require.NoError(t, err)
	require.Equal(t, []tsalias.MissingParent{{Config: "tsconfig.json", Parent: ".svelte-kit/tsconfig.json"}},
		report.MissingExtendedConfigs, "a view that did not find the file stays incomplete")
	rows, err := store.AtGeneration(generationID).ProducerStates()
	require.NoError(t, err)
	marked := 0
	for _, row := range rows {
		switch row.Producer {
		case string(graphview.CapResolutionLocal), string(graphview.CapIncomingEdges):
			marked++
			assert.Equal(t, store_sqlite.ProducerStateIncomplete, row.State, row.Producer)
			assert.Equal(t, graphview.ReasonExtendedConfigMissing, row.Reason, row.Producer)
		}
	}
	assert.Equal(t, 2, marked)
}

// TestCommittedConfigsReadNothingAndKeepTheirIdentity pins the upgrade rule:
// a repository whose configs are all committed reads nothing from disk, so
// its configuration digest is not widened.
func TestCommittedConfigsReadNothingAndKeepTheirIdentity(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, map[string]string{
		"tsconfig.json": `{"compilerOptions":{"baseUrl":".","paths":{"@x":["src/a.ts"]}}}` + "\n",
		"src/a.ts":      "export const a = 1;\n",
	})
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "all committed")
	tree := headTree(t, dir)

	inputs := resolutionInputsForTree(sourceManifestTree{rootPath: dir, src: gitTreeOf(t, dir, tree)})
	require.NotNil(t, inputs.generated)
	require.Empty(t, inputs.generated.Files)
	require.Empty(t, inputs.generated.Identity())
	require.Empty(t, generatedConfigIdentity(context.Background(), dir, tree),
		"the configuration digest is not widened, so an upgrade does not rebuild")
	require.Equal(t, "src/a", resolveTSPathAlias(inputs.aliases, "", "src/app.ts", "@x"))
}

// TestGeneratedIdentityTracksTheFile pins that the digest moves when the
// generated file changes, appears or disappears, and not otherwise.
func TestGeneratedIdentityTracksTheFile(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, map[string]string{
		".gitignore":    ".svelte-kit/\n",
		"tsconfig.json": `{"extends":"./.svelte-kit/tsconfig.json"}` + "\n",
	})
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "names a generated config")
	tree := headTree(t, dir)

	absent := generatedConfigIdentity(context.Background(), dir, tree)
	require.NotEmpty(t, absent, "the absence is part of the identity")
	require.Equal(t, absent, generatedConfigIdentity(context.Background(), dir, tree),
		"an unchanged file keeps the identity")

	body := `{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}` + "\n"
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".svelte-kit"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".svelte-kit", "tsconfig.json"), []byte(body), 0o644))
	appeared := generatedConfigIdentity(context.Background(), dir, tree)
	require.NotEqual(t, absent, appeared, "adding the generated file changes the identity")

	require.NoError(t, os.WriteFile(filepath.Join(dir, ".svelte-kit", "tsconfig.json"),
		[]byte(`{"compilerOptions":{"paths":{"$lib/*":["../src/other/*"]}}}`+"\n"), 0o644))
	require.NotEqual(t, appeared, generatedConfigIdentity(context.Background(), dir, tree),
		"changing the generated file changes the identity")
}

// TestLinkedWorktreeReadsTheMainCheckout prepares the generated file in the
// main checkout only and reads it through a linked worktree that has none.
func TestLinkedWorktreeReadsTheMainCheckout(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	builderIsolateGit(t)
	main := builderTempDir(t, "main")
	builderGit(t, main, "init", "--initial-branch=main")
	builderWriteTree(t, main, map[string]string{
		".gitignore":      ".svelte-kit/\n",
		"tsconfig.json":   `{"extends":"./.svelte-kit/tsconfig.json"}` + "\n",
		"src/lib/util.ts": "export const util = 1;\n",
	})
	builderGit(t, main, "add", "-A")
	builderGit(t, main, "commit", "-m", "base")
	require.NoError(t, os.MkdirAll(filepath.Join(main, ".svelte-kit"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(main, ".svelte-kit", "tsconfig.json"),
		[]byte(`{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}`+"\n"), 0o644))

	linked := builderTempDir(t, "linked")
	builderGit(t, main, "worktree", "add", "--detach", linked, "HEAD")
	require.NoFileExists(t, filepath.Join(linked, ".svelte-kit", "tsconfig.json"))

	inputs := resolutionInputsForTree(sourceManifestTree{rootPath: linked, src: gitTreeOf(t, linked, headTree(t, linked))})
	require.Equal(t, "src/lib/util", resolveTSPathAlias(inputs.aliases, "", "src/app.ts", "$lib/util"),
		"a linked worktree resolves through the main checkout's generated file")

	// Tracking the generated file in the main checkout's index blocks reading
	// it from disk even when the linked worktree's index does not track it.
	builderGit(t, main, "add", "-f", ".svelte-kit/tsconfig.json")
	blocked := resolutionInputsForTree(sourceManifestTree{rootPath: linked, src: gitTreeOf(t, linked, headTree(t, linked))})
	require.Equal(t, []tsalias.MissingParent{{Config: "tsconfig.json", Parent: ".svelte-kit/tsconfig.json"}}, blocked.missingParents,
		"tracked-file boundary is validated in the checkout supplying the bytes")
	require.Empty(t, blocked.generated.Files)
}

// TestSameCommitRebuiltWhenGeneratedConfigAppearsChangesOrDisappears rebuilds
// the same committed tree as the gitignored generated config appears, changes
// target directory, and disappears, checking both the identity snapshot and the
// resolved import link itself in each generation.
func TestSameCommitRebuiltWhenGeneratedConfigAppearsChangesOrDisappears(t *testing.T) {
	const (
		generated = ".svelte-kit/tsconfig.json"
		libCfg    = `{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}` + "\n"
		otherCfg  = `{"compilerOptions":{"paths":{"$lib/*":["../src/other/*"]}}}` + "\n"
		config    = `{"extends":"./.svelte-kit/tsconfig.json"}` + "\n"
	)
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, map[string]string{
		".gitignore":        ".svelte-kit/\n",
		"tsconfig.json":     config,
		"src/lib/util.ts":   "export function Render() { return 1; }\n",
		"src/other/util.ts": "export function Render() { return 2; }\n",
	})
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "base")
	baseTree := headTree(t, dir)

	store := builderOpenStore(t, "same-commit-rebuild")
	builderIndex(t, store, dir)

	builderWriteTree(t, dir, map[string]string{
		".gitignore":        ".svelte-kit/\n",
		"tsconfig.json":     config,
		"src/lib/util.ts":   "export function Render() { return 1; }\n",
		"src/other/util.ts": "export function Render() { return 2; }\n",
		"src/app.ts":        "import { Render } from '$lib/util';\nexport const view = Render();\n",
	})
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "caller")
	targetTree := headTree(t, dir)

	ctx := context.Background()
	genPath := filepath.Join(dir, generated)
	from := builderRepoPrefix + "/src/app.ts"

	buildWith := func(layerID string, snap *tsalias.GeneratedInputs) (int64, BuildReport) {
		t.Helper()
		id, report, err := builderNewBuilder(store).BuildCommitLayer(ctx, CommitLayerRequest{
			Identity: GenerationIdentity{
				OwnerKind:  "dedicated_graph",
				GraphID:    "graph-fixture",
				LayerID:    layerID,
				CheckoutID: "checkout-fixture",
				ConfigHash: checkoutConfigHashWithGenerated("fp", nil, snap.Identity()),
			},
			generatedConfigs: snap,
			Base:             store,
			RepoDir:          dir,
			BaseTreeOID:      baseTree,
			TargetTreeOID:    targetTree,
			RootPath:         dir,
			RepoPrefix:       builderRepoPrefix,
			WorkspaceID:      builderRepoPrefix,
			ProjectID:        builderRepoPrefix,
		})
		require.NoError(t, err)
		return id, report
	}

	hasAliasEdge := func(r graph.Reader) (string, bool) {
		for _, e := range r.AllEdges() {
			if e != nil && e.From == from && e.Kind == graph.EdgeImports &&
				(strings.Contains(e.To, "src/lib/util") || strings.Contains(e.To, "src/other/util")) {
				return e.To, true
			}
		}
		return "", false
	}

	// Absent: missing parent reported and no resolved target link.
	absentSnap := readGeneratedConfigInputs(ctx, dir, targetTree)
	require.NotNil(t, absentSnap)
	absentID, absentReport := buildWith("layer-absent", absentSnap)
	require.Equal(t, []tsalias.MissingParent{{Config: "tsconfig.json", Parent: generated}}, absentReport.MissingExtendedConfigs)
	_, ok := hasAliasEdge(builderComposed(t, store, absentID))
	require.False(t, ok, "absent generated config must not resolve the alias")

	// Appears pointing at src/lib/*.
	require.NoError(t, os.MkdirAll(filepath.Dir(genPath), 0o755))
	require.NoError(t, os.WriteFile(genPath, []byte(libCfg), 0o644))
	libSnap := readGeneratedConfigInputs(ctx, dir, targetTree)
	require.NotNil(t, libSnap)
	require.NotEqual(t, absentSnap.Identity(), libSnap.Identity())
	libID, libReport := buildWith("layer-lib", libSnap)
	require.Empty(t, libReport.MissingExtendedConfigs)
	require.Equal(t, builderRepoPrefix+"/src/lib/util.ts", importTarget(t, builderComposed(t, store, libID), from, "src/lib/util"))

	// Changes on disk to point at src/other/* on the SAME commit.
	require.NoError(t, os.WriteFile(genPath, []byte(otherCfg), 0o644))
	otherSnap := readGeneratedConfigInputs(ctx, dir, targetTree)
	require.NotNil(t, otherSnap)
	require.NotEqual(t, libSnap.Identity(), otherSnap.Identity())
	otherID, otherReport := buildWith("layer-other", otherSnap)
	require.Empty(t, otherReport.MissingExtendedConfigs)
	require.Equal(t, builderRepoPrefix+"/src/other/util.ts", importTarget(t, builderComposed(t, store, otherID), from, "src/other/util"))

	// Rebuilding with the earlier snapshot still resolves against that snapshot,
	// not the file that has since moved on disk.
	pinnedID, pinnedReport := buildWith("layer-pinned-lib", libSnap)
	require.Empty(t, pinnedReport.MissingExtendedConfigs)
	require.Equal(t, builderRepoPrefix+"/src/lib/util.ts", importTarget(t, builderComposed(t, store, pinnedID), from, "src/lib/util"))

	// Removed: same commit rebuilds back to missing with no resolved link.
	require.NoError(t, os.Remove(genPath))
	removedSnap := readGeneratedConfigInputs(ctx, dir, targetTree)
	require.NotNil(t, removedSnap)
	require.Equal(t, absentSnap.Identity(), removedSnap.Identity())
	removedID, removedReport := buildWith("layer-removed", removedSnap)
	require.Equal(t, []tsalias.MissingParent{{Config: "tsconfig.json", Parent: generated}}, removedReport.MissingExtendedConfigs)
	_, ok = hasAliasEdge(builderComposed(t, store, removedID))
	require.False(t, ok, "removed generated config must clear the alias edge")
}

// TestGeneratedConfigStatusTransitionsWithSameTree verifies that caching the
// candidate paths per immutable tree does not cache git check-ignore results
// across status changes on the same committed tree: staging the file, dropping
// its ignore rule, and adding an ignore rule all take effect immediately.
func TestGeneratedConfigStatusTransitionsWithSameTree(t *testing.T) {
	const (
		generated = ".svelte-kit/tsconfig.json"
		body      = `{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}` + "\n"
		config    = `{"extends":"./.svelte-kit/tsconfig.json"}` + "\n"
	)
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, map[string]string{
		".gitignore":    ".svelte-kit/\n",
		"tsconfig.json": config,
	})
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "base")
	tree := headTree(t, dir)

	ctx := context.Background()
	genPath := filepath.Join(dir, generated)
	ignorePath := filepath.Join(dir, ".gitignore")
	require.NoError(t, os.MkdirAll(filepath.Dir(genPath), 0o755))
	require.NoError(t, os.WriteFile(genPath, []byte(body), 0o644))

	// Ignored initially: read from disk and populate the spec cache for tree.
	ignored := readGeneratedConfigInputs(ctx, dir, tree)
	require.NotNil(t, ignored)
	require.Equal(t, []byte(body), ignored.Reads[generated])
	require.NotEmpty(t, ignored.Identity())

	// Transition 1: staged in the index on the same tree.
	builderGit(t, dir, "add", "-f", generated)
	staged := readGeneratedConfigInputs(ctx, dir, tree)
	require.NotNil(t, staged)
	require.Empty(t, staged.Files, "staging must stop treating the file as generated")
	require.Empty(t, staged.Identity())

	// Transition 2: unstaged and no longer ignored on the same tree.
	builderGit(t, dir, "rm", "--cached", generated)
	require.NoError(t, os.WriteFile(ignorePath, []byte(""), 0o644))
	unignored := readGeneratedConfigInputs(ctx, dir, tree)
	require.NotNil(t, unignored)
	require.Empty(t, unignored.Files, "dropping the ignore rule must stop treating the file as generated")
	require.Empty(t, unignored.Identity())

	// Transition 3: new ignore rule starts admitting the file on the same tree.
	require.NoError(t, os.WriteFile(ignorePath, []byte(".svelte-kit/\n"), 0o644))
	reignored := readGeneratedConfigInputs(ctx, dir, tree)
	require.NotNil(t, reignored)
	require.Equal(t, []byte(body), reignored.Reads[generated], "adding an ignore rule must admit the file again")
	require.Equal(t, ignored.Identity(), reignored.Identity())
}
