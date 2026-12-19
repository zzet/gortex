package mcp

import "github.com/zzet/gortex/internal/analysis"

// installCommunitiesForTest publishes a synthetic community result with the
// same graph-token discipline as production analysis. Tests must use this
// helper instead of assigning Server.communities directly: production readers
// deliberately reject results that are not tied to the current graph revision.
func installCommunitiesForTest(s *Server, communities *analysis.CommunityResult) {
	s.analysisMu.Lock()
	defer s.analysisMu.Unlock()

	s.communities = communities
	s.communitiesToken = s.currentCommunityToken()
	s.analysisEpoch++
	s.hotspots = nil
	s.hotspotsReady = false
	s.hotspotsOwned = false
}
