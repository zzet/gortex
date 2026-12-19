package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
)

// snapshotOf opens a real filesystem source over dir. A committed build's
// source is a git tree, but what matters to these readers is only that the
// source's bytes are not the checkout's — which a second directory models
// without a git fixture, through a production ContentSource implementation.
func snapshotOf(t *testing.T, dir string) source.ContentSource {
	t.Helper()
	src, err := source.NewFilesystemSource(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })
	return src
}

// npmIndexer returns an indexer whose npm-alias resolution is the production
// callback, over the given checkout and optional snapshot.
func npmIndexer(t *testing.T, checkout string, snapshot source.ContentSource) *Indexer {
	t.Helper()
	idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(func() { idx.Close() })
	idx.storeRootPath(checkout)
	if snapshot != nil {
		idx.SetContentSource(snapshot)
	}
	return idx
}
