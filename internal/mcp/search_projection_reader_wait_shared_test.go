package mcp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/tokens"
	"go.uber.org/zap"
)

type searchMetadataPoolStore struct {
	*store_sqlite.Store
	armed    atomic.Bool
	entered  chan struct{}
	query    chan struct{}
	returned chan error
	observed context.Context
}

func (s *searchMetadataPoolStore) FileMetasByPaths(prefix string, paths []string) (map[string]graph.FileMetaRow, error) {
	return s.FileMetasByPathsContext(context.Background(), prefix, paths)
}

func (s *searchMetadataPoolStore) FileMetasByPathsContext(ctx context.Context, prefix string, paths []string) (map[string]graph.FileMetaRow, error) {
	observed := s.armed.CompareAndSwap(true, false)
	if observed {
		s.observed = ctx
		close(s.entered)
		<-s.query // Test-only barrier before the real SQL call, never fake rows.
	}
	rows, err := s.Store.FileMetasByPathsContext(ctx, prefix, paths)
	if observed {
		s.returned <- err
	}
	return rows, err
}

func searchReaderWaitFixture(t *testing.T) (*Server, *searchMetadataPoolStore, context.Context, string, *projectionEntry) {
	t.Helper()
	selectedProjectionRegistry(t)
	require.True(t, tokens.EncoderReady())
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package probe\n\nfunc TargetBefore() int { return 1 }\n\nfunc NeighborBefore() int { return 2 }\n"), 0o600))
	sql, err := store_sqlite.Open(filepath.Join(t.TempDir(), "search-reader.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	backend := &searchMetadataPoolStore{Store: sql, entered: make(chan struct{}), query: make(chan struct{}), returned: make(chan error, 1)}
	idx := newProjectionTestIndexer(t, backend)
	_, err = idx.Index(root)
	require.NoError(t, err)
	s := NewServer(query.NewEngine(backend), backend, idx, nil, zap.NewNop(), nil)
	s.editAckMode = config.EditAckLocal
	pending := make(chan indexer.MutationResult)
	s.SetWatcher(mutationTestWatcher{done: pending})
	t.Cleanup(func() { close(pending) })
	const session = "search-reader-cancellation"
	require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(session) })
	ctx := s.WithClientSession(WithSessionID(t.Context(), session), session)
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"search-reader-component","version":"1"}}}`)))
	s.NoteSessionToolPolicy(session, "all", "defer")
	ack := preselectionRegisteredCall(t, s, ctx, 10, "edit_file", map[string]any{"path": path, "old_string": "TargetBefore", "new_string": "Target", "format": "json"})
	require.False(t, ack.IsError, resultText(ack))
	fields := extractTextResult(t, ack)
	require.Equal(t, "local", fields["ack_mode"])
	require.Equal(t, true, fields["readback_exact"])
	entry := liveEntry(pendingFileProjections, path)
	require.NotNil(t, entry)
	require.Positive(t, entry.commitSeq)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), fields["content_sha256"])
	require.Nil(t, sql.GetNode("main.go::Target"), "canonical publication must remain held")
	return s, backend, ctx, path, entry
}
