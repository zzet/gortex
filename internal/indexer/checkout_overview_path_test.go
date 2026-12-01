package indexer

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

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
