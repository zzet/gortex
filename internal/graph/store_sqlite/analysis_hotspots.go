package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Bump this key when the default hotspot scoring or its encoding changes.
const analysisHotspotsComponent = "outline_hotspots_v1"

// MaxAnalysisHotspotsBytes bounds the encoded optional cache read and write.
const MaxAnalysisHotspotsBytes = 1 << 20

// LoadAnalysisHotspots reads an optional ranking for the active analysis of
// this payload view. Only BLOB storage gives a byte count from length().
func (s *Store) LoadAnalysisHotspots(ctx context.Context, generationID int64) ([]byte, error) {
	// Pre-withdrawal hotspot rankings encode symbols from all repositories;
	// treat them as a cache miss on filtered handles while any repo is withdrawn.
	if s.effectiveWithdrawn() != nil {
		return nil, nil
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer s.writeMu.Unlock()

	var payload []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT b.payload FROM analysis_blobs b
		JOIN analysis_active_generation a ON a.generation_id = b.generation_id
		JOIN analysis_generations g ON g.generation_id = a.generation_id AND g.view_gen = a.view_gen
		WHERE a.view_gen = ? AND a.slot = 1 AND a.generation_id = ? AND g.state = ?
		  AND b.component = ? AND typeof(b.payload) = 'blob' AND length(b.payload) <= ?`,
		s.viewGen, generationID, analysisGenerationReady, analysisHotspotsComponent, MaxAnalysisHotspotsBytes,
	).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return payload, err
}

// SaveAnalysisHotspots attaches an optional blob to the ready generation.
// It leaves the generation manifest intact and uses the same mutation gate
// and durable view pointer as activation. The usual generation GC owns it.
func (s *Store) SaveAnalysisHotspots(ctx context.Context, expectedRevision uint64, generationID int64, payload []byte) (err error) {
	if len(payload) == 0 || len(payload) > MaxAnalysisHotspotsBytes {
		return fmt.Errorf("analysis hotspots: unsupported payload length %d", len(payload))
	}
	// Do not overwrite the durable hotspot cache with a filtered subset built
	// while a repository is withdrawn.
	if s.effectiveWithdrawn() != nil {
		return nil
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if s.analysisRevision() != expectedRevision {
		return nil
	}

	owner, err := s.beginOwnedAnalysisWrite(ctx)
	if err != nil {
		return err
	}
	defer owner.finish(&err)
	if _, err := owner.tx.ExecContext(ctx, `
		INSERT INTO analysis_blobs(generation_id, component, payload)
		SELECT a.generation_id, ?, ? FROM analysis_active_generation a
		JOIN analysis_generations g ON g.generation_id = a.generation_id AND g.view_gen = a.view_gen
		WHERE a.view_gen = ? AND a.slot = 1 AND a.generation_id = ? AND g.state = ?
		ON CONFLICT(generation_id, component) DO UPDATE SET payload=excluded.payload`,
		analysisHotspotsComponent, payload, s.viewGen, generationID, analysisGenerationReady,
	); err != nil {
		return err
	}
	return owner.commit(ctx)
}
