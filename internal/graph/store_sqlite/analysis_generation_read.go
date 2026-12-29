package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const (
	analysisQueryDefaultLimit = 100
	analysisQueryMaxLimit     = 1000
)

func boundedAnalysisLimit(limit int) (int, error) {
	if limit == 0 {
		return analysisQueryDefaultLimit, nil
	}
	if limit < 0 || limit > analysisQueryMaxLimit {
		return 0, fmt.Errorf("analysis generation: limit %d outside 1..%d", limit, analysisQueryMaxLimit)
	}
	return limit, nil
}

func analysisPlaceholders(count int) string {
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

func (s *Store) LoadActiveAnalysisHeader(formatVersion uint32) (graph.AnalysisGenerationHeader, bool, error) {
	ctx := s.readContext()
	// Sample before the SQLite snapshot can see the active pointer. A graph
	// write can invalidate that pointer while this reader still sees its old
	// snapshot, so never stamp the header with a revision sampled afterward.
	revision := s.analysisRevision()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	generationID, owned, err := s.activeAnalysisPointer(ctx, tx)
	if err == sql.ErrNoRows {
		return graph.AnalysisGenerationHeader{}, false, nil
	}
	if err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	header, found, err := readAnalysisHeader(ctx, tx, generationID, owned, formatVersion)
	var corruption invalidAnalysisGeneration
	if errors.As(err, &corruption) {
		// Release the read snapshot before joining the writer lane. The
		// writer rechecks the exact pointer and defect before clearing it.
		if err := tx.Rollback(); err != nil {
			return graph.AnalysisGenerationHeader{}, false, err
		}
		return graph.AnalysisGenerationHeader{}, false, s.clearCorruptActiveAnalysis(ctx, generationID, formatVersion)
	}
	if err != nil || !found {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if s.analysisRevision() != revision {
		return graph.AnalysisGenerationHeader{}, false, nil
	}
	// The persisted build revision can belong to a prior process. Its durable
	// pointer and this process revision form the receipt for publication.
	header.GraphRevision = revision
	return header, true, nil
}

func (s *Store) activeAnalysisPointer(ctx context.Context, tx *sql.Tx) (generationID int64, owned bool, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT a.generation_id, COALESCE(g.view_gen = a.view_gen, 0)
		FROM analysis_active_generation a
		LEFT JOIN analysis_generations g ON g.generation_id = a.generation_id
		WHERE a.view_gen = ? AND a.slot = 1`, s.viewGen).Scan(&generationID, &owned)
	return generationID, owned, err
}

func readAnalysisHeader(ctx context.Context, tx *sql.Tx, generationID int64, owned bool, formatVersion uint32) (graph.AnalysisGenerationHeader, bool, error) {
	if !owned {
		return graph.AnalysisGenerationHeader{}, false, invalidAnalysisGeneration("manifest missing from the active view")
	}
	header, state, err := loadAnalysisGenerationHeaderTxContext(ctx, tx, generationID)
	if err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if state != analysisGenerationReady {
		return graph.AnalysisGenerationHeader{}, false, invalidAnalysisGeneration(fmt.Sprintf("state is %d, want ready", state))
	}
	if header.FormatVersion != formatVersion {
		return graph.AnalysisGenerationHeader{}, false, nil
	}
	header, err = validateAnalysisGenerationTxContext(ctx, tx, generationID)
	return header, err == nil, err
}

func (s *Store) clearCorruptActiveAnalysis(ctx context.Context, generationID int64, formatVersion uint32) (err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	owner, err := s.beginOwnedAnalysisWrite(ctx)
	if err != nil {
		return err
	}
	defer owner.finish(&err)
	tx := owner.tx
	current, owned, err := s.activeAnalysisPointer(ctx, tx)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if current != generationID {
		return nil
	}
	_, _, err = readAnalysisHeader(ctx, tx, generationID, owned, formatVersion)
	var corruption invalidAnalysisGeneration
	if !errors.As(err, &corruption) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM analysis_active_generation WHERE view_gen = ? AND slot = 1 AND generation_id = ?`, s.viewGen, generationID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE analysis_generations SET state = ? WHERE view_gen = ? AND generation_id = ?`, analysisGenerationStale, s.viewGen, generationID); err != nil {
		return err
	}
	// Other views' pointers and unfinished builders still need the next
	// graph write to run durable invalidation.
	var remaining bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM analysis_active_generation LIMIT 1)
		OR EXISTS(SELECT 1 FROM analysis_generations WHERE state = ? LIMIT 1)`, analysisGenerationBuilding).Scan(&remaining); err != nil {
		return err
	}
	if err := owner.commit(ctx); err != nil {
		return err
	}
	s.analysisGenerationPresent = remaining
	return fmt.Errorf("%w: generation %d: %v", graph.ErrAnalysisGenerationCorrupt, generationID, corruption)
}

// ensureAnalysisGenerationReadableLocked is the single gate every bounded
// analysis query passes. The view_gen predicate is the generation axis on the
// read side: an analysis built over another payload view is not merely stale
// for this handle, it describes a different corpus, so it reads as inactive
// rather than as a hit.
func (s *Store) ensureAnalysisGenerationReadableLocked(generationID int64) error {
	return s.ensureAnalysisGenerationReadable(s.readContext(), s.db, generationID)
}

type analysisReadQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Store) ensureAnalysisGenerationReadable(ctx context.Context, reader analysisReadQueryer, generationID int64) error {
	var one int
	err := reader.QueryRowContext(ctx, `
		SELECT 1 FROM analysis_active_generation a
		JOIN analysis_generations g ON g.generation_id = a.generation_id
		WHERE a.view_gen = ? AND a.slot = 1 AND a.generation_id = ? AND g.state = ?`,
		s.viewGen, generationID, analysisGenerationReady).Scan(&one)
	if err == sql.ErrNoRows {
		return graph.ErrAnalysisGenerationInactive
	}
	return err
}

func scanAnalysisNode(scanner interface{ Scan(...any) error }) (graph.AnalysisNodeMetric, error) {
	var node graph.AnalysisNodeMetric
	var community sql.NullString
	err := scanner.Scan(&node.RowID, &node.NodeID, &community, &node.PageRank, &node.Authority, &node.Hub)
	if community.Valid {
		node.CommunityID = community.String
	}
	return node, err
}

func (s *Store) AnalysisNodeMetrics(generationID int64, nodeIDs []string) ([]graph.AnalysisNodeMetric, error) {
	ids, err := sortedUniqueAnalysisStrings(nodeIDs, "node id")
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	ctx := s.readContext()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.ensureAnalysisGenerationReadable(ctx, tx, generationID); err != nil {
		return nil, err
	}
	rows, err := readAnalysisNodeMetrics(ctx, tx, generationID, ids, s.effectiveWithdrawn())
	if err != nil {
		return rows, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rows, nil
}

// TryAnalysisNodeMetrics omits this optional ranking signal when a writer is
// active, rather than queueing a search behind the graph mutation.
func (s *Store) TryAnalysisNodeMetrics(generationID int64, nodeIDs []string) ([]graph.AnalysisNodeMetric, error) {
	ids, err := sortedUniqueAnalysisStrings(nodeIDs, "node id")
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	if !s.writeMu.TryLock() {
		return nil, graph.ErrAnalysisStoreBusy
	}
	defer s.writeMu.Unlock()
	if err := s.ensureAnalysisGenerationReadableLocked(generationID); err != nil {
		return nil, err
	}
	return readAnalysisNodeMetrics(context.Background(), s.db, generationID, ids, s.effectiveWithdrawn())
}

func readAnalysisNodeMetrics(ctx context.Context, reader analysisReadQueryer, generationID int64, ids []string, w *withdrawnRepoSet) ([]graph.AnalysisNodeMetric, error) {
	args := make([]any, 0, len(ids)+1)
	args = append(args, generationID)
	for _, id := range ids {
		args = append(args, id)
	}
	q := `
		SELECT id, node_id, community_id, pagerank, authority, hub
		FROM analysis_nodes
		WHERE generation_id = ? AND node_id IN (` + analysisPlaceholders(len(ids)) + `)`
	if w != nil {
		nodePred, wArgs := w.edgeEndpointNotWithdrawnSQL("node_id", "0")
		q += ` AND ` + nodePred
		args = append(args, wArgs...)
	}
	q += ` ORDER BY node_id`
	rows, err := reader.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]graph.AnalysisNodeMetric, 0, len(ids))
	for rows.Next() {
		node, err := scanAnalysisNode(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, node)
	}
	return result, rows.Err()
}

func (s *Store) ListAnalysisNodeMetrics(generationID int64, limit int, cursorNodeID string) ([]graph.AnalysisNodeMetric, string, error) {
	limit, err := boundedAnalysisLimit(limit)
	if err != nil {
		return nil, "", err
	}
	ctx := s.readContext()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.ensureAnalysisGenerationReadable(ctx, tx, generationID); err != nil {
		return nil, "", err
	}
	q := `
		SELECT id, node_id, community_id, pagerank, authority, hub
		FROM analysis_nodes WHERE generation_id = ? AND node_id > ?`
	args := []any{generationID, cursorNodeID}
	if w := s.effectiveWithdrawn(); w != nil {
		nodePred, wArgs := w.edgeEndpointNotWithdrawnSQL("node_id", "0")
		q += ` AND ` + nodePred
		args = append(args, wArgs...)
	}
	q += ` ORDER BY node_id LIMIT ?`
	args = append(args, limit+1)
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	items := make([]graph.AnalysisNodeMetric, 0, limit+1)
	for rows.Next() {
		node, err := scanAnalysisNode(rows)
		if err != nil {
			return nil, "", err
		}
		items = append(items, node)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = items[len(items)-1].NodeID
	}
	return items, next, nil
}

// beginAnalysisRead holds the active generation and its payload in one read snapshot.
func (s *Store) beginAnalysisRead(ctx context.Context, generationID int64) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if err := s.ensureAnalysisGenerationReadable(ctx, tx, generationID); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func analysisMetricColumn(metric graph.AnalysisMetric) (string, error) {
	switch metric {
	case graph.AnalysisMetricPageRank:
		return "pagerank", nil
	case graph.AnalysisMetricAuthority:
		return "authority", nil
	case graph.AnalysisMetricHub:
		return "hub", nil
	default:
		return "", fmt.Errorf("analysis generation: unsupported metric %q", metric)
	}
}

func analysisMetricValue(node graph.AnalysisNodeMetric, metric graph.AnalysisMetric) float64 {
	switch metric {
	case graph.AnalysisMetricPageRank:
		return node.PageRank
	case graph.AnalysisMetricAuthority:
		return node.Authority
	default:
		return node.Hub
	}
}

func (s *Store) TopAnalysisNodeMetrics(generationID int64, metric graph.AnalysisMetric, limit int, cursor *graph.AnalysisMetricCursor) ([]graph.AnalysisNodeMetric, *graph.AnalysisMetricCursor, error) {
	column, err := analysisMetricColumn(metric)
	if err != nil {
		return nil, nil, err
	}
	limit, err = boundedAnalysisLimit(limit)
	if err != nil {
		return nil, nil, err
	}
	if cursor != nil && (!validAnalysisFloat(cursor.Score) || cursor.RowID <= 0) {
		return nil, nil, fmt.Errorf("analysis generation: invalid metric cursor")
	}
	ctx := s.readContext()
	tx, err := s.beginAnalysisRead(ctx, generationID)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	items, next, err := readTopAnalysisNodeMetrics(ctx, tx, generationID, metric, column, limit, cursor, s.effectiveWithdrawn())
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return items, next, nil
}

// TryTopAnalysisNodeMetrics is the non-blocking counterpart used to fill a
// search's normalization cache. Busy reads must be retried by a later search.
func (s *Store) TryTopAnalysisNodeMetrics(generationID int64, metric graph.AnalysisMetric, limit int, cursor *graph.AnalysisMetricCursor) ([]graph.AnalysisNodeMetric, *graph.AnalysisMetricCursor, error) {
	column, err := analysisMetricColumn(metric)
	if err != nil {
		return nil, nil, err
	}
	limit, err = boundedAnalysisLimit(limit)
	if err != nil {
		return nil, nil, err
	}
	if cursor != nil && (!validAnalysisFloat(cursor.Score) || cursor.RowID <= 0) {
		return nil, nil, fmt.Errorf("analysis generation: invalid metric cursor")
	}
	if !s.writeMu.TryLock() {
		return nil, nil, graph.ErrAnalysisStoreBusy
	}
	defer s.writeMu.Unlock()
	if err := s.ensureAnalysisGenerationReadableLocked(generationID); err != nil {
		return nil, nil, err
	}
	return readTopAnalysisNodeMetrics(context.Background(), s.db, generationID, metric, column, limit, cursor, s.effectiveWithdrawn())
}

func readTopAnalysisNodeMetrics(ctx context.Context, reader analysisReadQueryer, generationID int64, metric graph.AnalysisMetric, column string, limit int, cursor *graph.AnalysisMetricCursor, w *withdrawnRepoSet) ([]graph.AnalysisNodeMetric, *graph.AnalysisMetricCursor, error) {
	query := `SELECT id, node_id, community_id, pagerank, authority, hub FROM analysis_nodes WHERE generation_id = ?`
	args := []any{generationID}
	if cursor != nil {
		query += ` AND (` + column + ` < ? OR (` + column + ` = ? AND id > ?))`
		args = append(args, cursor.Score, cursor.Score, cursor.RowID)
	}
	if w != nil {
		nodePred, wArgs := w.edgeEndpointNotWithdrawnSQL("node_id", "0")
		query += ` AND ` + nodePred
		args = append(args, wArgs...)
	}
	query += ` ORDER BY ` + column + ` DESC, id ASC LIMIT ?`
	args = append(args, limit+1)
	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := make([]graph.AnalysisNodeMetric, 0, limit+1)
	for rows.Next() {
		node, err := scanAnalysisNode(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, node)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *graph.AnalysisMetricCursor
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		next = &graph.AnalysisMetricCursor{Score: analysisMetricValue(last, metric), RowID: last.RowID}
	}
	return items, next, nil
}

func (s *Store) ListAnalysisCommunitySummaries(generationID int64, limit int, cursorID string) ([]graph.AnalysisCommunitySummary, string, error) {
	limit, err := boundedAnalysisLimit(limit)
	if err != nil {
		return nil, "", err
	}
	ctx := s.readContext()
	tx, err := s.beginAnalysisRead(ctx, generationID)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback() }()
	w := s.effectiveWithdrawn()
	hubExpr := `c.hub`
	var args []any
	if w != nil {
		hubPred, hubArgs := w.edgeEndpointNotWithdrawnSQL("c.hub", "0")
		hubExpr = `CASE WHEN c.hub = '' OR (` + hubPred + `) THEN c.hub ELSE '' END`
		args = append(args, hubArgs...)
	}
	q := `
		SELECT c.community_id, c.label, ` + hubExpr + `, c.parent_id, c.size, c.cohesion
		FROM analysis_communities AS c WHERE c.generation_id = ? AND c.community_id > ?`
	args = append(args, generationID, cursorID)
	if w != nil {
		memberPred, memberArgs := w.edgeEndpointNotWithdrawnSQL("a.node_id", "0")
		hubPred2, hubArgs2 := w.edgeEndpointNotWithdrawnSQL("c.hub", "0")
		q += ` AND (EXISTS (SELECT 1 FROM analysis_nodes AS a WHERE a.generation_id = c.generation_id AND a.community_id = c.community_id AND ` + memberPred + `)` +
			` OR (NOT EXISTS (SELECT 1 FROM analysis_nodes AS a0 WHERE a0.generation_id = c.generation_id AND a0.community_id = c.community_id) AND (c.hub = '' OR (` + hubPred2 + `))))`
		args = append(args, memberArgs...)
		args = append(args, hubArgs2...)
	}
	q += ` ORDER BY c.community_id LIMIT ?`
	args = append(args, limit+1)
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	items := make([]graph.AnalysisCommunitySummary, 0, limit+1)
	for rows.Next() {
		var item graph.AnalysisCommunitySummary
		if err := rows.Scan(&item.ID, &item.Label, &item.Hub, &item.ParentID, &item.Size, &item.Cohesion); err != nil {
			rows.Close()
			return nil, "", err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, "", err
	}
	if err := rows.Close(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = items[len(items)-1].ID
	}
	if err := loadAnalysisCommunityFiles(ctx, tx, generationID, items, w); err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	return items, next, nil
}

func loadAnalysisCommunityFiles(ctx context.Context, tx *sql.Tx, generationID int64, items []graph.AnalysisCommunitySummary, w *withdrawnRepoSet) error {
	if len(items) == 0 {
		return nil
	}
	args := make([]any, 0, len(items)+1)
	args = append(args, generationID)
	positions := make(map[string]int, len(items))
	for i := range items {
		args = append(args, items[i].ID)
		positions[items[i].ID] = i
	}
	q := `
		SELECT f.community_id, f.file_path FROM analysis_community_files AS f
		WHERE f.generation_id = ? AND f.community_id IN (` + analysisPlaceholders(len(items)) + `)`
	if w != nil {
		filePred, fileArgs := w.filePathNotWithdrawnSQL("f.file_path", "0")
		q += ` AND ` + filePred
		args = append(args, fileArgs...)
	}
	q += ` ORDER BY f.community_id, f.ordinal`
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, file string
		if err := rows.Scan(&id, &file); err != nil {
			return err
		}
		items[positions[id]].Files = append(items[positions[id]].Files, file)
	}
	return rows.Err()
}

func (s *Store) AnalysisCommunityMembers(generationID int64, communityID string, limit int, cursorNodeID string) ([]graph.AnalysisNodeMetric, string, error) {
	if communityID == "" {
		return nil, "", fmt.Errorf("analysis generation: empty community id")
	}
	limit, err := boundedAnalysisLimit(limit)
	if err != nil {
		return nil, "", err
	}
	ctx := s.readContext()
	tx, err := s.beginAnalysisRead(ctx, generationID)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback() }()
	q := `
		SELECT id, node_id, community_id, pagerank, authority, hub
		FROM analysis_nodes
		WHERE generation_id = ? AND community_id = ? AND node_id > ?`
	args := []any{generationID, communityID, cursorNodeID}
	if w := s.effectiveWithdrawn(); w != nil {
		nodePred, wArgs := w.edgeEndpointNotWithdrawnSQL("node_id", "0")
		q += ` AND ` + nodePred
		args = append(args, wArgs...)
	}
	q += ` ORDER BY node_id LIMIT ?`
	args = append(args, limit+1)
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	items := make([]graph.AnalysisNodeMetric, 0, limit+1)
	for rows.Next() {
		node, err := scanAnalysisNode(rows)
		if err != nil {
			return nil, "", err
		}
		items = append(items, node)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = items[len(items)-1].NodeID
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	return items, next, nil
}

func (s *Store) ListAnalysisProcessSummaries(generationID int64, limit int, cursorID string) ([]graph.AnalysisProcessSummary, string, error) {
	limit, err := boundedAnalysisLimit(limit)
	if err != nil {
		return nil, "", err
	}
	ctx := s.readContext()
	tx, err := s.beginAnalysisRead(ctx, generationID)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback() }()
	w := s.effectiveWithdrawn()
	q := `
		SELECT p.process_id, p.name, p.entry_point, p.step_count, p.score, p.truncated
		FROM analysis_processes AS p WHERE p.generation_id = ? AND p.process_id > ?`
	args := []any{generationID, cursorID}
	if w != nil {
		entryPred, entryArgs := w.edgeEndpointNotWithdrawnSQL("p.entry_point", "0")
		stepPred, stepArgs := w.edgeEndpointNotWithdrawnSQL("n.node_id", "0")
		q += ` AND (p.entry_point = '' OR (` + entryPred + `))` +
			` AND (NOT EXISTS (SELECT 1 FROM analysis_process_steps s0 WHERE s0.generation_id = p.generation_id AND s0.process_id = p.process_id)` +
			` OR EXISTS (SELECT 1 FROM analysis_process_steps s JOIN analysis_nodes n ON n.id = s.node_rowid WHERE s.generation_id = p.generation_id AND s.process_id = p.process_id AND ` + stepPred + `))`
		args = append(args, entryArgs...)
		args = append(args, stepArgs...)
	}
	q += ` ORDER BY p.process_id LIMIT ?`
	args = append(args, limit+1)
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	items := make([]graph.AnalysisProcessSummary, 0, limit+1)
	for rows.Next() {
		var item graph.AnalysisProcessSummary
		var truncated int
		if err := rows.Scan(&item.ID, &item.Name, &item.EntryPoint, &item.StepCount, &item.Score, &truncated); err != nil {
			rows.Close()
			return nil, "", err
		}
		item.Truncated = truncated != 0
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, "", err
	}
	if err := rows.Close(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = items[len(items)-1].ID
	}
	if err := loadAnalysisProcessFiles(ctx, tx, generationID, items, w); err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	return items, next, nil
}

func loadAnalysisProcessFiles(ctx context.Context, tx *sql.Tx, generationID int64, items []graph.AnalysisProcessSummary, w *withdrawnRepoSet) error {
	if len(items) == 0 {
		return nil
	}
	args := make([]any, 0, len(items)+1)
	args = append(args, generationID)
	positions := make(map[string]int, len(items))
	for i := range items {
		args = append(args, items[i].ID)
		positions[items[i].ID] = i
	}
	q := `
		SELECT f.process_id, f.file_path FROM analysis_process_files AS f
		WHERE f.generation_id = ? AND f.process_id IN (` + analysisPlaceholders(len(items)) + `)`
	if w != nil {
		filePred, fileArgs := w.filePathNotWithdrawnSQL("f.file_path", "0")
		q += ` AND ` + filePred
		args = append(args, fileArgs...)
	}
	q += ` ORDER BY f.process_id, f.ordinal`
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, file string
		if err := rows.Scan(&id, &file); err != nil {
			return err
		}
		items[positions[id]].Files = append(items[positions[id]].Files, file)
	}
	return rows.Err()
}

// cursorOrdinal is exclusive. Pass -1 for the first page; the returned cursor
// is the final ordinal in the page and can be fed directly into the next call.
func (s *Store) AnalysisProcessSteps(generationID int64, processID string, limit int, cursorOrdinal int) ([]graph.AnalysisProcessStep, int, error) {
	if processID == "" || cursorOrdinal < -1 {
		return nil, cursorOrdinal, fmt.Errorf("analysis generation: invalid process step cursor")
	}
	limit, err := boundedAnalysisLimit(limit)
	if err != nil {
		return nil, cursorOrdinal, err
	}
	ctx := s.readContext()
	tx, err := s.beginAnalysisRead(ctx, generationID)
	if err != nil {
		return nil, cursorOrdinal, err
	}
	defer func() { _ = tx.Rollback() }()
	q := `
		SELECT s.process_id, n.node_id, s.ordinal, s.depth
		FROM analysis_process_steps s JOIN analysis_nodes n ON n.id = s.node_rowid
		WHERE s.generation_id = ? AND s.process_id = ? AND s.ordinal > ?`
	args := []any{generationID, processID, cursorOrdinal}
	if w := s.effectiveWithdrawn(); w != nil {
		nodePred, wArgs := w.edgeEndpointNotWithdrawnSQL("n.node_id", "0")
		q += ` AND ` + nodePred
		args = append(args, wArgs...)
	}
	q += ` ORDER BY s.ordinal LIMIT ?`
	args = append(args, limit+1)
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, cursorOrdinal, err
	}
	defer rows.Close()
	items := make([]graph.AnalysisProcessStep, 0, limit+1)
	for rows.Next() {
		var item graph.AnalysisProcessStep
		if err := rows.Scan(&item.ProcessID, &item.NodeID, &item.Ordinal, &item.Depth); err != nil {
			return nil, cursorOrdinal, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, cursorOrdinal, err
	}
	next := -1
	if len(items) > limit {
		items = items[:limit]
		next = items[len(items)-1].Ordinal
	}
	if err := tx.Commit(); err != nil {
		return nil, cursorOrdinal, err
	}
	return items, next, nil
}

func (s *Store) AnalysisProcessesForNodes(generationID int64, nodeIDs []string) ([]graph.AnalysisProcessMembership, error) {
	ids, err := sortedUniqueAnalysisStrings(nodeIDs, "node id")
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	ctx := s.readContext()
	tx, err := s.beginAnalysisRead(ctx, generationID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	args := make([]any, 0, len(ids)+1)
	args = append(args, generationID)
	for _, id := range ids {
		args = append(args, id)
	}
	q := `
		SELECT DISTINCT n.node_id, s.process_id
		FROM analysis_process_steps s JOIN analysis_nodes n ON n.id = s.node_rowid
		WHERE s.generation_id = ? AND n.node_id IN (` + analysisPlaceholders(len(ids)) + `)`
	if w := s.effectiveWithdrawn(); w != nil {
		nodePred, wArgs := w.edgeEndpointNotWithdrawnSQL("n.node_id", "0")
		q += ` AND ` + nodePred
		args = append(args, wArgs...)
	}
	q += ` ORDER BY n.node_id, s.process_id`
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]graph.AnalysisProcessMembership, 0)
	for rows.Next() {
		var item graph.AnalysisProcessMembership
		if err := rows.Scan(&item.NodeID, &item.ProcessID); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return items, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return items, nil
}

func validAnalysisConceptDirection(direction graph.AnalysisConceptDirection) bool {
	return direction == graph.AnalysisConceptForward || direction == graph.AnalysisConceptReverse
}

// AnalysisConcepts reads persisted corpus-level identifier stems and
// co-occurrence relations. Concept tokens do not carry repository ownership, so
// during a transient repository withdrawal they remain read-only vocabulary
// hints while every symbol or edge read triggered by concept expansion is still
// filtered by the withdrawal predicate.
func (s *Store) AnalysisConcepts(generationID int64, tokens []string, direction graph.AnalysisConceptDirection) (graph.AnalysisConceptQueryResult, error) {
	if !validAnalysisConceptDirection(direction) {
		return graph.AnalysisConceptQueryResult{}, fmt.Errorf("analysis generation: unsupported concept direction %q", direction)
	}
	ordered, err := sortedUniqueAnalysisStrings(tokens, "concept token")
	if err != nil || len(ordered) == 0 {
		return graph.AnalysisConceptQueryResult{}, err
	}
	ctx := s.readContext()
	tx, err := s.beginAnalysisRead(ctx, generationID)
	if err != nil {
		return graph.AnalysisConceptQueryResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := readAnalysisConcepts(ctx, tx, generationID, ordered, direction)
	if err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return graph.AnalysisConceptQueryResult{}, err
	}
	return result, nil
}

func readAnalysisConcepts(ctx context.Context, tx *sql.Tx, generationID int64, tokens []string, direction graph.AnalysisConceptDirection) (graph.AnalysisConceptQueryResult, error) {
	result := graph.AnalysisConceptQueryResult{Concepts: make([]graph.AnalysisConcept, len(tokens))}
	positions := make(map[string]int, len(tokens))
	args := make([]any, 0, len(tokens)+1)
	args = append(args, generationID)
	for i, token := range tokens {
		result.Concepts[i].Token = token
		positions[token] = i
		args = append(args, token)
	}
	rows, err := tx.QueryContext(ctx, `SELECT token, in_vocabulary FROM analysis_concepts WHERE generation_id = ? AND token IN (`+analysisPlaceholders(len(tokens))+`)`, args...)
	if err != nil {
		return graph.AnalysisConceptQueryResult{}, err
	}
	for rows.Next() {
		var token string
		var vocabulary int
		if err := rows.Scan(&token, &vocabulary); err != nil {
			rows.Close()
			return graph.AnalysisConceptQueryResult{}, err
		}
		result.Concepts[positions[token]].InVocabulary = vocabulary != 0
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return graph.AnalysisConceptQueryResult{}, err
	}
	if err := rows.Close(); err != nil {
		return graph.AnalysisConceptQueryResult{}, err
	}
	column := "token"
	if direction == graph.AnalysisConceptReverse {
		column = "related_token"
	}
	relationRows, err := tx.QueryContext(ctx, `
		SELECT token, related_token, rank FROM analysis_concept_relations
		WHERE generation_id = ? AND `+column+` IN (`+analysisPlaceholders(len(tokens))+`)
		ORDER BY token, rank, related_token`, args...)
	if err != nil {
		return graph.AnalysisConceptQueryResult{}, err
	}
	defer relationRows.Close()
	for relationRows.Next() {
		var relation graph.AnalysisConceptRelation
		if err := relationRows.Scan(&relation.Token, &relation.RelatedToken, &relation.Rank); err != nil {
			return graph.AnalysisConceptQueryResult{}, err
		}
		result.Relations = append(result.Relations, relation)
	}
	return result, relationRows.Err()
}

func (s *Store) ListAnalysisConcepts(generationID int64, limit int, cursorToken string) (graph.AnalysisConceptQueryResult, string, error) {
	limit, err := boundedAnalysisLimit(limit)
	if err != nil {
		return graph.AnalysisConceptQueryResult{}, "", err
	}
	ctx := s.readContext()
	tx, err := s.beginAnalysisRead(ctx, generationID)
	if err != nil {
		return graph.AnalysisConceptQueryResult{}, "", err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
		SELECT token FROM analysis_concepts WHERE generation_id = ? AND token > ?
		ORDER BY token LIMIT ?`, generationID, cursorToken, limit+1)
	if err != nil {
		return graph.AnalysisConceptQueryResult{}, "", err
	}
	tokens := make([]string, 0, limit+1)
	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			rows.Close()
			return graph.AnalysisConceptQueryResult{}, "", err
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return graph.AnalysisConceptQueryResult{}, "", err
	}
	if err := rows.Close(); err != nil {
		return graph.AnalysisConceptQueryResult{}, "", err
	}
	next := ""
	if len(tokens) > limit {
		tokens = tokens[:limit]
		next = tokens[len(tokens)-1]
	}
	var result graph.AnalysisConceptQueryResult
	if len(tokens) > 0 {
		result, err = readAnalysisConcepts(ctx, tx, generationID, tokens, graph.AnalysisConceptForward)
		if err != nil {
			return result, next, err
		}
	}
	if err := tx.Commit(); err != nil {
		return graph.AnalysisConceptQueryResult{}, "", err
	}
	return result, next, nil
}

func (s *Store) LoadAnalysisBlob(generationID int64, component graph.AnalysisBlobComponent) ([]byte, bool, error) {
	if !validAnalysisBlobComponent(component) {
		return nil, false, fmt.Errorf("analysis generation: unsupported blob component %q", component)
	}
	// Pre-withdrawal CSR/Leiden blobs embed node IDs across all repositories;
	// treat them as a cache miss on filtered handles while any repo is withdrawn.
	if s.effectiveWithdrawn() != nil {
		return nil, false, nil
	}
	ctx := s.readContext()
	tx, err := s.beginAnalysisRead(ctx, generationID)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var payload []byte
	err = tx.QueryRowContext(ctx, `SELECT payload FROM analysis_blobs WHERE generation_id = ? AND component = ?`, generationID, string(component)).Scan(&payload)
	if err != nil && err != sql.ErrNoRows {
		return nil, false, err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return nil, false, commitErr
	}
	return payload, err == nil, nil
}
