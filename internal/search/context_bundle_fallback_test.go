package search

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// legacyBundleStore has only the error-returning legacy bundle methods, so
// the context-aware backend must take its fallback branch.
type legacyBundleStore struct {
	err error
}

func (legacyBundleStore) UpsertSymbolFTS(string, string) error                    { return nil }
func (legacyBundleStore) BulkUpsertSymbolFTS(string, []graph.SymbolFTSItem) error { return nil }
func (legacyBundleStore) BuildSymbolIndex() error                                 { return nil }
func (legacyBundleStore) SearchSymbols(string, int) ([]graph.SymbolHit, error)    { return nil, nil }

func (s legacyBundleStore) SearchSymbolBundles(string, int) ([]graph.SymbolBundle, error) {
	return nil, s.err
}

func (s legacyBundleStore) SearchSymbolBundlesRepoScoped(string, []string, int) ([]graph.SymbolBundle, error) {
	return nil, s.err
}

func TestSymbolBundleContextFallbackKeepsStoreError(t *testing.T) {
	storeErr := errors.New("store busy")
	backend := NewSymbolSearcherBackend(legacyBundleStore{err: storeErr})

	bundles, err := backend.SearchSymbolBundlesContextErr(context.Background(), "Stub", 5)
	require.ErrorIs(t, err, storeErr)
	require.Nil(t, bundles)

	bundles, err = backend.SearchSymbolBundlesScopedContextErr(context.Background(), "Stub", []string{"repo"}, 5)
	require.ErrorIs(t, err, storeErr)
	require.Nil(t, bundles)

	// The legacy adapters keep their error-free signatures.
	require.Nil(t, backend.SearchSymbolBundles("Stub", 5))
	require.Nil(t, backend.SearchSymbolBundlesScoped("Stub", []string{"repo"}, 5))
}

func TestSymbolBundleContextFallbackScopedEmptyStaysAnswered(t *testing.T) {
	backend := NewSymbolSearcherBackend(legacyBundleStore{})

	bundles, err := backend.SearchSymbolBundlesScopedContextErr(context.Background(), "Stub", []string{"repo"}, 5)
	require.NoError(t, err)
	require.NotNil(t, bundles, "a successful scoped answer with no matches stays non-nil")
	require.Empty(t, bundles)
}
