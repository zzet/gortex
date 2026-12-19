//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// fenceGateRepo is an indexed TS repository with an alias-bound consumer, a
// small file that always stages, and two comment-padded files that route to
// the per-file fallback once the size cap is lowered below them.
type fenceGateRepo struct {
	root, provider, small, big1, big2 string
	idx                               *Indexer
	store                             *store_sqlite.Store
	certified                         string
}

const fenceGateCap = 512

func paddedTS(body string) string {
	return "// " + strings.Repeat("padding ", fenceGateCap/8) + "\n" + body
}

func newFenceGateRepo(t *testing.T) *fenceGateRepo {
	t.Helper()
	r := &fenceGateRepo{root: t.TempDir()}
	writeFileMk(t, filepath.Join(r.root, "tsconfig.base.json"), parityTSConfigBase)
	writeFileMk(t, filepath.Join(r.root, "tsconfig.json"), parityTSConfig)
	r.provider = filepath.Join(r.root, "src", "provider.ts")
	writeFileMk(t, r.provider, parityProviderBase)
	writeFileMk(t, filepath.Join(r.root, "src", "consumer.ts"), parityConsumer)
	r.small = filepath.Join(r.root, "src", "small.ts")
	writeFileMk(t, r.small, "export function SmallOne(): number { return 1; }\n")
	r.big1 = filepath.Join(r.root, "src", "big1.ts")
	writeFileMk(t, r.big1, paddedTS("export function BigOne(): number { return 1; }\n"))
	r.big2 = filepath.Join(r.root, "src", "big2.ts")
	writeFileMk(t, r.big2, paddedTS("export function BigTwo(): number { return 2; }\n"))

	r.idx, r.store = newSQLiteIndexer(t)
	_, err := r.idx.Index(r.root)
	require.NoError(t, err)
	r.certified, err = r.store.TSAliasDigest("")
	require.NoError(t, err)
	require.NotEmpty(t, r.certified)
	return r
}

// refuseFence refuses every standalone fence write (an empty digest) and
// counts the attempts; certificates still land.
func (r *fenceGateRepo) refuseFence(t *testing.T, refusal error) (*atomic.Int32, func()) {
	t.Helper()
	var calls atomic.Int32
	restore := r.store.SetAliasDigestWriteHookForTest(func(_, digest string) error {
		if digest != "" {
			return nil
		}
		calls.Add(1)
		return refusal
	})
	t.Cleanup(restore)
	return &calls, restore
}

func (r *fenceGateRepo) save(paths ...string) error {
	_, err := r.idx.incrementalWatcherPaths(r.root, paths, incrementalPathMode{detectDeletions: true, forceExplicitFiles: true})
	return err
}

func (r *fenceGateRepo) mtimes(t *testing.T) map[string]int64 {
	t.Helper()
	m, err := r.store.FileMtimes("")
	require.NoError(t, err)
	return m
}

// A refused deferred fence stops the batch before its first binding write
// at every gate, without a retry pass that would meet the same refusal, and
// leaves the graph, the mtimes and the certificate as they were; the next
// save after the refusal clears heals.
func TestDeferredFence_GateRefusalsStopBeforeBindingWrites(t *testing.T) {
	refusal := errors.New("injected fence refusal")

	t.Run("gate1_deletion", func(t *testing.T) {
		r := newFenceGateRepo(t)
		calls, restore := r.refuseFence(t, refusal)
		require.NoError(t, os.Remove(r.provider))
		err := r.save(r.provider)
		require.ErrorIs(t, err, refusal)
		require.Equal(t, int32(1), calls.Load(), "one fence attempt, no retry pass")
		g := r.idx.Graph()
		require.NotNil(t, g.GetNode("src/provider.ts::Example"), "the deletion was not evicted")
		require.True(t, callsTarget(t, g, "src/consumer.ts", "Use", "src/provider.ts::Example"), "the consumer was not restubbed")
		requireAliasDigest(t, r.store, r.certified, "the refused fence changed nothing")

		restore()
		require.NoError(t, r.save(r.provider))
		require.Nil(t, g.GetNode("src/provider.ts::Example"), "the retried deletion evicts")
		require.False(t, callsTarget(t, g, "src/consumer.ts", "Use", "src/provider.ts::Example"), "the consumer no longer binds the deleted export")
		requireAliasDigest(t, r.store, r.certified, "certified after the retried deletion")
	})

	t.Run("gate2_staged_with_fallback", func(t *testing.T) {
		r := newFenceGateRepo(t)
		r.idx.config.MaxFileSize = fenceGateCap
		fenceCalls, _ := r.refuseFence(t, refusal)
		var evictRefusals atomic.Int32
		restoreEvict := r.store.SetEvictWriteHookForTest(func(fenced bool) error {
			if !fenced {
				return nil
			}
			evictRefusals.Add(1)
			return refusal
		})
		t.Cleanup(restoreEvict)
		before := r.mtimes(t)
		advanceMtimeWrite(t, r.small, "export function SmallOne(): number { return 1; }\nexport function SmallTwo(): number { return 2; }\n")
		advanceMtimeWrite(t, r.big1, paddedTS("export function BigOne(): number { return 1; }\nexport function BigOneB(): number { return 3; }\n"))
		err := r.save(r.small, r.big1)
		require.ErrorIs(t, err, refusal)
		require.Equal(t, int32(1), evictRefusals.Load(), "one folded eviction, no retry pass")
		require.Zero(t, fenceCalls.Load(), "the fallback never ran after the staged files were refused")
		g := r.idx.Graph()
		require.Nil(t, g.GetNode("src/small.ts::SmallTwo"))
		require.Nil(t, g.GetNode("src/big1.ts::BigOneB"))
		require.NotNil(t, g.GetNode("src/big1.ts::BigOne"))
		after := r.mtimes(t)
		require.Equal(t, before["src/small.ts"], after["src/small.ts"])
		require.Equal(t, before["src/big1.ts"], after["src/big1.ts"])
		requireAliasDigest(t, r.store, r.certified, "the refused fold changed nothing")

		restoreEvict()
		r.idx.config.MaxFileSize = 0
		_, restoreFence := r.refuseFence(t, nil)
		restoreFence()
		require.NoError(t, r.save(r.small, r.big1))
		require.NotNil(t, g.GetNode("src/small.ts::SmallTwo"))
		require.NotNil(t, g.GetNode("src/big1.ts::BigOneB"))
		requireAliasDigest(t, r.store, r.certified, "certified after the retry")
	})

	t.Run("gate3_fallback_only", func(t *testing.T) {
		r := newFenceGateRepo(t)
		r.idx.config.MaxFileSize = fenceGateCap
		calls, restore := r.refuseFence(t, refusal)
		before := r.mtimes(t)
		advanceMtimeWrite(t, r.big1, paddedTS("export function BigOne(): number { return 1; }\nexport function BigOneB(): number { return 3; }\n"))
		advanceMtimeWrite(t, r.big2, paddedTS("export function BigTwo(): number { return 2; }\nexport function BigTwoB(): number { return 4; }\n"))
		err := r.save(r.big1, r.big2)
		require.ErrorIs(t, err, refusal)
		require.Equal(t, int32(1), calls.Load(), "the first fallback's fence stops the chunk; no later fallback or retry pass tries again")
		g := r.idx.Graph()
		for _, id := range []string{"src/big1.ts::BigOne", "src/big2.ts::BigTwo"} {
			require.NotNil(t, g.GetNode(id), "%s survives", id)
		}
		for _, id := range []string{"src/big1.ts::BigOneB", "src/big2.ts::BigTwoB"} {
			require.Nil(t, g.GetNode(id), "%s did not land", id)
		}
		after := r.mtimes(t)
		require.Equal(t, before["src/big1.ts"], after["src/big1.ts"])
		require.Equal(t, before["src/big2.ts"], after["src/big2.ts"])
		requireAliasDigest(t, r.store, r.certified, "the refused fence changed nothing")

		restore()
		r.idx.config.MaxFileSize = 0
		require.NoError(t, r.save(r.big1, r.big2))
		require.NotNil(t, g.GetNode("src/big1.ts::BigOneB"))
		require.NotNil(t, g.GetNode("src/big2.ts::BigTwoB"))
		requireAliasDigest(t, r.store, r.certified, "certified after the retry")
	})
}

const (
	carriedLib    = "export function helper(): number { return 1; }\n"
	carriedCaller = "import { helper } from '@/lib'\nexport function run(): number { return helper(); }\n"
)

// writeCarriedRetryRepo seeds a TS repo whose caller binds helper through
// the tsconfig alias and returns the caller's path.
func writeCarriedRetryRepo(t *testing.T, root string) string {
	t.Helper()
	writeFileMk(t, filepath.Join(root, "tsconfig.base.json"), parityTSConfigBase)
	writeFileMk(t, filepath.Join(root, "tsconfig.json"), `{"extends":"./tsconfig.base.json","compilerOptions":{"paths":{"@/*":["src/*"]}}}`)
	writeFileMk(t, filepath.Join(root, "src", "lib.ts"), carriedLib)
	caller := filepath.Join(root, "src", "caller.ts")
	writeFileMk(t, caller, carriedCaller)
	return caller
}

// parkCarriedCall re-parks the caller's bound call in the store and queues
// a resolution retry for it, leaving the certificate and the applied inputs
// in place: the worst case an inert save has to fence for.
func parkCarriedCall(t *testing.T, idx *Indexer, store *store_sqlite.Store, callerFile string) {
	t.Helper()
	var call *graph.Edge
	for _, e := range store.GetOutEdges(fnNodeID(t, store, callerFile, "run")) {
		if e.Kind == graph.EdgeCalls {
			call = e
		}
	}
	require.NotNil(t, call)
	prev := call.To
	call.To = "unresolved::helper"
	require.True(t, store.ReindexEdgesApplied([]graph.EdgeReindex{{Edge: call, OldTo: prev}}))
	idx.recordPendingResolutionRetry([]string{callerFile}, false, DerivedInvalidationPlan{Files: []string{callerFile}})
	digest, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, digest, "the certificate is still in place")
	require.NotNil(t, idx.appliedResolution.Load(), "the applied inputs are still claimed")
}

// observeResolveFence records, at each resolve catch-up, whether the stored
// digest was cleared and the applied inputs released.
func observeResolveFence(t *testing.T, idx *Indexer, store *store_sqlite.Store) func() (runs int, fenced bool) {
	t.Helper()
	var runs, unfenced atomic.Int32
	idx.incrementalCatchupHook = func(kind string, _ []string) {
		if kind != "resolve" {
			return
		}
		runs.Add(1)
		digest, err := store.TSAliasDigest(idx.repoPrefix)
		if err != nil || digest != "" || idx.appliedResolution.Load() != nil {
			unfenced.Add(1)
		}
	}
	return func() (int, bool) { return int(runs.Load()), unfenced.Load() == 0 }
}

// An inert JS/TS save (same bytes, new mtime) passes no structural gate, yet
// a carried resolution retry rebinds a TS caller: Gate 4 fences before that
// catch-up resolves, the caller heals and the inputs are re-certified
// without rewriting the inputs record. Refused, the fence skips the catch-up
// and keeps the retry queued.
func TestDeferredFence_InertJSSaveWithCarriedRetryFencesBeforeRetryWrites(t *testing.T) {
	t.Run("single_repo", func(t *testing.T) {
		root := t.TempDir()
		caller := writeCarriedRetryRepo(t, root)
		idx, store := newSQLiteIndexer(t)
		_, err := idx.Index(root)
		require.NoError(t, err)
		require.Equal(t, "src/lib.ts::helper", callTargetForName(t, store, "src/caller.ts", "run"))
		certified, err := store.TSAliasDigest("")
		require.NoError(t, err)
		parkCarriedCall(t, idx, store, "src/caller.ts")
		observed := observeResolveFence(t, idx, store)

		advanceMtimeWrite(t, caller, carriedCaller)
		res, err := idx.incrementalPointWatcherPath(root, caller)
		require.NoError(t, err)
		require.Equal(t, 1, res.DerivedInvalidation.InertFiles)
		runs, fenced := observed()
		require.Positive(t, runs, "the carried retry is resolved")
		require.True(t, fenced, "the fence is durable before the retry resolves")
		require.Equal(t, "src/lib.ts::helper", callTargetForName(t, store, "src/caller.ts", "run"))
		requireAliasDigest(t, store, certified, "re-certified after the retry")
		require.False(t, idx.hasPendingResolutionRetry())
	})

	t.Run("multi_repo", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "app")
		caller := writeCarriedRetryRepo(t, root)
		mi, store := newConcreteMultiIndexer(t, config.RepoEntry{Path: root, Name: "app"})
		idx := mi.GetIndexer("app")
		require.NotNil(t, idx)
		callerFile := idx.prefixPath("src/caller.ts")
		helper := idx.prefixPath("src/lib.ts") + "::helper"
		require.Equal(t, helper, callTargetForName(t, store, callerFile, "run"))
		certified, err := store.TSAliasDigest(idx.repoPrefix)
		require.NoError(t, err)
		parkCarriedCall(t, idx, store, callerFile)
		observed := observeResolveFence(t, idx, store)

		advanceMtimeWrite(t, caller, carriedCaller)
		res, err := mi.IncrementalReindexRepo("app", []string{caller})
		require.NoError(t, err)
		require.Equal(t, 1, res.DerivedInvalidation.InertFiles)
		runs, fenced := observed()
		require.Positive(t, runs, "the carried retry is resolved")
		require.True(t, fenced, "the fence is durable before the retry resolves")
		require.Equal(t, helper, callTargetForName(t, store, callerFile, "run"))
		got, err := store.TSAliasDigest(idx.repoPrefix)
		require.NoError(t, err)
		require.Equal(t, certified, got, "re-certified after the retry")
	})

	t.Run("single_repo_refused", func(t *testing.T) {
		root := t.TempDir()
		caller := writeCarriedRetryRepo(t, root)
		idx, store := newSQLiteIndexer(t)
		_, err := idx.Index(root)
		require.NoError(t, err)
		certified, err := store.TSAliasDigest("")
		require.NoError(t, err)
		parkCarriedCall(t, idx, store, "src/caller.ts")
		observed := observeResolveFence(t, idx, store)
		refusal := errors.New("injected fence refusal")
		var calls atomic.Int32
		restore := store.SetAliasDigestWriteHookForTest(func(_, digest string) error {
			if digest != "" {
				return nil
			}
			calls.Add(1)
			return refusal
		})
		t.Cleanup(restore)

		advanceMtimeWrite(t, caller, carriedCaller)
		_, _ = idx.incrementalPointWatcherPath(root, caller)
		// Gate 4 attempts the fence first; the failed pass's
		// finishResolutionPass then tries to withhold the certificate too.
		require.Positive(t, calls.Load(), "Gate 4 attempted the fence")
		runs, _ := observed()
		require.Zero(t, runs, "no catch-up resolves under the certified digest")
		require.True(t, idx.hasPendingResolutionRetry(), "the refused retry stays queued")
		require.Equal(t, "unresolved::helper", callTargetForName(t, store, "src/caller.ts", "run"))
		requireAliasDigest(t, store, certified, "the refused fence changed nothing")

		restore()
		advanceMtimeWrite(t, caller, carriedCaller)
		_, err = idx.incrementalPointWatcherPath(root, caller)
		require.NoError(t, err)
		runs, fenced := observed()
		require.Positive(t, runs)
		require.True(t, fenced)
		require.Equal(t, "src/lib.ts::helper", callTargetForName(t, store, "src/caller.ts", "run"))
		requireAliasDigest(t, store, certified, "re-certified after the retry")
	})
}
