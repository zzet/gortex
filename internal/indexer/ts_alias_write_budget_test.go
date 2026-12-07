package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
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
	_, _, err = store.EvictFilesWithNodeIDsAndFence([]string{"src/absent.ts"}, nil, "", nil)
	require.NoError(t, err)
	requireAliasDigest(t, store, "", "no candidates still fences")

	require.NoError(t, store.SetTSAliasDigest("", "d2"))
	_, _, err = store.EvictFilesWithNodeIDsAndFence(nil, nil, "", nil)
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

// A refused folded eviction rolls the fence back with it and aborts the
// batch before any binding lands: the graph and the provider's mtime are
// untouched, so the next save re-reads the file and heals nodes, edges,
// the symbol FTS rows the batch deleted ahead of the eviction, and the
// certificate.
func TestFoldedFence_EvictionFailureRetryRecovers(t *testing.T) {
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
	require.NotEmpty(t, certified)
	mtimesBefore, err := store.FileMtimes("")
	require.NoError(t, err)

	refusal := errors.New("injected eviction refusal")
	var refused atomic.Int32
	restore := store.SetEvictWriteHookForTest(func(fenced bool) error {
		if fenced && refused.CompareAndSwap(0, 1) {
			return refusal
		}
		return nil
	})
	t.Cleanup(restore)

	edited := strings.Replace(parityProviderBase, "\n",
		"\nexport function GortexLoadMarkerA0S1(): number { return Example(); }\n", 1)
	advanceMtimeWrite(t, provider, edited)
	_, err = idx.incrementalPointWatcherPath(root, provider)
	require.Equal(t, int32(1), refused.Load(), "the folded eviction was attempted")
	require.ErrorIs(t, err, refusal, "the refused eviction fails the save")

	requireAliasDigest(t, store, certified, "the fence rolled back with the eviction")
	mtimesAfter, err := store.FileMtimes("")
	require.NoError(t, err)
	require.Equal(t, mtimesBefore["src/provider.ts"], mtimesAfter["src/provider.ts"], "the refused save does not advance the mtime")
	g := idx.Graph()
	require.Nil(t, g.GetNode("src/provider.ts::GortexLoadMarkerA0S1"), "nothing of the refused payload landed")
	require.NotNil(t, g.GetNode("src/provider.ts::Example"), "the prior nodes survive the refused eviction")
	require.True(t, callsTarget(t, g, "src/consumer.ts", "Use", "src/provider.ts::Example"))

	// The next save of the same bytes is stale again and heals everything.
	restore()
	_, err = idx.incrementalPointWatcherPath(root, provider)
	require.NoError(t, err)
	require.NotNil(t, g.GetNode("src/provider.ts::GortexLoadMarkerA0S1"))
	require.True(t, callsTarget(t, g, "src/consumer.ts", "Use", "src/provider.ts::Example"))
	require.True(t, callsTarget(t, g, "src/provider.ts", "GortexLoadMarkerA0S1", "src/provider.ts::Example"))
	for _, name := range []string{"Example", "GortexLoadMarkerA0S1"} {
		hits, err := store.SearchSymbols(name, 10)
		require.NoError(t, err)
		var found bool
		for _, hit := range hits {
			found = found || hit.NodeID == "src/provider.ts::"+name
		}
		require.True(t, found, "symbol FTS holds %s after the retry", name)
	}
	mtimesHealed, err := store.FileMtimes("")
	require.NoError(t, err)
	require.NotEqual(t, mtimesBefore["src/provider.ts"], mtimesHealed["src/provider.ts"], "the retry records the new mtime")
	requireAliasDigest(t, store, certified, "certified after the retry")
}

func callsTarget(t *testing.T, g graph.Store, file, fn, target string) bool {
	t.Helper()
	for _, e := range g.GetOutEdges(fnNodeID(t, g, file, fn)) {
		if e.Kind == graph.EdgeCalls && e.To == target {
			return true
		}
	}
	return false
}

// newConcreteMultiIndexer tracks entries in a MultiIndexer over a concrete
// SQLite store, the store shape the folded fence and certificate need.
func newConcreteMultiIndexer(t *testing.T, entries ...config.RepoEntry) (*MultiIndexer, *store_sqlite.Store) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "g.sqlite"))
	require.NoError(t, err)
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: entries}
	gc.SetConfigPath(configFile)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(configFile)
	require.NoError(t, err)
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() {
		_ = mi.Close(context.Background())
		_ = store.Close()
	})
	for _, entry := range entries {
		_, err := mi.TrackRepo(entry)
		require.NoError(t, err)
	}
	return mi, store
}

// In a two-repository workspace the certificate cannot fold into the ref
// facts (the cross-repo pass runs after them), so a steady-state save writes
// exactly one standalone ts_alias row: the certificate after cross_repo. The
// fence still folds into the eviction.
func TestNonNuxtTS_TSAliasWriteBudget_MultiRepo(t *testing.T) {
	dir := t.TempDir()
	appRoot := filepath.Join(dir, "app")
	libRoot := filepath.Join(dir, "lib")
	writeFileMk(t, filepath.Join(appRoot, "package.json"), `{"name":"@bench/app","version":"1.0.0","dependencies":{"@bench/lib":"^1.0.0"}}`)
	writeFileMk(t, filepath.Join(appRoot, "tsconfig.base.json"), parityTSConfigBase)
	writeFileMk(t, filepath.Join(appRoot, "tsconfig.json"), parityTSConfig)
	provider := filepath.Join(appRoot, "src", "provider.ts")
	writeFileMk(t, provider, parityProviderBase)
	writeFileMk(t, filepath.Join(appRoot, "src", "consumer.ts"), "import { Example, missing } from '@/provider'\n"+
		"import { LibHelper } from '@bench/lib'\n"+
		"export function Use(): number { missing(); return Example() + LibHelper(); }\n")
	writeFileMk(t, filepath.Join(libRoot, "package.json"), `{"name":"@bench/lib","version":"1.0.0","main":"./src/index.ts","exports":{".":"./src/index.ts"}}`)
	writeFileMk(t, filepath.Join(libRoot, "src", "index.ts"), "export function LibHelper(): number { return 1; }\n")

	mi, store := newConcreteMultiIndexer(t,
		config.RepoEntry{Path: appRoot, Name: "app"},
		config.RepoEntry{Path: libRoot, Name: "lib"})
	idx := mi.GetIndexer("app")
	require.NotNil(t, idx)
	certified, err := store.TSAliasDigest(idx.repoPrefix)
	require.NoError(t, err)
	require.NotEmpty(t, certified)
	digestsAtResolve := aliasDigestAtResolve(t, idx, store)

	content := parityProviderBase
	for i := 1; i <= 2; i++ {
		content = strings.Replace(content, "\n", fmt.Sprintf("\nexport function GortexLoadMarkerA0S%d(): number { return Example(); }\n", i), 1)
		before := store_sqlite.AliasStateAutocommitWrites()
		advanceMtimeWrite(t, provider, content)
		_, err := mi.IncrementalReindexRepo("app", []string{provider})
		require.NoError(t, err)
		require.Equal(t, before+1, store_sqlite.AliasStateAutocommitWrites(), "save %d: one standalone certificate write", i)
		digests := digestsAtResolve()
		require.NotEmpty(t, digests, "save %d is resolved", i)
		for _, digest := range digests {
			require.Empty(t, digest, "save %d: fence is durable before the catch-up resolves", i)
		}
		got, err := store.TSAliasDigest(idx.repoPrefix)
		require.NoError(t, err)
		require.Equal(t, certified, got, "save %d: certified after the catch-up", i)
	}
}
