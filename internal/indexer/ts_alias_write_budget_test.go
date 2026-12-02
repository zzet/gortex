package indexer

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// aliasDigestAtResolve records the stored TS alias digest each time the
// watcher catch-up starts resolving, the first point a deferred fence must
// already be durable.
func aliasDigestAtResolve(t *testing.T, idx *Indexer, store *store_sqlite.Store) func() []string {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	idx.incrementalCatchupHook = func(kind string, _ []string) {
		if kind != "resolve" {
			return
		}
		digest, err := store.TSAliasDigest(idx.repoPrefix)
		require.NoError(t, err)
		mu.Lock()
		seen = append(seen, digest)
		mu.Unlock()
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}
}

func requireAliasDigest(t *testing.T, store *store_sqlite.Store, want, step string) {
	t.Helper()
	got, err := store.TSAliasDigest("")
	require.NoError(t, err)
	require.Equal(t, want, got, step)
}

// Steady-state TS saves on a single-repo SQLite store write no standalone
// ts_alias_* rows: structural saves fold the fence into their eviction and
// the certificate into the catch-up's ref facts, and a save with no binding
// write fences nothing. The certificate is still cleared before the catch-up
// resolves and restored when it finishes.
func TestNonNuxtTS_TSAliasWriteBudget(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "tsconfig.base.json"), parityTSConfigBase)
	writeFileMk(t, filepath.Join(root, "tsconfig.json"), parityTSConfig)
	provider := filepath.Join(root, "src", "provider.ts")
	writeFileMk(t, provider, parityProviderBase)
	writeFileMk(t, filepath.Join(root, "src", "consumer.ts"), parityConsumer)

	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	certified, err := store.TSAliasDigest("")
	require.NoError(t, err)
	require.NotEmpty(t, certified, "the full index certifies its inputs")
	digestsAtResolve := aliasDigestAtResolve(t, idx, store)

	const (
		exampleLine = "export function Example(): number { return localA(); }\n"
		callerLine  = "export function Caller(): number { return Example(); }\n"
		otherLine   = "export function Other(x: number): number { return x; }\n"
		helpers     = "function localA(): number { return 1; }\nfunction localB(): number { return 2; }\n"
	)
	// A save that removes a declared name rebinds the references parked
	// under it after the ref facts, so it certifies with one standalone
	// digest write.
	edits := []struct {
		name, content string
		writes        int64
	}{
		{"body-only", "export function Example(): number { return localB(); }\n" + callerLine + otherLine + helpers, 0},
		{"insert marker export", exampleLine + "\nexport function GortexLoadMarkerA0S1(): number { return Example(); }\n" + callerLine + otherLine + helpers, 0},
		{"replace marker export", exampleLine + "\nexport function GortexLoadMarkerA0S2(): number { return Example(); }\n" + callerLine + otherLine + helpers, 1},
		{"unrelated signature", exampleLine + "\nexport function GortexLoadMarkerA0S2(): number { return Example(); }\n" + callerLine +
			"export function Other(x: number, y: string): number { return x + y.length; }\n" + helpers, 0},
	}
	for _, edit := range edits {
		before := store_sqlite.AliasStateAutocommitWrites()
		advanceMtimeWrite(t, provider, edit.content)
		_, err := idx.incrementalPointWatcherPath(root, provider)
		require.NoError(t, err, edit.name)
		require.Equal(t, before+edit.writes, store_sqlite.AliasStateAutocommitWrites(), "%s: standalone ts_alias writes", edit.name)
		digests := digestsAtResolve()
		require.NotEmpty(t, digests, "%s: the structural save is resolved", edit.name)
		for _, digest := range digests {
			require.Empty(t, digest, "%s: fence is durable before the catch-up resolves", edit.name)
		}
		requireAliasDigest(t, store, certified, edit.name+": certified after the catch-up")
	}

	// A save the batch writes no binding for (same bytes, new mtime) fences
	// nothing and keeps the certificate in place.
	before := store_sqlite.AliasStateAutocommitWrites()
	advanceMtimeWrite(t, provider, edits[len(edits)-1].content)
	_, err = idx.incrementalPointWatcherPath(root, provider)
	require.NoError(t, err)
	require.Equal(t, before, store_sqlite.AliasStateAutocommitWrites(), "inert save: standalone ts_alias writes")
	requireAliasDigest(t, store, certified, "inert save")
}

// A batch of only new files has no rows to evict; the fence still lands in
// the eviction's transaction (ahead of its no-candidate commit), so the
// catch-up never resolves under a certified digest.
func TestFoldedFence_NewFileOnlyBatch(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "tsconfig.json"), parityTSConfig)
	writeFileMk(t, filepath.Join(root, "src", "provider.ts"), parityProviderBase)

	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	certified, err := store.TSAliasDigest("")
	require.NoError(t, err)
	require.NotEmpty(t, certified)
	digestsAtResolve := aliasDigestAtResolve(t, idx, store)

	consumer := filepath.Join(root, "src", "consumer.ts")
	writeFileMk(t, consumer, parityConsumer)
	before := store_sqlite.AliasStateAutocommitWrites()
	_, err = idx.incrementalPointWatcherPath(root, consumer)
	require.NoError(t, err)
	digests := digestsAtResolve()
	require.NotEmpty(t, digests, "the new file is resolved")
	for _, digest := range digests {
		require.Empty(t, digest, "fence is durable before the catch-up resolves")
	}
	require.Equal(t, before, store_sqlite.AliasStateAutocommitWrites(), "new file: standalone ts_alias writes")
	requireAliasDigest(t, store, certified, "certified after the catch-up")
	var bound bool
	for _, e := range idx.Graph().GetOutEdges(fnNodeID(t, idx.Graph(), "src/consumer.ts", "Use")) {
		bound = bound || e.To == "src/provider.ts::Example"
	}
	require.True(t, bound, "the new consumer binds through the alias")
}

// The primitive's contract: success means the cleared digest is durable,
// with or without rows to evict, and a refused write changes nothing.
func TestFoldedFence_EvictFilesWithNodeIDsAndFence(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "g.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.SetTSAliasDigest("", "d1"))
	_, _, err = store.EvictFilesWithNodeIDsAndFence([]string{"src/absent.ts"}, nil, "")
	require.NoError(t, err)
	requireAliasDigest(t, store, "", "no candidates still fences")

	require.NoError(t, store.SetTSAliasDigest("", "d2"))
	_, _, err = store.EvictFilesWithNodeIDsAndFence(nil, nil, "")
	require.NoError(t, err)
	requireAliasDigest(t, store, "", "no paths still fences")

	require.NoError(t, store.ReplaceRefFactsForFilesAndCertify("", []string{"src/a.ts"}, "d3"))
	requireAliasDigest(t, store, "d3", "ref facts certify in their transaction")
	require.NoError(t, store.ReplaceRefFactsForFilesAndCertify("", nil, "d4"))
	requireAliasDigest(t, store, "d4", "no files still certifies")
}

// Deleting a TS file fences before the deletion's restub and eviction and
// re-certifies once its catch-up completes.
func TestDeferredFence_DeletionFencesBeforeEviction(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "tsconfig.json"), parityTSConfig)
	provider := filepath.Join(root, "src", "provider.ts")
	writeFileMk(t, provider, parityProviderBase)
	writeFileMk(t, filepath.Join(root, "src", "consumer.ts"), parityConsumer)

	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	certified, err := store.TSAliasDigest("")
	require.NoError(t, err)
	require.NotEmpty(t, certified)
	digestsAtResolve := aliasDigestAtResolve(t, idx, store)

	require.NoError(t, os.Remove(provider))
	res, err := idx.incrementalPointWatcherPath(root, provider)
	require.NoError(t, err)
	require.Equal(t, 1, res.DeletedFileCount)
	digests := digestsAtResolve()
	require.NotEmpty(t, digests, "the deletion's parked importer is resolved")
	for _, digest := range digests {
		require.Empty(t, digest, "fence is durable before the catch-up resolves")
	}
	requireAliasDigest(t, store, certified, "certified after the catch-up")
}

// A config edit still records the new inputs and digest, in order.
func TestDeferredFence_ConfigChangeStillStampsInputs(t *testing.T) {
	root := t.TempDir()
	tsconfig := filepath.Join(root, "tsconfig.json")
	writeFileMk(t, tsconfig, parityTSConfig)
	writeFileMk(t, filepath.Join(root, "src", "provider.ts"), parityProviderBase)
	writeFileMk(t, filepath.Join(root, "src", "consumer.ts"), parityConsumer)

	idx, store := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	certified, err := store.TSAliasDigest("")
	require.NoError(t, err)

	advanceMtimeWrite(t, tsconfig, `{"compilerOptions":{"paths":{"@/*":["src/*"],"~/*":["src/*"]}}}`)
	_, err = idx.incrementalPointWatcherPath(root, tsconfig)
	require.NoError(t, err)
	next, err := store.TSAliasDigest("")
	require.NoError(t, err)
	require.NotEmpty(t, next)
	require.NotEqual(t, certified, next, "the new inputs are certified")
	inputs, err := store.TSAliasInputs("")
	require.NoError(t, err)
	require.Contains(t, inputs, "tsconfig.json")
}
