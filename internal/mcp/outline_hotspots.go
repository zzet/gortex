package mcp

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/analysis"
)

// warmOutlineHotspotsContext prepares the complete default ranking after
// analysis publishes. Durable reads stay on this path, outside requests.
func (s *Server) warmOutlineHotspotsContext(ctx context.Context, analysisCacheHit bool) (time.Duration, bool) {
	if ctx.Err() != nil || !s.analysisSnapshotStillCurrent() {
		return 0, false
	}
	started := time.Now()
	store, header := s.durableOutlineHotspots()
	if analysisCacheHit && store != nil && s.restoreOutlineHotspots(ctx, store, header) {
		return time.Since(started), true
	}
	_ = s.getHotspotsContext(ctx)
	if store != nil {
		s.rememberOutlineHotspots(ctx, store, header)
	}
	return time.Since(started), false
}

// outlineHotspots reuses a published ranking without whole-corpus COUNTs.
// The complete analysis mutation clock and edge-identity token are the same
// proof already used by communityTokenForAnswer. Unsupported sources retain
// the existing producer/currentness path and its conservative counting.
func (s *Server) outlineHotspots() []analysis.HotspotEntry {
	writer, _ := s.analysisGenerationBackends()
	if writer != nil {
		s.analysisMu.RLock()
		if s.analysisEpoch > 0 && s.hotspotsReady && s.communitiesToken.analysisRevision == writer.AnalysisMutationRevision() && s.communitiesToken.edgeIdentity == s.graph.EdgeIdentityRevisions() {
			result := s.hotspots
			s.analysisMu.RUnlock()
			return result
		}
		s.analysisMu.RUnlock()
	}
	return s.getHotspots()
}
