//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
)

// TestASavedPackageJSONKeepsItsReceiptComplete pins what a save resolves after
// its importers' links have moved: the manifest alone. A receipt that does not
// describe the moved links fails closed, and the save then resolves every file
// its invalidation plan names.
func TestASavedPackageJSONKeepsItsReceiptComplete(t *testing.T) {
	for _, tc := range []struct {
		name, old, new string
		relinked       []string
	}{
		{name: "version changed", old: `"lodash": "^4.0.0"`, new: `"lodash": "^4.1.0"`, relinked: []string{"src/sub.ts", "src/whole.ts"}},
		{name: "package added", old: `"lodash"`, new: `"react": "^18.0.0", "lodash"`, relinked: []string{"src/undeclared.ts"}},
		{name: "package removed", old: ",\n    \"lodash\": \"^4.0.0\""},
	} {
		for _, prefix := range []string{"", builderRepoPrefix} {
			t.Run(tc.name+"/prefix="+prefix, func(t *testing.T) {
				builderIsolateGit(t)
				dir := builderTempDir(t, "repo")
				tree := npmFixture()
				builderWriteTree(t, dir, tree)
				idx, _ := openSaveIndex(t, dir, prefix)
				saved := saveTree(t, dir, tree, withManifestEdit(t, tree, "package.json", tc.old, tc.new))
				result, receipt, _, err := idx.incrementalReindexPathsWithReceipt(dir, saved, true)
				if err != nil {
					t.Fatal(err)
				}
				if receipt == nil || !receipt.Complete {
					t.Fatalf("receipt = %+v, want a complete one", receipt)
				}
				files, _, exact := incrementalResolutionFrontier(result, receipt)
				if want := []string{idx.prefixPath("package.json")}; !exact || !slices.Equal(files, want) {
					t.Errorf("the save resolves %v (exact %v), want %v", files, exact, want)
				}
				for _, file := range tc.relinked {
					if !slices.Contains(receipt.ChangedFiles, idx.prefixPath(file)) {
						t.Errorf("the receipt does not name %s: %v", file, receipt.ChangedFiles)
					}
				}
			})
		}
	}
}

// TestAManifestThatMovesLinksInvalidatesTheImports pins the plan of a save,
// delete or eviction of package.json: it invalidates the imports and names the
// manifest alone. The flag comes from the manifest having no fingerprints to
// compare (derivedPlanForDelta), not from the links that moved.
func TestAManifestThatMovesLinksInvalidatesTheImports(t *testing.T) {
	tree := npmFixture()
	without := maps.Clone(tree)
	delete(without, "package.json")
	for _, tc := range []struct {
		name  string
		after map[string]string
		evict bool
	}{
		{name: "version changed", after: withManifestEdit(t, tree, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`)},
		{name: "deleted", after: without},
		{name: "evicted", after: without, evict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builderIsolateGit(t)
			dir := builderTempDir(t, "repo")
			builderWriteTree(t, dir, tree)
			idx, _ := openSaveIndex(t, dir, builderRepoPrefix)
			saved := saveTree(t, dir, tree, tc.after)
			var plan DerivedInvalidationPlan
			if tc.evict {
				plan = idx.evictFileIncrementalRaw("package.json").result.DerivedInvalidation
			} else {
				result, err := idx.IncrementalReindexPaths(dir, saved)
				if err != nil {
					t.Fatal(err)
				}
				plan = result.DerivedInvalidation
			}
			if !plan.Flags.Has(DerivedInvalidatesImports) {
				t.Errorf("flags = %b, want the imports invalidated", plan.Flags)
			}
			if want := []string{idx.prefixPath("package.json")}; !slices.Equal(plan.Files, want) {
				t.Errorf("files = %v, want %v", plan.Files, want)
			}
		})
	}
}

// TestASavedPackageJSONLeavesAnotherRepositoryAlone pins two repositories of
// one store that require the same package: a save in one moves its own links.
func TestASavedPackageJSONLeavesAnotherRepositoryAlone(t *testing.T) {
	builderIsolateGit(t)
	tree := npmFixture()
	bumped := withManifestEdit(t, tree, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`)
	dirs := map[string]string{}
	for _, repo := range []string{"one", "two"} {
		dirs[repo] = builderTempDir(t, repo)
		builderWriteTree(t, dirs[repo], tree)
	}
	indexBoth := func(name string) (graph.Store, *Indexer) {
		store := builderOpenStore(t, name)
		var one *Indexer
		for _, repo := range []string{"one", "two"} {
			idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			idx.SetRepoPrefix(repo)
			idx.SetWorkspaceID(repo)
			idx.SetProjectID(repo)
			if _, err := idx.Index(dirs[repo]); err != nil {
				t.Fatal(err)
			}
			if one == nil {
				one = idx
			}
		}
		return store, one
	}
	edgesOf := func(r graph.Reader, repo string) []string {
		return builderRenderEdges(slices.DeleteFunc(r.AllEdges(), func(e *graph.Edge) bool {
			return !strings.HasPrefix(e.FilePath, repo+"/")
		}))
	}

	store, one := indexBoth("save")
	other := edgesOf(store, "two")
	if _, err := one.IncrementalReindexPaths(dirs["one"], saveTree(t, dirs["one"], tree, bumped)); err != nil {
		t.Fatal(err)
	}
	clean, _ := indexBoth("clean")
	builderSameStrings(t, "module links", dependsOnModule(store), dependsOnModule(clean))
	builderSameStrings(t, "the other repository's edges", edgesOf(store, "two"), other)
}

// TestAPackageJSONChangeReadsOnlyItsOwnRepository is
// TestAGoModChangeReadsOnlyItsOwnRepository for the other manifests: every
// repository of a store has import nodes, and a build reads its own.
func TestAPackageJSONChangeReadsOnlyItsOwnRepository(t *testing.T) {
	const oldModule = "module::npm:lodash@^3.0.0"
	store := builderOpenStore(t, "base")
	var nodes []*graph.Node
	var edges []*graph.Edge
	for _, repo := range []string{builderRepoPrefix, "other"} {
		file := repo + "/src/whole.ts"
		id := file + "::import::lodash"
		nodes = append(nodes, &graph.Node{
			ID: id, Name: "lodash", Kind: graph.KindImport, FilePath: file, RepoPrefix: repo,
			Meta: map[string]any{"path": "lodash"},
		})
		edges = append(edges, &graph.Edge{From: id, To: oldModule, Kind: graph.EdgeDependsOnModule, FilePath: file})
	}
	if err := store.AddBatchChecked(nodes, edges); err != nil {
		t.Fatal(err)
	}
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, npmFixture())
	target, err := source.NewFilesystemSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })

	for name, compose := range map[string]func(repoRowSpy) LayerBase{
		"over the store": func(s repoRowSpy) LayerBase { return s },
		"over a layer on the store": func(s repoRowSpy) LayerBase {
			return commitLayerBase{Reader: graph.NewOverlaidViewWithLayer(s, graph.NewOverlayLayer())}
		},
	} {
		t.Run(name, func(t *testing.T) {
			spy := repoRowSpy{Store: store, foreign: map[string]int{}}
			out := map[string]struct{}{}
			req := BuildRequest{
				Base: compose(spy), Target: target, RepoPrefix: builderRepoPrefix,
				Changes: []LayerPathChange{{Path: "package.json", Kind: LayerPathModified}},
			}
			if err := builderNewBuilder(store).collectRelinkedImporters(context.Background(), req, out); err != nil {
				t.Fatal(err)
			}
			if got, want := slices.Sorted(maps.Keys(out)), []string{builderRepoPrefix + "/src/whole.ts"}; !slices.Equal(got, want) {
				t.Errorf("files = %v, want %v", got, want)
			}
			if len(spy.foreign) != 0 {
				t.Errorf("rows of another repository were read: %v", spy.foreign)
			}
		})
	}
}
