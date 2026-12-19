package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type diffMembershipStore struct {
	*store_sqlite.Store
	t      *testing.T
	calls  int
	cancel context.CancelFunc
}

func (s *diffMembershipStore) ListAnalysisCommunitySummaries(int64, int, string) ([]graph.AnalysisCommunitySummary, string, error) {
	s.t.Fatal("diff entered the whole-generation community summary loop")
	return nil, "", nil
}

func (s *diffMembershipStore) AnalysisCommunityMembers(int64, string, int, string) ([]graph.AnalysisNodeMetric, string, error) {
	s.t.Fatal("diff entered the whole-generation community member loop")
	return nil, "", nil
}

func (s *diffMembershipStore) ListAnalysisProcessSummaries(int64, int, string) ([]graph.AnalysisProcessSummary, string, error) {
	s.t.Fatal("diff entered the whole-generation process summary loop")
	return nil, "", nil
}

func (s *diffMembershipStore) AnalysisProcessSteps(int64, string, int, int) ([]graph.AnalysisProcessStep, int, error) {
	s.t.Fatal("diff entered the whole-generation process step loop")
	return nil, -1, nil
}

func (s *diffMembershipStore) AnalysisMembershipsContext(ctx context.Context, generationID int64, ids []string) ([]graph.AnalysisMembership, error) {
	s.calls++
	require.LessOrEqual(s.t, len(ids), analysisGenerationQueryMax)
	rows, err := s.Store.AnalysisMembershipsContext(ctx, generationID, ids)
	if s.cancel != nil {
		s.cancel()
	}
	return rows, err
}
