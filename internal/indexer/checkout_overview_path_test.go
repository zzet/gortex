//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestCheckoutPathContainmentRetainsAliasAndMissingTail(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "repo")
	require.NoError(t, os.Mkdir(root, 0o755))
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	missing := filepath.Join(alias, "not-created.go")
	resolved := 0
	canonical := sync.OnceValue(func() string {
		resolved++
		return pathkey.CanonicalPath(missing)
	})
	spellings := pathSpellings(missing)
	require.True(t, containsAnySpelling(spellings, alias, canonical))
	require.Zero(t, resolved, "lexical matches need no canonical fallback")
	require.False(t, containsAnySpelling(spellings, root+"-sibling", canonical))
	require.True(t, containsAnySpelling(spellings, root, canonical))
	require.Equal(t, 1, resolved, "all fallback comparisons share the same resolved request")
}

func TestFamiliesOverviewFilteredRejectsConflictingSelectors(t *testing.T) {
	l := &CheckoutLifecycle{catalog: &store_sqlite.Catalog{}}
	_, err := l.FamiliesOverviewFiltered(context.Background(), FamiliesOverviewFilter{
		CheckoutID: "c1",
		Path:       "/tmp/repo",
	})
	require.ErrorIs(t, err, store_sqlite.ErrCatalogInvalidValue)
}
