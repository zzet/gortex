//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/search"
)

// An edit that swaps the only strings.ToLower call for strings.ToUpper must
// leave the same graph as a fresh index of the edited tree, under both the
// deferred (save) and the synchronous incremental resolution modes.
func TestExternalLifetimeIncremental(t *testing.T) {
	for _, deferred := range []bool{true, false} {
		t.Run(fmt.Sprintf("deferred=%t", deferred), func(t *testing.T) {
			dir := builderTempDir(t, "fixture")
			builderWriteTree(t, dir, externalLifetimeTree("ToLower"))
			store := builderOpenStore(t, "incremental")
			idx := externalLifetimeIndexer(t, store)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			externalLifetimeRequireBase(t, store)
			path := filepath.Join(dir, "util.go")
			bumpMtime(t, path, externalLifetimeTree("ToUpper")["util.go"])
			var steps []string
			idx.incrementalCatchupHook = func(kind string, _ []string) { steps = append(steps, kind) }
			var result *IndexResult
			if deferred {
				result, err = idx.IncrementalReindexPaths(dir, []string{path})
			} else {
				result, err = idx.incrementalReindexPathsMode(dir, []string{path}, incrementalPathMode{detectDeletions: true})
			}
			require.NoError(t, err)
			require.Equal(t, 1, result.StaleFileCount, "must actually reparse util.go")
			require.Empty(t, result.FailedFiles)
			require.Contains(t, steps, "ref_facts", "resolution catch-up must complete")
			clean := builderOpenStore(t, "clean")
			_, err = externalLifetimeIndexer(t, clean).Index(dir)
			require.NoError(t, err)
			externalLifetimeCompare(t, store, clean)
		})
	}
}

// Removing the last caller retires the symbol and its now-unused module;
// re-adding it restores both; deleting the file retires them again. A blank
// re-run changes nothing. Every step equals a fresh index.
func TestExternalLifetimeIncrementalLifecycle(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprintf("deferred=%t", deferred), func(t *testing.T) {
			dir := builderTempDir(t, "lifecycle")
			tree := externalLifetimeTree("ToLower")
			tree["types.go"] = "package fixture\nvar Kept string\n"
			builderWriteTree(t, dir, tree)
			store := builderOpenStore(t, "lifecycle")
			idx := externalLifetimeIndexer(t, store)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			path := filepath.Join(dir, "util.go")
			update := func() *IndexResult {
				t.Helper()
				var result *IndexResult
				var err error
				if deferred {
					result, err = idx.IncrementalReindexPaths(dir, []string{path})
				} else {
					result, err = idx.incrementalReindexPathsMode(dir, []string{path}, incrementalPathMode{detectDeletions: true})
				}
				require.NoError(t, err)
				require.Empty(t, result.FailedFiles)
				return result
			}
			compare := func() {
				t.Helper()
				clean := builderOpenStore(t, "lifecycle-clean")
				_, err := externalLifetimeIndexer(t, clean).Index(dir)
				require.NoError(t, err)
				externalLifetimeRows(t, "nodes", builderRenderNodes(store.AllNodes()), builderRenderNodes(clean.AllNodes()))
				externalLifetimeRows(t, "edges", builderRenderEdges(store.AllEdges()), builderRenderEdges(clean.AllEdges()))
			}
			bumpMtime(t, path, "package fixture\n\nfunc NormalizeID(id string) string { return id }\n")
			require.Equal(t, 1, update().StaleFileCount)
			require.Nil(t, store.GetNode("repo::stdlib::strings::ToLower"))
			require.Nil(t, store.GetNode("repo::module::go:strings"))
			compare()
			bumpMtime(t, path, externalLifetimeTree("ToLower")["util.go"])
			require.Equal(t, 1, update().StaleFileCount)
			externalLifetimeRequireBase(t, store)
			compare()
			require.Zero(t, update().StaleFileCount)
			compare()
			require.NoError(t, os.Remove(path))
			require.Equal(t, 1, update().DeletedFileCount)
			require.Nil(t, store.GetNode("repo::module::go:strings"))
			compare()
		})
	}
}

// When one of two files calling the same stdlib function drops its call, the
// stub and every edge of the other file stay exactly as a fresh index has them.
func TestExternalLifetimeIncrementalSharedReference(t *testing.T) {
	dir := builderTempDir(t, "shared")
	tree := externalLifetimeTree("ToLower")
	tree["other.go"] = "package fixture\nimport \"strings\"\nfunc Other(s string) string { return strings.ToLower(s) }\n"
	builderWriteTree(t, dir, tree)
	store := builderOpenStore(t, "shared")
	idx := externalLifetimeIndexer(t, store)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	path := filepath.Join(dir, "util.go")
	bumpMtime(t, path, externalLifetimeTree("ToUpper")["util.go"])
	_, err = idx.IncrementalReindexPaths(dir, []string{path})
	require.NoError(t, err)
	externalLifetimeRequireBase(t, store)
	clean := builderOpenStore(t, "shared-clean")
	_, err = externalLifetimeIndexer(t, clean).Index(dir)
	require.NoError(t, err)
	externalLifetimeRows(t, "nodes", builderRenderNodes(store.AllNodes()), builderRenderNodes(clean.AllNodes()))
	externalLifetimeRows(t, "edges", builderRenderEdges(store.AllEdges()), builderRenderEdges(clean.AllEdges()))
}

func externalLifetimeMultiIndexer(t *testing.T, store graph.Store) *MultiIndexer {
	t.Helper()
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	return mi
}

// The MultiIndexer save path and a warm reconcile that replaces ToLower with
// ToUpper must also equal a fresh index once their resolution has run.
func TestExternalLifetimeMultiIndexer(t *testing.T) {
	for _, mode := range []string{"save", "warm-edit"} {
		t.Run(mode, func(t *testing.T) {
			dir := builderTempDir(t, "multi")
			tree := externalLifetimeTree("ToLower")
			tree["one.go"] = "package fixture\nfunc One() {}\n"
			builderWriteTree(t, dir, tree)
			entry := config.RepoEntry{Path: dir, Name: "repo"}
			store := builderOpenStore(t, "multi")
			mi := externalLifetimeMultiIndexer(t, store)
			_, err := mi.TrackRepo(entry)
			require.NoError(t, err)
			if mode != "save" {
				mi.BackfillWorkspaceSlugs()
			}
			externalLifetimeRequireBase(t, store)
			priorMtimes := mi.FileMtimes("repo")
			path := filepath.Join(dir, "util.go")
			bumpMtime(t, path, externalLifetimeTree("ToUpper")["util.go"])
			if mode == "save" {
				result, err := mi.IncrementalReindexRepo("repo", []string{path})
				require.NoError(t, err)
				require.Equal(t, 1, result.StaleFileCount)
				require.Empty(t, result.FailedFiles)
			} else {
				require.NoError(t, mi.Close(context.Background()))
				warm := externalLifetimeMultiIndexer(t, store)
				warm.BeginParallelBatch()
				defer warm.ResetBatch()
				result, err := warm.ReconcileRepoCtx(context.Background(), entry, priorMtimes)
				require.NoError(t, err)
				require.False(t, result.FullRetrack, "fixture must stay on the incremental warm route")
				require.Equal(t, 1, result.StaleFileCount)
				require.NoError(t, warm.RunPreEnrichResolveFiles(context.Background(), result.DerivedInvalidation.Files, nil))
				require.True(t, warm.RunDeferredPassesAllResult(context.Background()).CrossRepoComplete)
				warm.EndBatch()
			}
			clean := builderOpenStore(t, "multi-clean")
			cleanMI := externalLifetimeMultiIndexer(t, clean)
			_, err = cleanMI.TrackRepo(entry)
			require.NoError(t, err)
			if mode != "save" {
				cleanMI.BackfillWorkspaceSlugs()
			}
			externalLifetimeCompare(t, store, clean)
		})
	}
}

type externalLifetimeProbeFailureExtractor struct {
	parser.Extractor
	calls atomic.Int32
}

func (e *externalLifetimeProbeFailureExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	if e.calls.Add(1) == 1 {
		return nil, fmt.Errorf("forced delta probe failure")
	}
	return e.Extractor.Extract(path, src)
}

// When the batch probe fails and the per-file fallback re-indexes the edited
// file, the stub it stopped calling is retired too, while one another file
// still calls stays.
func TestExternalLifetimeIncrementalFallback(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprintf("deferred=%t", deferred), func(t *testing.T) {
			dir := builderTempDir(t, "fallback")
			body := "package fixture\n\nimport \"strings\"\n\nfunc NormalizeID(id string) string { return strings.ToLower(id) }\n"
			builderWriteTree(t, dir, map[string]string{
				"go.mod":   externalLifetimeTree("ToLower")["go.mod"],
				"util.go":  body,
				"other.go": "package fixture\nimport \"strings\"\nfunc Other(id string) string { return strings.TrimSpace(id) }\n",
			})
			store := builderOpenStore(t, "fallback")
			idx := externalLifetimeIndexer(t, store)
			goExtractor, ok := idx.registry.GetByLanguage("go")
			require.True(t, ok)
			failing := &externalLifetimeProbeFailureExtractor{Extractor: goExtractor}
			failing.calls.Store(1)
			idx.registry.Register(failing)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			externalLifetimeRequireBase(t, store)
			failing.calls.Store(0)
			path := filepath.Join(dir, "util.go")
			bumpMtime(t, path, strings.Replace(body, "ToLower", "ToUpper", 1))
			var result *IndexResult
			if deferred {
				result, err = idx.IncrementalReindexPaths(dir, []string{path})
			} else {
				result, err = idx.incrementalReindexPathsMode(dir, []string{path}, incrementalPathMode{detectDeletions: true})
			}
			require.NoError(t, err)
			require.Equal(t, 1, result.StaleFileCount)
			require.Empty(t, result.FailedFiles)
			require.Equal(t, int32(2), failing.calls.Load(), "failed probe must be followed by fallback extraction")
			clean := builderOpenStore(t, "fallback-clean")
			cleanIdx := externalLifetimeIndexer(t, clean)
			// Extractor identity participates in the contract config stamp.
			cleanExtractor := &externalLifetimeProbeFailureExtractor{Extractor: goExtractor}
			cleanExtractor.calls.Store(1)
			cleanIdx.registry.Register(cleanExtractor)
			_, err = cleanIdx.Index(dir)
			require.NoError(t, err)
			externalLifetimeCompare(t, store, clean)
		})
	}
}

// The nodes of a package outside the index stay only while something calls it,
// whether the last call went away or found its function in the repository.
func TestUnusedExternalPackagesLeaveAfterASave(t *testing.T) {
	dir := builderTempDir(t, "packages")
	builderWriteTree(t, dir, externalPackageTree())
	store := builderOpenStore(t, "packages")
	idx := newTestIndexer(store)
	t.Cleanup(idx.Close)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	for _, pkg := range []string{"dep::example.com/m/b", "dep::example.com/dep/y", "dep::example.com/dep/z"} {
		require.NotNil(t, store.GetNode("external-call::"+pkg), pkg)
	}
	for i, step := range externalPackageSteps {
		path := filepath.Join(dir, step.file)
		if step.content == "" {
			require.NoError(t, os.Remove(path))
		} else {
			bumpMtime(t, path, step.content)
		}
		_, err := idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		clean := builderOpenStore(t, fmt.Sprintf("packages-clean-%d", i))
		_, err = newTestIndexer(clean).Index(dir)
		require.NoError(t, err)
		externalPackageRequireFresh(t, step.name, store, clean)
	}
}

func TestUnusedExternalPackagesLeaveAfterATrackedRepositorySave(t *testing.T) {
	r := newLinkRepo(t, externalPackageTree())
	require.NotNil(t, r.store.GetNode("external-call::stdlib::numpy"))
	for _, step := range externalPackageSteps {
		r.save(map[string]string{step.file: step.content})
		externalPackageRequireFresh(t, step.name, r.store, newLinkRepo(t, r.files).store)
	}
}
