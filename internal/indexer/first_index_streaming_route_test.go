//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"io"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

type coldTextRouteCounter struct {
	*languages.TextExtractor
	bytes, streams atomic.Int32
}

func (c *coldTextRouteCounter) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	c.bytes.Add(1)
	return c.TextExtractor.Extract(path, src)
}
func (c *coldTextRouteCounter) ExtractStream(path string, r io.ReaderAt, size int64, emit func(*graph.Node, []*graph.Edge)) error {
	c.streams.Add(1)
	return c.TextExtractor.ExtractStream(path, r, size, emit)
}

func TestFirstIndexColdBytesPreservesWarmStreaming(t *testing.T) {
	store, _ := newFirstIndexStore(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	root := t.TempDir()
	reg := parser.NewRegistry()
	counter := &coldTextRouteCounter{TextExtractor: languages.NewTextExtractor()}
	reg.Register(counter)
	idx := New(store, reg, config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	t.Cleanup(idx.Close)
	writeFile(t, filepath.Join(root, "cold.txt"), "cold")
	_, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	require.EqualValues(t, 1, counter.bytes.Load())
	require.Zero(t, counter.streams.Load())
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
	// A new file forces extraction on a warm store without timestamp tricks.
	writeFile(t, filepath.Join(root, "warm.txt"), "warm")
	_, err = idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	require.Positive(t, counter.streams.Load(), "warm document extraction must retain the streaming route")
	require.EqualValues(t, 1, counter.bytes.Load(), "warm files must not re-enter the cold byte route")
}
