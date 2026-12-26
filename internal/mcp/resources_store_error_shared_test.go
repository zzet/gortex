package mcp

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// analysisResourceReadStore delegates a real sqlite analysis generation while
// letting a test force a read failure or an empty page for the communities and
// processes resources.
type analysisResourceReadStore struct {
	*store_sqlite.Store
	failCommunities     atomic.Bool
	failProcesses       atomic.Bool
	emptyCommunities    atomic.Bool
	emptyProcesses      atomic.Bool
	inactiveCommunities atomic.Bool
	inactiveProcesses   atomic.Bool
}

func (s *analysisResourceReadStore) ListAnalysisCommunitySummaries(generationID int64, limit int, cursorID string) ([]graph.AnalysisCommunitySummary, string, error) {
	if s.failCommunities.Load() {
		return nil, "", errors.New("community summaries read failed")
	}
	if s.inactiveCommunities.Load() {
		return nil, "", graph.ErrAnalysisGenerationInactive
	}
	if s.emptyCommunities.Load() {
		return nil, "", nil
	}
	return s.Store.ListAnalysisCommunitySummaries(generationID, limit, cursorID)
}

func (s *analysisResourceReadStore) ListAnalysisProcessSummaries(generationID int64, limit int, cursorID string) ([]graph.AnalysisProcessSummary, string, error) {
	if s.failProcesses.Load() {
		return nil, "", errors.New("process summaries read failed")
	}
	if s.inactiveProcesses.Load() {
		return nil, "", graph.ErrAnalysisGenerationInactive
	}
	if s.emptyProcesses.Load() {
		return nil, "", nil
	}
	return s.Store.ListAnalysisProcessSummaries(generationID, limit, cursorID)
}

func newAnalysisResourceTestServer(t *testing.T) (*Server, *analysisResourceReadStore) {
	t.Helper()
	store, _ := buildAnalysisCacheTestGraph(t, 120)
	t.Cleanup(func() { _ = store.Close() })
	wrapped := &analysisResourceReadStore{Store: store}
	server, _ := populateAnalysisForTest(wrapped)
	require.True(t, server.analysisGenerationReady, "analysis generation was not published")
	return server, wrapped
}

func readResourceError(t *testing.T, handler func(context.Context, mcplib.ReadResourceRequest) ([]mcplib.ResourceContents, error), uri string) error {
	t.Helper()
	req := mcplib.ReadResourceRequest{}
	req.Params.URI = uri
	contents, err := handler(context.Background(), req)
	require.Error(t, err, "resource %s read must surface the store error", uri)
	require.Nil(t, contents, "resource %s must not return payload contents alongside an error", uri)
	return err
}

func TestResourceCommunities_ReturnsStoreReadError(t *testing.T) {
	server, store := newAnalysisResourceTestServer(t)
	store.failCommunities.Store(true)

	err := readResourceError(t, server.handleResourceCommunities, "gortex://communities")
	require.Contains(t, err.Error(), "community summaries read failed")
	require.NotContains(t, err.Error(), "no communities detected yet")
}

func TestResourceProcesses_ReturnsStoreReadError(t *testing.T) {
	server, store := newAnalysisResourceTestServer(t)
	store.failProcesses.Store(true)

	err := readResourceError(t, server.handleResourceProcesses, "gortex://processes")
	require.Contains(t, err.Error(), "process summaries read failed")
	require.NotContains(t, err.Error(), "no processes discovered yet")
}

func TestResourceCommunities_InactiveGenerationKeepsEmptyMessage(t *testing.T) {
	server, store := newAnalysisResourceTestServer(t)
	store.inactiveCommunities.Store(true)

	payload := readResource(t, server.handleResourceCommunities, "gortex://communities")
	require.Equal(t, "no communities detected yet", payload["message"])
	communities, ok := payload["communities"].([]any)
	require.True(t, ok)
	require.Empty(t, communities)
}

func TestResourceProcesses_InactiveGenerationKeepsEmptyMessage(t *testing.T) {
	server, store := newAnalysisResourceTestServer(t)
	store.inactiveProcesses.Store(true)

	payload := readResource(t, server.handleResourceProcesses, "gortex://processes")
	require.Equal(t, "no processes discovered yet", payload["message"])
	processes, ok := payload["processes"].([]any)
	require.True(t, ok)
	require.Empty(t, processes)
}

func TestResourceCommunities_EmptyResultKeepsMessage(t *testing.T) {
	server, store := newAnalysisResourceTestServer(t)
	store.emptyCommunities.Store(true)

	payload := readResource(t, server.handleResourceCommunities, "gortex://communities")
	require.Equal(t, "no communities detected yet", payload["message"])
	communities, ok := payload["communities"].([]any)
	require.True(t, ok)
	require.Empty(t, communities)
}

func TestResourceProcesses_EmptyResultKeepsMessage(t *testing.T) {
	server, store := newAnalysisResourceTestServer(t)
	store.emptyProcesses.Store(true)

	payload := readResource(t, server.handleResourceProcesses, "gortex://processes")
	require.Equal(t, "no processes discovered yet", payload["message"])
	processes, ok := payload["processes"].([]any)
	require.True(t, ok)
	require.Empty(t, processes)
}
