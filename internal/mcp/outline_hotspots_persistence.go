package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
)

// durableOutlineHotspots uses the same physical handle for the scorer and the
// generation cache. Other or decorated readers retain the existing warmup.
func (s *Server) durableOutlineHotspots() (*store_sqlite.Store, graph.AnalysisGenerationHeader) {
	source, sqlite := s.graph.(*store_sqlite.Store)
	if !sqlite || source == nil || s.backendStore() != source {
		return nil, graph.AnalysisGenerationHeader{}
	}
	query, header, ok := s.activeAnalysisQueryForAnswer()
	if !ok {
		return nil, graph.AnalysisGenerationHeader{}
	}
	store, _ := query.(*store_sqlite.Store)
	return store, header
}

func (s *Server) restoreOutlineHotspots(ctx context.Context, store *store_sqlite.Store, header graph.AnalysisGenerationHeader) bool {
	// Share the producer gate so a racing lazy consumer either supplies the
	// ranking first or sees the restored result before trying to score.
	if !lockAnalysisPreparation(ctx, &s.hotspotsBuildMu) {
		return false
	}
	defer s.hotspotsBuildMu.Unlock()
	s.analysisMu.RLock()
	needed := s.analysisGenerationReady && s.analysisGeneration == header && !s.hotspotsReady
	s.analysisMu.RUnlock()
	if !needed {
		return false
	}

	payload, err := store.LoadAnalysisHotspots(ctx, header.GenerationID)
	if err != nil {
		if ctx.Err() == nil && s.logger != nil {
			s.logger.Debug("mcp: load outline hotspot cache", zap.Error(err))
		}
		return false
	}
	entries, ok := decodeOutlineHotspots(payload)
	if !ok {
		return false
	}

	installed := false
	store.BindAnalysisWriteContext(ctx).CommitAnalysisSnapshot(header.GraphRevision, func() {
		s.analysisMu.Lock()
		defer s.analysisMu.Unlock()
		if ctx.Err() != nil || !s.analysisGenerationReady || s.analysisGeneration != header ||
			s.communitiesToken.edgeIdentity != s.graph.EdgeIdentityRevisions() ||
			s.communitiesToken.withdrawnEpoch != graph.WithdrawnRepoEpoch(s.graph) ||
			len(graph.WithdrawnRepoPrefixes(s.graph)) > 0 || s.hotspotsReady {
			return
		}
		s.hotspots = entries
		s.hotspotsReady = true
		s.hotspotsOwned = true
		installed = true
	})
	return installed
}

func (s *Server) rememberOutlineHotspots(ctx context.Context, store *store_sqlite.Store, header graph.AnalysisGenerationHeader) {
	s.analysisMu.RLock()
	ready := s.analysisGenerationReady && s.analysisGeneration == header && s.hotspotsReady
	entries := s.hotspots
	s.analysisMu.RUnlock()
	if ctx.Err() != nil || !ready {
		return
	}
	payload := encodeOutlineHotspots(entries)
	if len(payload) == 0 {
		return
	}
	if err := store.SaveAnalysisHotspots(ctx, header.GraphRevision, header.GenerationID, payload); err != nil && ctx.Err() == nil && s.logger != nil {
		s.logger.Debug("mcp: save outline hotspot cache", zap.Error(err))
	}
}

// A checked envelope distinguishes a complete empty ranking from a damaged
// optional blob. JSON preserves ordering, float values and nil versus empty
// slices. Skip entries JSON would change by replacing invalid UTF-8 bytes.
func encodeOutlineHotspots(entries []analysis.HotspotEntry) []byte {
	if !hotspotResultRetainable(entries) {
		return nil
	}
	for _, entry := range entries {
		if !utf8.ValidString(entry.ID) || !utf8.ValidString(entry.Name) ||
			!utf8.ValidString(entry.Kind) || !utf8.ValidString(entry.FilePath) {
			return nil
		}
	}
	data, err := json.Marshal(entries)
	if err != nil || len(data) > store_sqlite.MaxAnalysisHotspotsBytes-sha256.Size {
		return nil
	}
	sum := sha256.Sum256(data)
	return append(sum[:], data...)
}

func decodeOutlineHotspots(payload []byte) ([]analysis.HotspotEntry, bool) {
	if len(payload) <= sha256.Size || len(payload) > store_sqlite.MaxAnalysisHotspotsBytes {
		return nil, false
	}
	data := payload[sha256.Size:]
	sum := sha256.Sum256(data)
	if !bytes.Equal(payload[:sha256.Size], sum[:]) {
		return nil, false
	}
	var entries []analysis.HotspotEntry
	if err := json.Unmarshal(data, &entries); err != nil || !hotspotResultRetainable(entries) {
		return nil, false
	}
	return compactHotspotResult(entries), true
}
