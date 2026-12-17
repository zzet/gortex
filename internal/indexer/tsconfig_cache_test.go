package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
)

// gateHoldingReindexStore wraps a real SQLite store and holds its real writer
// gate across the first ReindexEdgesApplied call, releasing it as soon as the
// timed-out rebind returns false so subsequent digest writes see a free gate.
type gateHoldingReindexStore struct {
	*store_sqlite.Store
	holdOnce     sync.Once
	dropped      atomic.Int32
	droppedEdges atomic.Int32
}

func (s *gateHoldingReindexStore) ReindexEdges(batch []graph.EdgeReindex) {
	s.ReindexEdgesApplied(batch)
}

func (s *gateHoldingReindexStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return s.ReindexEdgesTryApplied(batch, 0)
}

func (s *gateHoldingReindexStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	var release func()
	s.holdOnce.Do(func() {
		var err error
		release, err = s.HoldWriteGate(context.Background())
		if err != nil {
			panic(err)
		}
	})
	if release != nil {
		defer release()
	}
	applied := s.Store.ReindexEdgesTryApplied(batch, maxWait)
	if !applied {
		s.dropped.Add(1)
		s.droppedEdges.Add(int32(len(batch)))
	}
	return applied
}

// failingResolveStore fails a whole-graph resolve at its pending-edge read.
type failingResolveStore struct {
	graph.Store
	err error
}

func (s failingResolveStore) BeginUnresolvedEdgeScan(context.Context) (graph.UnresolvedEdgeScan, error) {
	return graph.UnresolvedEdgeScan{}, s.err
}

func (s failingResolveStore) ReadUnresolvedEdgePage(context.Context, graph.UnresolvedEdgeScan, int64, int, int) (graph.UnresolvedEdgePage, error) {
	return graph.UnresolvedEdgePage{}, s.err
}

// Both targets declare the same symbol, so name-only fallback cannot stand
// in for an alias-directed binding.
func aliasRebindFixture(t *testing.T, root string) string {
	t.Helper()
	configPath := filepath.Join(root, "tsconfig.json")
	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["old/*"]}}}`)
	writeFileMk(t, filepath.Join(root, "old/auth.ts"), "export function useRedirect() { return 1 }\n")
	writeFileMk(t, filepath.Join(root, "new/auth.ts"), "export function useRedirect() { return 2 }\n")
	writeFileMk(t, filepath.Join(root, "pages/index.ts"), "import { useRedirect } from '~/auth'\nexport function run() { return useRedirect() }\n")
	return configPath
}

func TestTSConfigPathAlias_ConfigChangeOnFullReindex(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	idx, _ := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = idx.IndexCtx(progress.WithReporter(ctx, firstIndexCancelReporter{cancel: cancel}), root)
	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, idx.Graph().GetNode("old/auth.ts::useRedirect"))
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
	_, err = idx.Index(root)
	require.NoError(t, err)
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"), "same-root reindex must not keep the old config")
}

func TestTSConfigPathAlias_NewConfigAfterNegativeFullScan(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "lib/auth.ts"), "export function useRedirect() { return 1 }\n")
	writeFileMk(t, filepath.Join(root, "pages/index.ts"), "import { useRedirect } from '~/auth'\nexport function run() { return useRedirect() }\n")
	idx, _ := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	require.Nil(t, workingResolutionInputs(root, nil).aliases, "absence of configs is cached too")
	writeFileMk(t, filepath.Join(root, "tsconfig.json"), `{"compilerOptions":{"paths":{"~/*":["lib/*"]}}}`)
	idx, _ = newSQLiteIndexer(t)
	_, err = idx.Index(root)
	require.NoError(t, err)
	require.Equal(t, "lib/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
}

func TestTSConfigPathAlias_ConfigChangeOnIncrementalReindex(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	caller := filepath.Join(root, "pages/index.ts")
	idx, _ := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	_, err = idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
}

func TestTSConfigPathAlias_ConfigOnlyIncrementalReindex(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	idx, _ := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	_, err = idx.IncrementalReindexPaths(root, []string{configPath})
	require.NoError(t, err)
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
}

func TestTSConfigPathAlias_CancelledRebindKeepsGraphAndRetries(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	idx, _ := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)

	budget := newIndexMemoryAdmissionBudget(1)
	held, err := budget.acquire(t.Context(), 1)
	require.NoError(t, err)
	defer held.Release()
	idx.indexMemoryAdmission = budget
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := idx.IndexCtx(ctx, root)
		done <- err
	}()
	waitForIndexMemoryWaiters(t, budget, 1)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))

	// The lookup cache has already seen the new config. The graph has not.
	_, err = idx.IncrementalReindexPaths(root, []string{configPath})
	require.NoError(t, err)
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
}

func TestTSConfigPathAlias_FailedFullResolveIsNotCertified(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	oldDigest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, oldDigest)

	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	errResolve := errors.New("injected pending page failure")
	healthy := idx.resolver
	idx.resolver = resolver.New(failingResolveStore{Store: store, err: errResolve})
	_, err = idx.Index(root)
	idx.resolver = healthy
	require.ErrorIs(t, err, errResolve)
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Empty(t, digest, "a failed resolve must not certify either policy")
	require.Nil(t, idx.appliedResolution.Load())

	_, err = idx.Index(root)
	require.NoError(t, err)
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
	digest, err = store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, digest)
	require.NotEqual(t, oldDigest, digest)
}

func TestTSConfigPathAlias_DeferredIndexCertifiesAfterSharedResolve(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	entry := config.RepoEntry{Path: root, Name: "repo"}
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{entry}}
	gc.SetConfigPath(configFile)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(configFile)
	require.NoError(t, err)
	seed, store := newSQLiteIndexer(t)
	invalidateResolutionInputs(root)
	mi := NewMultiIndexer(store, seed.registry, search.NewNull(), cm, zap.NewNop())
	_, err = mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	require.Equal(t, "repo/old/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))

	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	idx := mi.GetIndexer("repo")
	idx.SetDeferResolve(true)
	_, err = idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	digest, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.Empty(t, digest, "the shared resolve has not run yet")

	errResolve := errors.New("injected pending page failure")
	mi.graph = failingResolveStore{Store: store, err: errResolve}
	require.ErrorIs(t, mi.RunPreEnrichResolve(t.Context(), nil, nil), errResolve)
	mi.graph = store
	digest, err = store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.Empty(t, digest, "a failed shared resolve must not certify the policy")

	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
	digest, err = store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.NotEmpty(t, digest)
	idx.resolutionMu.Lock()
	defer idx.resolutionMu.Unlock()
	require.Nil(t, idx.warmResolution)
}

func TestTSConfigPathAlias_FailedCatchupResolveIsNotCertified(t *testing.T) {
	idx, store := newSQLiteIndexer(t)
	errResolve := errors.New("injected catch-up failure")
	work := resolutionCompletion{
		inputs:     &resolutionInputs{digest: "new"},
		success:    true,
		catchupErr: errResolve,
	}
	require.ErrorIs(t, idx.finishResolutionPass(work), errResolve)
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Empty(t, digest)
	require.Nil(t, idx.appliedResolution.Load())
	require.NotNil(t, idx.resolutionRetry, "the next pass must rebind the callers")
}

func TestTSConfigPathAlias_RebindPreservesExplicitScope(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	goFile := filepath.Join(root, "keep.go")
	unrelated := filepath.Join(root, "other.go")
	writeFileMk(t, goFile, "package p\nfunc Before() {}\n")
	writeFileMk(t, unrelated, "package p\nfunc Other() {}\n")
	idx, _ := newSQLiteIndexer(t)
	idx.config.Merkle = false
	_, err := idx.Index(root)
	require.NoError(t, err)
	stamp, err := os.Stat(goFile)
	require.NoError(t, err)
	writeFileMk(t, goFile, "package p\nfunc After() {}\n")
	require.NoError(t, os.Chtimes(goFile, stamp.ModTime(), stamp.ModTime()))
	require.NoError(t, os.Remove(unrelated))
	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	require.NoError(t, idx.IndexFile(goFile))
	require.NotEmpty(t, fnNodeID(t, idx.Graph(), "keep.go", "After"))
	require.NotEmpty(t, fnNodeID(t, idx.Graph(), "other.go", "Other"))
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))
}

func TestTSConfigPathAlias_WarmSaveKeepsBoundedProof(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	idx, _ := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	proof := newBuildContentProof(root, gitstate.DirtySnapshot{})
	idx.contentProof = proof
	_, err = idx.IncrementalReindexPaths(root, []string{"pages/index.ts"})
	require.NoError(t, err)
	require.False(t, proof.isUnbounded())
	set, _ := buildReadSetFrom(proof.readSet(t.Context(), nil, nil))
	require.True(t, readSetHolds(set, filepath.Base(configPath)))
}

// A file the alias rebind cannot read is retried from the failure ledger.
// It must not keep every later save restaging all JS/TS callers.
func TestTSConfigPathAlias_FailedFileDoesNotWidenLaterSaves(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	locked := filepath.Join(root, "pages/locked.ts")
	writeFileMk(t, locked, "import { useRedirect } from '~/auth'\nexport function other() { return useRedirect() }\n")
	idx, _ := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)

	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	restore := denyFileRead(t, locked)
	result, err := idx.IncrementalReindexPaths(root, []string{configPath})
	require.NoError(t, err)
	require.Contains(t, result.FailedFiles, locked)
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/index.ts", "run"))

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	result, err = idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount, "a save must restage only itself")

	restore()
	_, err = idx.IncrementalReindexPaths(root, []string{locked})
	require.NoError(t, err)
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, idx.Graph(), "pages/locked.ts", "other"))
}

func TestTSConfigPathAlias_RefusedFullResolveWriteIsNotCertified(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, store, "pages/index.ts", "run"))
	oldDigest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, oldDigest)

	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	restoreTimeout := store.SetBusyRetryTimeoutForTest(40 * time.Millisecond)
	defer restoreTimeout()
	core, logs := observer.New(zap.WarnLevel)
	prevLogger := idx.logger
	idx.logger = zap.New(core)
	contended := &gateHoldingReindexStore{Store: store}
	idx.resolver.SetGraph(contended)
	res, err := idx.Index(root)
	idx.resolver.SetGraph(store)
	idx.logger = prevLogger
	require.NoError(t, err, "a refused resolver write during full index must still publish the graph")
	require.NotNil(t, res)
	require.True(t, res.ResolutionWriteRefused)
	require.Equal(t, 1, logs.FilterMessage("indexer: full resolution write refused; alias certification withheld").Len())
	require.Equal(t, 0, logs.FilterMessage("indexer: full resolution failed").Len())
	require.Equal(t, int32(1), contended.dropped.Load(), "SQLite must have dropped the contended rebind batch")
	require.Positive(t, contended.droppedEdges.Load())
	require.Equal(t, "unresolved::useRedirect", callTargetForName(t, store, "pages/index.ts", "run"))
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Empty(t, digest, "a refused resolver write must not certify the new alias digest")
	require.Nil(t, idx.appliedResolution.Load())

	res, err = idx.Index(root)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.ResolutionWriteRefused)
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, store, "pages/index.ts", "run"))
	digest, err = store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, digest)
	require.NotEqual(t, oldDigest, digest)
}

func TestTSConfigPathAlias_RefusedIncrementalResolveWriteIsNotCertified(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	oldDigest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, oldDigest)

	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	restoreTimeout := store.SetBusyRetryTimeoutForTest(40 * time.Millisecond)
	defer restoreTimeout()
	contended := &gateHoldingReindexStore{Store: store}
	idx.resolver.SetGraph(contended)
	_, err = idx.IncrementalReindexPaths(root, []string{configPath})
	idx.resolver.SetGraph(store)
	require.ErrorIs(t, err, resolver.ErrReindexWriteRefused)
	require.Equal(t, int32(1), contended.dropped.Load())
	require.Equal(t, "unresolved::useRedirect", callTargetForName(t, store, "pages/index.ts", "run"))
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Empty(t, digest, "a refused incremental rebind write must not certify the new alias digest")
	require.Nil(t, idx.appliedResolution.Load())

	_, err = idx.IncrementalReindexPaths(root, []string{configPath})
	require.NoError(t, err)
	require.Equal(t, "new/auth.ts::useRedirect", callTargetForName(t, store, "pages/index.ts", "run"))
	digest, err = store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, digest)
	require.NotEqual(t, oldDigest, digest)
}

func TestTSConfigPathAlias_RefusedDeferredSharedResolveWriteIsNotCertified(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	entry := config.RepoEntry{Path: root, Name: "repo"}
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{entry}}
	gc.SetConfigPath(configFile)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(configFile)
	require.NoError(t, err)
	seed, store := newSQLiteIndexer(t)
	invalidateResolutionInputs(root)
	mi := NewMultiIndexer(store, seed.registry, search.NewNull(), cm, zap.NewNop())
	_, err = mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	require.Equal(t, "repo/old/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))

	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	idx := mi.GetIndexer("repo")
	idx.SetDeferResolve(true)
	_, err = idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)

	restoreTimeout := store.SetBusyRetryTimeoutForTest(40 * time.Millisecond)
	defer restoreTimeout()
	contended := &gateHoldingReindexStore{Store: store}
	mi.graph = contended
	err = mi.RunPreEnrichResolve(t.Context(), nil, nil)
	mi.graph = store
	require.ErrorIs(t, err, resolver.ErrReindexWriteRefused)
	require.Equal(t, int32(1), contended.dropped.Load())
	require.Equal(t, "unresolved::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
	digest, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.Empty(t, digest, "a refused shared resolve write must not certify the deferred alias policy")
	idx.resolutionMu.Lock()
	require.NotNil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()

	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
	digest, err = store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.NotEmpty(t, digest)
	idx.resolutionMu.Lock()
	defer idx.resolutionMu.Unlock()
	require.Nil(t, idx.warmResolution)
}

// deferredAliasWarmup tracks the alias fixture with a second caller, points
// the alias at new/* and leaves the full index's shared resolve pending, as
// daemon warmup does.
func deferredAliasWarmup(t *testing.T) (string, string, *MultiIndexer, *Indexer, *store_sqlite.Store) {
	t.Helper()
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	writeFileMk(t, filepath.Join(root, "pages/other.ts"), "import { useRedirect } from '~/auth'\nexport function other() { return useRedirect() }\n")
	entry := config.RepoEntry{Path: root, Name: "repo"}
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{entry}}
	gc.SetConfigPath(configFile)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(configFile)
	require.NoError(t, err)
	seed, store := newSQLiteIndexer(t)
	invalidateResolutionInputs(root)
	mi := NewMultiIndexer(store, seed.registry, search.NewNull(), cm, zap.NewNop())
	_, err = mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)

	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	idx := mi.GetIndexer("repo")
	idx.SetDeferResolve(true)
	_, err = idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	idx.SetDeferResolve(false)
	idx.resolutionMu.Lock()
	require.NotNil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()
	return root, configPath, mi, idx, store
}

// A save that overtakes deferred warmup restages only itself. No shared
// resolve has picked warmup up yet, so the save certifies; warmup keeps its
// inputs and certifies them again once its shared resolve finishes.
func TestTSConfigPathAlias_SaveOvertakingDeferredWarmupRestagesOnlyItself(t *testing.T) {
	root, _, mi, idx, store := deferredAliasWarmup(t)

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	result, err := idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount, "a save overtaking warmup must restage only itself")
	certified, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.NotEmpty(t, certified, "no shared resolve claimed warmup, so the save certifies")
	idx.resolutionMu.Lock()
	require.NotNil(t, idx.warmResolution, "the save must keep warmup's inputs pending")
	idx.resolutionMu.Unlock()
	require.NotNil(t, idx.activeResolution.Load(), "pending warmup keeps its inputs pinned")

	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
	require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/other.ts", "other"))
	digest, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.Equal(t, certified, digest, "warmup must still certify its inputs")
	idx.resolutionMu.Lock()
	require.Nil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()
	require.Nil(t, idx.activeResolution.Load())

	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { return useRedirect() }\n")
	result, err = idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount)
}

// A shared resolve that outlives the save overtaking its warmup certifies,
// and binds against the inputs it certifies whatever the checkout holds by
// then. The edit it did not see still rebinds every caller afterwards.
func TestTSConfigPathAlias_OvertakenWarmupResolvesAgainstCertifiedInputs(t *testing.T) {
	root, configPath, mi, idx, store := deferredAliasWarmup(t)

	// Stand in for a shared resolve that has started and not bound yet.
	mi.warmResolutionPasses(nil)
	idx.resolutionMu.Lock()
	certified := idx.warmResolution.inputs.digest
	idx.resolutionMu.Unlock()

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	result, err := idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount)
	digest, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.Empty(t, digest, "the running shared resolve certifies, not the save")

	// The checkout moves on before the resolve binds: another build of it picks
	// the edit up, ahead of this repository's watcher batch.
	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["old/*"]}}}`)
	_, err = checkoutResolutionInputs(root, nil, []string{configPath})
	require.NoError(t, err)
	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/other.ts", "other"))
	digest, err = store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.Equal(t, certified, digest)
	idx.resolutionMu.Lock()
	require.Nil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()
	require.Nil(t, idx.activeResolution.Load())

	_, err = idx.IncrementalReindexPaths(root, []string{configPath})
	require.NoError(t, err)
	require.Equal(t, "repo/old/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
	require.Equal(t, "repo/old/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/other.ts", "other"))
	digest, err = store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.NotEmpty(t, digest)
	require.NotEqual(t, certified, digest)
}

// A shared resolve that finishes while an overtaking mutation still runs
// leaves the certificate to that mutation.
func TestTSConfigPathAlias_WarmupResolvedDuringOvertakingSaveCertifiesAfterIt(t *testing.T) {
	root, _, mi, idx, store := deferredAliasWarmup(t)

	// Stand in for a save that has refreshed its inputs and not finished yet.
	idx.resolutionMu.Lock()
	idx.warmResolution.overtaken = true
	idx.resolutionMu.Unlock()
	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/other.ts", "other"))
	digest, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.Empty(t, digest, "warmup must not certify under a running mutation")
	idx.resolutionMu.Lock()
	require.NotNil(t, idx.warmResolution)
	require.True(t, idx.warmResolution.resolved)
	idx.resolutionMu.Unlock()

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	result, err := idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount)
	digest, err = store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.NotEmpty(t, digest, "the save finishing last certifies")
	idx.resolutionMu.Lock()
	require.Nil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()
}

// A shared resolve that fails does not undo one that already completed under
// the overtaking mutation: the save still restages only itself and certifies.
func TestTSConfigPathAlias_FailedResolveKeepsCompletedOvertakenWarmup(t *testing.T) {
	root, _, mi, idx, store := deferredAliasWarmup(t)

	// Stand in for a save that has refreshed its inputs and not finished yet.
	idx.resolutionMu.Lock()
	idx.warmResolution.overtaken = true
	idx.resolutionMu.Unlock()
	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	errResolve := errors.New("injected pending page failure")
	mi.graph = failingResolveStore{Store: store, err: errResolve}
	require.ErrorIs(t, mi.RunPreEnrichResolve(t.Context(), nil, nil), errResolve)
	mi.graph = store

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	result, err := idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount)
	digest, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.NotEmpty(t, digest)
	idx.resolutionMu.Lock()
	require.Nil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()
}

// A save cannot wait on a warmup whose shared resolve failed. It rebinds
// every caller itself and certifies, as after a restart.
func TestTSConfigPathAlias_SaveAfterFailedWarmupResolveRebindsCallers(t *testing.T) {
	root, _, mi, idx, store := deferredAliasWarmup(t)

	errResolve := errors.New("injected pending page failure")
	mi.graph = failingResolveStore{Store: store, err: errResolve}
	require.ErrorIs(t, mi.RunPreEnrichResolve(t.Context(), nil, nil), errResolve)
	mi.graph = store

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	_, err := idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/other.ts", "other"))
	digest, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.NotEmpty(t, digest)
	idx.resolutionMu.Lock()
	require.Nil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()
}

// A config edit that overtakes deferred warmup still rebinds every caller and
// certifies the edited inputs: warmup cannot certify the ones it started with.
func TestTSConfigPathAlias_ConfigEditOvertakingDeferredWarmupRebindsCallers(t *testing.T) {
	root, configPath, mi, idx, store := deferredAliasWarmup(t)

	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["old/*"]}}}`)
	_, err := idx.IncrementalReindexPaths(root, []string{configPath})
	require.NoError(t, err)
	require.Equal(t, "repo/old/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
	require.Equal(t, "repo/old/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/other.ts", "other"))
	certified, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.NotEmpty(t, certified)
	idx.resolutionMu.Lock()
	require.Nil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()

	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	require.Equal(t, "repo/old/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/other.ts", "other"))
	digest, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.Equal(t, certified, digest)
}

// warmRestartReconcile stands in for a daemon restart: a new MultiIndexer over
// the same store reconciles the repository, in warmup's deferred batch, against
// the mtimes the old one recorded. The old one finishes warmup's deferred
// passes first; a restart that finds them owed re-tracks the repository. The
// caller ends the batch.
func warmRestartReconcile(t *testing.T, root string, mi *MultiIndexer, store *store_sqlite.Store) (*MultiIndexer, *IndexResult) {
	t.Helper()
	mi.RunDeferredPassesAllResult(t.Context())
	prior := mi.FileMtimes("repo")
	require.NoError(t, mi.Close(t.Context()))
	invalidateResolutionInputs(root)
	restarted := NewMultiIndexer(store, mi.registry, search.NewNull(), mi.configMgr, zap.NewNop())
	restarted.BeginParallelBatch()
	result, err := restarted.ReconcileRepoCtx(t.Context(), config.RepoEntry{Path: root, Name: "repo"}, prior)
	require.NoError(t, err)
	require.False(t, result.FullRetrack, "fixture must stay on the incremental warm route")
	return restarted, result
}

// Whichever of the overtaking save and warmup's shared resolve finishes last
// writes the certificate. A restart finds it and restages nothing.
func TestTSConfigPathAlias_WarmRestartAfterOvertakenWarmupRestagesNothing(t *testing.T) {
	overtake := func(t *testing.T, root string, idx *Indexer) {
		t.Helper()
		caller := filepath.Join(root, "pages/index.ts")
		bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
		result, err := idx.IncrementalReindexPaths(root, []string{caller})
		require.NoError(t, err)
		require.Equal(t, 1, result.StaleFileCount)
	}
	for name, finish := range map[string]func(*testing.T, string, *MultiIndexer, *Indexer){
		"save certifies, warmup resolves after it": func(t *testing.T, root string, mi *MultiIndexer, idx *Indexer) {
			overtake(t, root, idx)
			require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
		},
		"running shared resolve certifies": func(t *testing.T, root string, mi *MultiIndexer, idx *Indexer) {
			mi.warmResolutionPasses(nil)
			overtake(t, root, idx)
			require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
		},
		"save finishing last certifies": func(t *testing.T, root string, mi *MultiIndexer, idx *Indexer) {
			idx.resolutionMu.Lock()
			idx.warmResolution.overtaken = true
			idx.resolutionMu.Unlock()
			require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
			overtake(t, root, idx)
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, _, mi, idx, store := deferredAliasWarmup(t)
			finish(t, root, mi, idx)
			certified, err := store.TSAliasDigest("repo")
			require.NoError(t, err)
			require.NotEmpty(t, certified)
			require.False(t, idx.warmupPending())

			restarted, result := warmRestartReconcile(t, root, mi, store)
			defer restarted.ResetBatch()
			require.Zero(t, result.StaleFileCount, "a restart after an overtaken warmup must restage nothing")
			require.Zero(t, result.DeletedFileCount)
			require.False(t, restarted.GetIndexer("repo").warmupPending())
			require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
			require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/other.ts", "other"))
			digest, err := store.TSAliasDigest("repo")
			require.NoError(t, err)
			require.Equal(t, certified, digest)
		})
	}
}

// A warm pass that replaces a pending one takes over what the shared resolve
// still owes it: a deferred full build keeps the whole graph owed, and an
// exact frontier is merged into the new one. A reconcile builds its own
// Indexer, so the second pass is finished directly here.
func TestTSConfigPathAlias_WarmPassCarriesPendingFrontier(t *testing.T) {
	pending := func(t *testing.T, idx *Indexer) resolutionCompletion {
		t.Helper()
		idx.resolutionMu.Lock()
		defer idx.resolutionMu.Unlock()
		require.NotNil(t, idx.warmResolution)
		return *idx.warmResolution
	}
	finishWarm := func(t *testing.T, idx *Indexer, frontier ...string) {
		t.Helper()
		require.NoError(t, idx.finishResolutionPass(resolutionCompletion{
			inputs: pending(t, idx).inputs, success: true, warm: true, frontier: frontier,
		}))
	}
	requireBound := func(t *testing.T, mi *MultiIndexer, store *store_sqlite.Store) {
		t.Helper()
		require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
		require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/other.ts", "other"))
		digest, err := store.TSAliasDigest("repo")
		require.NoError(t, err)
		require.NotEmpty(t, digest)
		require.False(t, mi.GetIndexer("repo").warmupPending())
	}

	t.Run("deferred full build stays whole", func(t *testing.T) {
		_, _, mi, idx, store := deferredAliasWarmup(t)
		finishWarm(t, idx, "repo/pages/other.ts")
		require.Nil(t, pending(t, idx).frontier, "the full build's resolve is still owed")

		require.NoError(t, mi.RunPreEnrichResolveFiles(t.Context(), nil, nil))
		requireBound(t, mi, store)
	})

	t.Run("exact frontiers merge", func(t *testing.T) {
		root, _, mi, _, store := deferredAliasWarmup(t)
		require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
		bumpMtime(t, filepath.Join(root, "pages/index.ts"), "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
		restarted, result := warmRestartReconcile(t, root, mi, store)
		defer restarted.ResetBatch()
		require.Equal(t, 1, result.StaleFileCount)
		idx := restarted.GetIndexer("repo")
		require.Equal(t, []string{"repo/pages/index.ts"}, pending(t, idx).frontier)

		finishWarm(t, idx, "repo/pages/other.ts")
		require.Equal(t, []string{"repo/pages/index.ts", "repo/pages/other.ts"}, pending(t, idx).frontier)

		require.NoError(t, restarted.RunPreEnrichResolveFiles(t.Context(), nil, nil))
		requireBound(t, restarted, store)
	})
}

func TestTSConfigPathAlias_TrackRepoPublishesMetadataOnRefusedFullResolveWrite(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	root := t.TempDir()
	aliasRebindFixture(t, root)
	entry := config.RepoEntry{Path: root, Name: "repo"}
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{entry}}
	gc.SetConfigPath(configFile)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(configFile)
	require.NoError(t, err)
	seed, store := newSQLiteIndexer(t)
	restoreTimeout := store.SetBusyRetryTimeoutForTest(40 * time.Millisecond)
	defer restoreTimeout()
	contended := &gateHoldingReindexStore{Store: store}
	invalidateResolutionInputs(root)
	mi := NewMultiIndexer(contended, seed.registry, search.NewNull(), cm, zap.NewNop())

	res, err := mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err, "TrackRepoCtx must complete and publish metadata when resolution hits a refused write")
	require.NotNil(t, res)
	require.True(t, res.ResolutionWriteRefused)
	require.Equal(t, int32(1), contended.dropped.Load())
	digest, err := store.TSAliasDigest("repo")
	require.NoError(t, err)
	require.Empty(t, digest, "alias digest must be withheld when a full resolve write was refused")
	meta := mi.GetMetadata("repo")
	require.NotNil(t, meta, "RepoMetadata must be published on refused resolve write")
	require.Positive(t, meta.FileCount)
	require.NotEmpty(t, mi.FileMtimes("repo"), "FileMtimes must be published on refused resolve write")
}

func TestTSConfigPathAlias_FullIndexFailedTSFileDoesNotWidenLaterSaves(t *testing.T) {
	root := t.TempDir()
	aliasRebindFixture(t, root)
	locked := filepath.Join(root, "pages/locked.ts")
	writeFileMk(t, locked, "import { useRedirect } from '~/auth'\nexport function other() { return useRedirect() }\n")
	restore := denyFileRead(t, locked)

	idx, store := newSQLiteIndexer(t)
	result, err := idx.Index(root)
	require.NoError(t, err)
	require.Contains(t, result.FailedFiles, locked)
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, store, "pages/index.ts", "run"))
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, digest, "retryable file failure during full index must still certify the alias policy")

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	result, err = idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount, "a save must restage only itself")

	restore()
	_, err = idx.IncrementalReindexPaths(root, []string{locked})
	require.NoError(t, err)
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, store, "pages/locked.ts", "other"))
}

func TestTSConfigPathAlias_FullIndexFailedGoFileInMixedRepoDoesNotWidenLaterSaves(t *testing.T) {
	root := t.TempDir()
	aliasRebindFixture(t, root)
	lockedGo := filepath.Join(root, "broken.go")
	writeFileMk(t, lockedGo, "package p\nfunc Helper() {}\n")
	restore := denyFileRead(t, lockedGo)

	idx, store := newSQLiteIndexer(t)
	result, err := idx.Index(root)
	require.NoError(t, err)
	require.Contains(t, result.FailedFiles, lockedGo)
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, store, "pages/index.ts", "run"))
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, digest, "a retryable non-JS/TS file failure during full index must still certify the alias policy")

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	result, err = idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount, "a save must restage only itself")

	restore()
	_, err = idx.IncrementalReindexPaths(root, []string{lockedGo})
	require.NoError(t, err)
	require.NotEmpty(t, fnNodeID(t, store, "broken.go", "Helper"))
}

func TestTSConfigPathAlias_UnreadableSubdirStillCertifies(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions do not force a read error on Windows or as root")
	}
	root := t.TempDir()
	aliasRebindFixture(t, root)
	writeFileMk(t, filepath.Join(root, "pages/second.ts"), "import { useRedirect } from '~/auth'\nexport function run2() { return useRedirect() }\n")
	writeFileMk(t, filepath.Join(root, "pages/third.ts"), "import { useRedirect } from '~/auth'\nexport function run3() { return useRedirect() }\n")
	volDir := filepath.Join(root, "volume-data")
	writeFileMk(t, filepath.Join(volDir, "opaque.dat"), "container data\n")
	require.NoError(t, os.Chmod(volDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(volDir, 0o755) })

	idx, store := newSQLiteIndexer(t)
	result, err := idx.Index(root)
	require.NoError(t, err)
	require.Contains(t, result.FailedFiles, volDir)
	rows, err := store.FileIndexFailuresForRepo(idx.repoPrefix)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "volume-data", rows[0].Path)
	require.Equal(t, "old/auth.ts::useRedirect", callTargetForName(t, store, "pages/index.ts", "run"))
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, digest, "an unreadable subdirectory recorded in the failure ledger must still certify the alias policy")

	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	result, err = idx.IncrementalReindexPaths(root, []string{caller})
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount, "a save after an unreadable subdirectory must restage only itself")
}

func TestTSConfigPathAlias_UnreadableRootDoesNotCertify(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions do not force a read error on Windows or as root")
	}
	repoRoot := filepath.Join(t.TempDir(), "repo")
	aliasRebindFixture(t, repoRoot)

	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(repoRoot)
	require.NoError(t, err)
	wantDigest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, wantDigest)

	require.NoError(t, os.Chmod(repoRoot, 0o000))
	restore := func() { _ = os.Chmod(repoRoot, 0o755) }
	t.Cleanup(restore)

	result, err := idx.Index(repoRoot)
	require.NoError(t, err)
	require.Contains(t, result.FailedFiles, repoRoot)
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Empty(t, digest, "an unreadable repository root must not certify an empty alias policy")

	restore()
	result, err = idx.Index(repoRoot)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	digest, err = store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Equal(t, wantDigest, digest)
}

func TestTSConfigPathAlias_UnledgeredFullIndexErrorDoesNotCertify(t *testing.T) {
	root, err := filepath.Abs(t.TempDir())
	require.NoError(t, err)
	aliasRebindFixture(t, root)
	idx, store := newSQLiteIndexer(t)
	idx.storeRootPath(root)
	idx.loadFileIndexFailures()

	unledgered := filepath.Join(root, "pages/missing-from-ledger.ts")
	inputs, err := idx.refreshResolutionInputsFor(root, true, root)
	require.NoError(t, err)
	require.False(t, inputs.inert())
	defer idx.activeResolution.Store(nil)

	finishFull := func(res *IndexResult) error {
		return idx.finishResolutionPass(resolutionCompletion{
			inputs:                inputs,
			success:               (len(res.Errors) == 0 && len(res.FailedFiles) == 0) || res.failuresRetryable,
			alwaysSuppressRefusal: true,
		})
	}

	emptyPathRes := &IndexResult{
		Errors: []IndexError{{Error: "walk failed without path"}},
	}
	require.False(t, idx.fullIndexFailuresSafelyRetryable(emptyPathRes))
	emptyPathRes.failuresRetryable = idx.fullIndexFailuresSafelyRetryable(emptyPathRes)
	require.NoError(t, finishFull(emptyPathRes))
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Empty(t, digest, "an unattributed full-index error must not certify the alias digest")

	unledgeredRes := &IndexResult{
		Errors: []IndexError{{FilePath: unledgered, Error: "permission denied"}},
	}
	require.False(t, idx.fullIndexFailuresSafelyRetryable(unledgeredRes))
	unledgeredRes.failuresRetryable = idx.fullIndexFailuresSafelyRetryable(unledgeredRes)
	require.NoError(t, finishFull(unledgeredRes))
	digest, err = store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.Empty(t, digest, "a full-index error absent from the persisted failure ledger must not certify")

	idx.noteFileIndexFailure(unledgered, errors.New("permission denied"))
	idx.flushFileIndexFailures()
	ledgeredRes := &IndexResult{
		FailedFiles: []string{unledgered},
		Errors:      []IndexError{{FilePath: unledgered, Error: "permission denied"}},
	}
	require.True(t, idx.fullIndexFailuresSafelyRetryable(ledgeredRes))
	ledgeredRes.failuresRetryable = idx.fullIndexFailuresSafelyRetryable(ledgeredRes)
	require.NoError(t, finishFull(ledgeredRes))
	digest, err = store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, digest)
}

func TestIndexerResolveAllRunsDerivedPassesOnRefusedWrite(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "iface.go"), `package p
type Runner interface {
	Run()
}
type Worker struct{}
func (Worker) Run() {}
func invoke() { missingHelper() }
func missingHelper() {}
`)
	idx, store := newSQLiteIndexer(t)
	idx.SetDeferResolve(true)
	_, err := idx.Index(root)
	require.NoError(t, err)
	idx.SetDeferResolve(false)

	restoreTimeout := store.SetBusyRetryTimeoutForTest(40 * time.Millisecond)
	defer restoreTimeout()
	contended := &gateHoldingReindexStore{Store: store}
	idx.resolver.SetGraph(contended)
	err = idx.resolveAll()
	idx.resolver.SetGraph(store)
	require.ErrorIs(t, err, resolver.ErrReindexWriteRefused)
	require.Equal(t, int32(1), contended.dropped.Load())

	var sawImplements bool
	for e := range store.EdgesByKind(graph.EdgeImplements) {
		if e.From == "iface.go::Worker" && e.To == "iface.go::Runner" {
			sawImplements = true
			break
		}
	}
	require.True(t, sawImplements, "derived InferImplements pass must still run when ResolveAllContext returns ErrReindexWriteRefused")
}

func TestMultiIndexerRunPreEnrichResolveAbortsOnMasterRefusalAndWithholdsCertification(t *testing.T) {
	appRoot := t.TempDir()
	libRoot := t.TempDir()
	configPath := aliasRebindFixture(t, appRoot)
	writeFileMk(t, filepath.Join(libRoot, "lib.ts"), "export function sharedHelper() { return 42 }\n")

	appEntry := config.RepoEntry{Path: appRoot, Name: "app", Workspace: "ws"}
	libEntry := config.RepoEntry{Path: libRoot, Name: "lib", Workspace: "ws"}
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{appEntry, libEntry}}
	gc.SetConfigPath(configFile)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(configFile)
	require.NoError(t, err)

	seed, store := newSQLiteIndexer(t)
	invalidateResolutionInputs(appRoot)
	invalidateResolutionInputs(libRoot)
	mi := NewMultiIndexer(store, seed.registry, search.NewNull(), cm, zap.NewNop())
	_, err = mi.TrackRepoCtx(t.Context(), libEntry)
	require.NoError(t, err)
	_, err = mi.TrackRepoCtx(t.Context(), appEntry)
	require.NoError(t, err)

	// Trigger a deferred alias pass in app that also adds a cross-repo unresolved call.
	writeFileMk(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	idx := mi.GetIndexer("app")
	idx.SetDeferResolve(true)
	_, err = idx.IndexCtx(t.Context(), appRoot)
	require.NoError(t, err)

	// Add a legacy node without WorkspaceID to prove BackfillWorkspaceSlugs is
	// skipped on master refusal, plus a cross-repo call edge that only
	// CrossRepoResolver resolves.
	store.AddBatch([]*graph.Node{
		{ID: "app/legacy.ts", Kind: graph.KindFile, Name: "legacy.ts", FilePath: "app/legacy.ts", RepoPrefix: "app", Language: "typescript"},
		{ID: "app/legacy.ts::caller", Kind: graph.KindFunction, Name: "caller", FilePath: "app/legacy.ts", RepoPrefix: "app", Language: "typescript"},
	}, []*graph.Edge{
		{From: "app/legacy.ts", To: "lib/lib.ts", Kind: graph.EdgeImports, FilePath: "app/legacy.ts", Line: 1, CrossRepo: true},
		{From: "app/legacy.ts::caller", To: "unresolved::sharedHelper", Kind: graph.EdgeCalls, FilePath: "app/legacy.ts", Line: 2},
	})

	restoreTimeout := store.SetBusyRetryTimeoutForTest(40 * time.Millisecond)
	defer restoreTimeout()
	contended := &gateHoldingReindexStore{Store: store}
	mi.graph = contended
	err = mi.RunPreEnrichResolve(t.Context(), nil, nil)
	mi.graph = store

	require.ErrorIs(t, err, resolver.ErrReindexWriteRefused)
	require.Equal(t, int32(1), contended.dropped.Load())

	legacy := store.GetNode("app/legacy.ts")
	require.NotNil(t, legacy)
	require.Empty(t, legacy.WorkspaceID, "BackfillWorkspaceSlugs must not run after master ErrReindexWriteRefused")

	callerEdges := store.GetOutEdges("app/legacy.ts::caller")
	require.Len(t, callerEdges, 1)
	require.Equal(t, "unresolved::sharedHelper", callerEdges[0].To, "CrossRepoResolver must not run after master ErrReindexWriteRefused")

	digest, err := store.TSAliasDigest("app")
	require.NoError(t, err)
	require.Empty(t, digest, "deferred alias certification must be withheld on master refusal")
	idx.resolutionMu.Lock()
	require.NotNil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()

	// Retry without contention completes master, backfill, cross-repo, and certification.
	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	legacy = store.GetNode("app/legacy.ts")
	require.NotNil(t, legacy)
	require.Equal(t, "ws", legacy.WorkspaceID)
	var sawCrossBound bool
	for _, e := range store.GetOutEdges("app/legacy.ts::caller") {
		if e.Kind == graph.EdgeCalls && e.To == "lib/lib.ts::sharedHelper" {
			sawCrossBound = true
		}
	}
	require.True(t, sawCrossBound)
	require.Equal(t, "app/new/auth.ts::useRedirect", callTargetForName(t, store, "app/pages/index.ts", "run"))
	digest, err = store.TSAliasDigest("app")
	require.NoError(t, err)
	require.NotEmpty(t, digest)
	idx.resolutionMu.Lock()
	require.Nil(t, idx.warmResolution)
	idx.resolutionMu.Unlock()
}
