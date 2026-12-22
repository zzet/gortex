//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// openSaveIndex indexes dir whole into a store of its own, as the one
// repository of the store (no prefix) or as one of several.
func openSaveIndex(t *testing.T, dir, prefix string) (*Indexer, *store_sqlite.Store) {
	t.Helper()
	store := builderOpenStore(t, "save")
	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix(prefix)
	idx.SetWorkspaceID(prefix)
	idx.SetProjectID(prefix)
	if _, err := idx.Index(dir); err != nil {
		t.Fatalf("index %s: %v", dir, err)
	}
	return idx, store
}

// assertSavesMatchAWholeIndex indexes the first tree, saves each following one
// over it in place, and after every save compares the index with a clean one.
// A save names the files it changed; with census set it names none and leaves
// them to be found by their mtimes.
func assertSavesMatchAWholeIndex(t *testing.T, prefix string, census bool, trees ...map[string]string) {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, trees[0])
	idx, store := openSaveIndex(t, dir, prefix)
	for i, tree := range trees[1:] {
		saved := saveTree(t, dir, trees[i], tree)
		if census {
			saved = nil
		}
		if _, err := idx.IncrementalReindexPaths(dir, saved); err != nil {
			t.Fatalf("save %d: %v", i+1, err)
		}
		_, clean := openSaveIndex(t, dir, prefix)
		builderSameStrings(t, "module links", goModLinks(store), goModLinks(clean))
		builderSameStrings(t, "edges", builderRenderEdges(store.AllEdges()), builderRenderEdges(clean.AllEdges()))
		builderSameStrings(t, "nodes", builderRenderNodes(store.AllNodes()), builderRenderNodes(clean.AllNodes()))
	}
}

// saveTree turns the files of before into those of after, leaving the others
// untouched, and returns the paths it wrote or removed, sorted.
func saveTree(t *testing.T, dir string, before, after map[string]string) []string {
	t.Helper()
	var saved []string
	for path := range before {
		if _, kept := after[path]; !kept {
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(path))); err != nil {
				t.Fatal(err)
			}
			saved = append(saved, path)
		}
	}
	for path, content := range after {
		if old, had := before[path]; had && old == content {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(path)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		saved = append(saved, path)
	}
	slices.Sort(saved)
	return saved
}

// TestASavedPackageJSONRelinksTheImportersItMoves pins that saving package.json
// leaves the index a clean one of the same tree gives.
func TestASavedPackageJSONRelinksTheImportersItMoves(t *testing.T) {
	for _, tc := range []struct{ name, old, new string }{
		{name: "version changed", old: `"lodash": "^4.0.0"`, new: `"lodash": "^4.1.0"`},
		{name: "scoped package changed", old: `"@acme/ui": "^1.0.0"`, new: `"@acme/ui": "^1.1.0"`},
		{name: "package added", old: `"lodash"`, new: `"react": "^18.0.0", "lodash"`},
		{name: "package removed", old: ",\n    \"lodash\": \"^4.0.0\""},
		{name: "repository takes the name of a package", old: `"name": "app"`, new: `"name": "lodash"`},
		{name: "nothing about packages", old: `"tsc"`, new: `"tsc -b"`},
		{name: "no longer parses", old: `"name": "app",`, new: `"name": "app"`},
	} {
		for _, prefix := range []string{"", builderRepoPrefix} {
			t.Run(tc.name+"/prefix="+prefix, func(t *testing.T) {
				tree := npmFixture()
				assertSavesMatchAWholeIndex(t, prefix, false, tree, withManifestEdit(t, tree, "package.json", tc.old, tc.new))
			})
		}
	}
}

// TestAPackageJSONSavedAgainAddedOrDeletedMatchesAWholeIndex pins a run of
// saves, each over the index the one before it left.
func TestAPackageJSONSavedAgainAddedOrDeletedMatchesAWholeIndex(t *testing.T) {
	tree := npmFixture()
	bumped := withManifestEdit(t, tree, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`)
	withImporter := withManifestEdit(t, tree, "src/undeclared.ts", "react", "lodash")
	without := npmFixture()
	delete(without, "package.json")
	for _, census := range []bool{false, true} {
		for _, prefix := range []string{"", builderRepoPrefix} {
			t.Run(fmt.Sprintf("census=%v/prefix=%s", census, prefix), func(t *testing.T) {
				assertSavesMatchAWholeIndex(t, prefix, census, tree, bumped, without, withImporter, bumped)
			})
		}
	}
}

// TestASavedLockfileOrPythonManifestMatchesAWholeIndex is the same rule for the
// other manifests a save reaches. The lockfile cases name one package at the
// version package.json names, so both manifests have the one module node.
func TestASavedLockfileOrPythonManifestMatchesAWholeIndex(t *testing.T) {
	npm := withManifestEdit(t, npmFixture(), "package.json", `"^4.0.0"`, `"4.0.9"`)
	python := map[string]string{
		"src/other.py": "import flask\n\n\ndef use():\n    return flask.run()\n",
		"src/use.py":   "import requests\n\n\ndef use():\n    return requests.run()\n",
	}
	for _, tc := range []struct {
		manifest, content string
		tree              map[string]string
	}{
		{
			manifest: "package-lock.json",
			content: `{
  "lockfileVersion": 3,
  "packages": {
    "": { "name": "app" },
    "node_modules/left-pad": { "version": "1.0.0" },
    "node_modules/lodash": { "version": "4.0.9" }
  }
}
`,
			tree: npm,
		},
		{
			manifest: "pnpm-lock.yaml",
			content:  "lockfileVersion: '6.0'\n\npackages:\n\n  /left-pad@1.0.0:\n    dev: true\n\n  /lodash@4.0.9:\n    dev: false\n",
			tree:     npm,
		},
		{
			manifest: "requirements.txt",
			content:  "flask==1.0.0\nrequests==4.0.9\n",
			tree:     python,
		},
		{
			manifest: "pyproject.toml",
			content:  "[project]\nname = \"app\"\ndependencies = [\"flask==1.0.0\", \"requests==4.0.9\"]\n",
			tree:     python,
		},
	} {
		for _, prefix := range []string{"", builderRepoPrefix} {
			t.Run(tc.manifest+"/prefix="+prefix, func(t *testing.T) {
				tree := maps.Clone(tc.tree)
				tree[tc.manifest] = tc.content
				saves := []map[string]string{tree, withManifestEdit(t, tree, tc.manifest, "4.0.9", "4.0.10"), tree}
				// Deleting a Python manifest also moves its importers' own
				// import edges, which no module link decides.
				if _, npm := tc.tree["package.json"]; npm {
					saves = append(saves, tc.tree)
				}
				assertSavesMatchAWholeIndex(t, prefix, false, saves...)
			})
		}
	}
}

// TestASavedPackageJSONKeepsWhatALockfileShares pins the other half of a shared
// module node: the save that evicts it is package.json's.
func TestASavedPackageJSONKeepsWhatALockfileShares(t *testing.T) {
	tree := withManifestEdit(t, npmFixture(), "package.json", `"^4.0.0"`, `"4.0.9"`)
	tree["yarn.lock"] = "# yarn lockfile v1\n\n\nlodash@4.0.9:\n  version \"4.0.9\"\n"
	for _, prefix := range []string{"", builderRepoPrefix} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			assertSavesMatchAWholeIndex(t, prefix, false, tree,
				withManifestEdit(t, tree, "package.json", `"4.0.9"`, `"4.0.8"`), tree)
		})
	}
}

// TestASavedWorkspaceRootKeepsItsMembers pins the workspace rows, which a whole
// index also stores at the root manifest's path.
func TestASavedWorkspaceRootKeepsItsMembers(t *testing.T) {
	tree := withManifestEdit(t, npmFixture(), "package.json", `"name": "app",`, `"name": "app", "workspaces": ["packages/*"],`)
	tree["packages/one/package.json"] = `{ "name": "one" }` + "\n"
	tree["packages/two/package.json"] = `{ "name": "two" }` + "\n"
	assertSavesMatchAWholeIndex(t, builderRepoPrefix, false, tree,
		withManifestEdit(t, tree, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`))
}

// TestASavedGoModDropsTheLinksToOldVersions pins go.mod's import links: the
// ones to the new version used to stand beside those to the old.
func TestASavedGoModDropsTheLinksToOldVersions(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	tree := goModFixture()
	builderWriteTree(t, dir, tree)
	idx, store := openSaveIndex(t, dir, builderRepoPrefix)
	saved := saveTree(t, dir, tree, withManifestEdit(t, tree, "go.mod", "example.org/b v1.0.0", "example.org/b v1.1.0"))
	if _, err := idx.IncrementalReindexPaths(dir, saved); err != nil {
		t.Fatal(err)
	}
	_, clean := openSaveIndex(t, dir, builderRepoPrefix)
	builderSameStrings(t, "module links", dependsOnModule(store), dependsOnModule(clean))
}

func dependsOnModule(r graph.Reader) []string {
	return builderRenderEdges(slices.DeleteFunc(r.AllEdges(), func(e *graph.Edge) bool {
		return e.Kind != graph.EdgeDependsOnModule
	}))
}

// TestAnEvictedPackageJSONUnlinksItsImporters pins the watcher's delete of one
// file, which does not go through a reindex of its path.
func TestAnEvictedPackageJSONUnlinksItsImporters(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, npmFixture())
	idx, store := openSaveIndex(t, dir, builderRepoPrefix)
	if err := os.Remove(filepath.Join(dir, "package.json")); err != nil {
		t.Fatal(err)
	}
	idx.EvictFile("package.json")
	_, clean := openSaveIndex(t, dir, builderRepoPrefix)
	builderSameStrings(t, "module links", dependsOnModule(store), dependsOnModule(clean))
}
