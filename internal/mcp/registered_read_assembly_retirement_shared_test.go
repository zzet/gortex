package mcp

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/tokens"
)

// A file-backed WAL database permits the real checked writer to commit across
// the reader's SQL snapshot. Both the source and database use owned temporary
// files, matching the existing checked-scope fixture's concurrency model.
func newAssemblyRetirementFixture(t *testing.T) (*Server, *store_sqlite.Store, string) {
	t.Helper()
	require.True(t, tokens.EncoderReady())
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package probe\n\nfunc Target() int { return 1 }\n\nfunc Neighbor() int { return 9 }\n"), 0600))
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "assembly.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	idx := newProjectionTestIndexer(t, store)
	_, err = idx.Index(root)
	require.NoError(t, err)
	s := NewServer(query.NewEngine(store), store, idx, nil, zap.NewNop(), nil)
	s.editAckMode = config.EditAckLocal
	return s, store, path
}

// The real SQL reader detects the writer revision before the leaf can assemble
// a successful result. The observer runs after that transaction has released
// its connection, so the checked publication and retirement can read without a
// nested acquisition of SQLite's sole read connection.
type assemblyRetirementStore struct {
	*store_sqlite.Store
	armed atomic.Bool
	write func() error
	after func(context.Context, error)
}

func (s *assemblyRetirementStore) WithFileEditingContextReader(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
	if !s.armed.CompareAndSwap(true, false) {
		return s.Store.WithFileEditingContextReader(ctx, fn)
	}
	err := s.Store.WithFileEditingContextReader(ctx, func(ctx context.Context, rows graph.FileEditingContextRows) error {
		if err := fn(ctx, rows); err != nil {
			return err
		}
		if s.write != nil {
			return s.write()
		}
		return nil
	})
	s.after(ctx, err)
	return err
}
