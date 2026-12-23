//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// countingAliasWrapper is a distinct *store_sqlite.Store-embedding wrapper:
// it inherits SQLiteStoreIdentity, so two of them over different stores never
// share a persisted-inputs stamp.
type countingAliasWrapper struct{ *store_sqlite.Store }

// A non-Nuxt TS save neither rereads Nuxt config candidates nor treats an
// ordinary .d.ts as an input; a generated Nuxt list or a new nuxt.config is
// still a discovery trigger. Persisted-inputs stamps are per store.
func TestResolutionDiscovery_NonNuxtSaveSkipsNuxtConfigStatsAndInputsRewrite(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "tsconfig.json"), parityTSConfig)
	caller := filepath.Join(root, "src", "consumer.ts")
	writeFileMk(t, caller, parityConsumer)
	abs := absRootForTest(t, root)
	current, err := discoverResolutionInputs(abs, nil)
	require.NoError(t, err)
	require.Nil(t, current.nuxt)
	require.True(t, current.unchangedForPoints(abs, []string{filepath.Join(abs, "src", "consumer.ts")}, nil))

	types := filepath.Join(abs, "src", "types", "imports.d.ts")
	writeFileMk(t, types, "export type Id = string\n")
	require.True(t, current.unchangedForPoints(abs, []string{types}, nil), "an ordinary imports.d.ts is not an input")

	generated := filepath.Join(abs, ".nuxt", "imports.d.ts")
	writeFileMk(t, generated, "export { useAuth } from '../auth'\n")
	require.False(t, current.unchangedForPoints(abs, []string{generated}, nil), "a generated Nuxt list is a new input")
	require.NoError(t, os.RemoveAll(filepath.Join(abs, ".nuxt")))

	nuxtConfig := filepath.Join(abs, "nuxt.config.ts")
	writeFileMk(t, nuxtConfig, "export default defineNuxtConfig({})\n")
	require.False(t, current.unchangedForPoints(abs, []string{nuxtConfig}, nil), "a new nuxt.config is a new input")
	next, err := discoverResolutionInputs(abs, nil)
	require.NoError(t, err)
	require.Contains(t, next.reads, "nuxt.config.ts", "the new config is recorded with the inputs")

	storeA, err := store_sqlite.Open(filepath.Join(t.TempDir(), "a.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = storeA.Close() })
	storeB, err := store_sqlite.Open(filepath.Join(t.TempDir(), "b.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = storeB.Close() })
	idx := &Indexer{}
	idx.notePersistedInputs(&countingAliasWrapper{storeA}, current.digest)
	require.True(t, idx.hasPersistedInputs(&countingAliasWrapper{storeA}, current.digest), "the same store keeps its stamp")
	require.True(t, idx.hasPersistedInputs(storeA, current.digest), "a wrapper and its store are one identity")
	require.False(t, idx.hasPersistedInputs(&countingAliasWrapper{storeB}, current.digest), "another store never shares the stamp")
	require.False(t, idx.hasPersistedInputs(storeA, "other"), "another digest is not persisted")
	require.False(t, idx.hasPersistedInputs(struct{}{}, current.digest), "a store without SQLite never skips")
	idx.resetResolutionStamps()
	require.False(t, idx.hasPersistedInputs(storeA, current.digest), "a reset forgets the stamp")
}

// A Go save in a mixed repository needs no ancestor walk, a removed checkout
// is never vouched for, and a tsconfig edit is still caught. A warm inert
// repository rules out Nuxt auto-imports without claiming applied inputs.
func TestResolutionDiscovery_MixedRepoGoSaveAndWarmInertGate(t *testing.T) {
	root := t.TempDir()
	tsconfig := filepath.Join(root, "tsconfig.json")
	writeFileMk(t, tsconfig, parityTSConfig)
	writeFileMk(t, filepath.Join(root, "src", "consumer.ts"), parityConsumer)
	mainGo := filepath.Join(root, "main.go")
	writeFileMk(t, mainGo, "package main\nfunc main() {}\n")
	abs := absRootForTest(t, root)
	current, err := discoverResolutionInputs(abs, nil)
	require.NoError(t, err)
	require.True(t, current.unchangedForPoints(abs, []string{filepath.Join(abs, "main.go")}, nil))

	writeFileMk(t, tsconfig, `{"compilerOptions":{"paths":{"~/*":["src/*"]}}}`)
	require.False(t, current.unchangedForPoints(abs, []string{filepath.Join(abs, "main.go")}, nil), "a tsconfig edit is caught on any save")

	inert, err := discoverResolutionInputs(t.TempDir(), nil)
	require.NoError(t, err)
	gone := t.TempDir()
	require.NoError(t, os.RemoveAll(gone))
	require.False(t, inert.unchangedForPoints(gone, []string{filepath.Join(gone, "main.go")}, nil), "a removed checkout is not vouched for")

	warm := &Indexer{}
	warm.warmInertResolution.Store(true)
	mi := &MultiIndexer{
		repos:    map[string]*RepoMetadata{"svc": {}},
		indexers: map[string]*Indexer{"svc": warm},
	}
	require.False(t, mi.anyRepoMayHaveNuxtAutoImports(), "a warm inert repository has no Nuxt bindings")
	require.Nil(t, warm.appliedResolution.Load(), "warm inert does not claim applied inputs")
	warm.warmInertResolution.Store(false)
	require.True(t, mi.anyRepoMayHaveNuxtAutoImports(), "an unknown repository may be Nuxt")
}
