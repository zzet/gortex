package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/tokens"
)

// Lifecycle fixtures perform real producer work inside the selected read.
// Their original allowance is injected before attempt one; it is not the
// production 150ms read/performance contract, tested independently.
const canonicalLifecycleFixtureBudget = time.Second

func canonicalPromotionReadFixture(t *testing.T) (*Server, *store_sqlite.Store, string) {
	t.Helper()
	// Daemon startup warms token counting before it serves source requests.
	// Keep that one-time encoder initialization outside the read allowance.
	require.True(t, tokens.EncoderReady())
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package probe\n\nfunc Target() int { return 1 }\n\nfunc Neighbor() int { return 9 }\n"), 0600))
	// This is a real SQLite publication/reader interleaving, not a persistence
	// benchmark. Keep temporary-filesystem I/O outside the lifecycle oracle;
	// the actual IndexFile, SQL rows, retirement and deadline checks stay intact.
	store, err := store_sqlite.Open(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	idx := newProjectionTestIndexer(t, store)
	_, err = idx.Index(root)
	require.NoError(t, err)
	s := NewServer(query.NewEngine(store), store, idx, nil, zap.NewNop(), nil)
	s.editAckMode = config.EditAckLocal
	return s, store, path
}
