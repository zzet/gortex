package store_sqlite

import (
	"context"
	"database/sql"

	"github.com/zzet/gortex/internal/graph"
)

// graphExportNodesSQL reads the summary rows of the requested repositories.
// The requested prefixes drive the read (CROSS JOIN), so it probes a
// repo-leading index instead of scanning the generation. nodes_by_repo_kind is
// always live, so a cold bulk load that drops nodes_by_repo still has one.
var graphExportNodesSQL = `
WITH requested(prefix) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?1)
)
SELECT ` + qualifiedNodeColumns("n", lookupNodeSummaryCols) + `
FROM requested AS r
CROSS JOIN nodes AS n ON n.repo_prefix = r.prefix
WHERE n.view_gen = ?2`

// graphExportEdgesSQL reads every edge whose both endpoints are requested-repo
// nodes, the same rule the in-memory filter applies. Edges are driven from the
// scoped node ids through edges_by_from; the unary + keeps the target
// membership a filter, because as an index term it turns into one (from, to)
// pair probe per scoped node pair.
const graphExportEdgesSQL = `
WITH requested(prefix) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?1)
), scoped(id, key) AS MATERIALIZED (
    SELECT n.id, known.key FROM requested AS r
    CROSS JOIN nodes AS n ON n.repo_prefix = r.prefix
    CROSS JOIN symbol_ids AS known ON known.text = n.id
    WHERE n.view_gen = ?2
)
SELECT s.id, ` + qualifiedToText + `, e.kind, ` + qualifiedFileText + `, e.line,
       e.confidence, e.confidence_label, e.origin, e.tier, (e.cross_repo != 0)
FROM scoped AS s
CROSS JOIN edges AS e ON e.view_gen = ?2 AND e.from_key = s.key
WHERE +e.to_key IN (SELECT key FROM scoped)`

// ReadScopedGraphExport streams the summary nodes of the given repositories
// and the edges between them from one read transaction, so the node and edge
// sides describe the same snapshot. Edges carry the brief response columns and
// no metadata. A visitor returning false stops the read without error. An
// empty repository list reads nothing.
func (s *Store) ReadScopedGraphExport(ctx context.Context, repos []string, node func(*graph.Node) bool, edge func(*graph.Edge) bool) error {
	if w := s.effectiveWithdrawn(); w != nil {
		filtered := make([]string, 0, len(repos))
		for _, repo := range repos {
			if !w.has(repo) {
				filtered = append(filtered, repo)
			}
		}
		repos = filtered
	}
	reposJSON, ok := projectionJSON(repos)
	if !ok {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	more, err := readGraphExportNodes(ctx, tx, reposJSON, s.viewGen, node)
	if err != nil || !more {
		return err
	}
	if err := s.readGraphExportEdges(ctx, tx, reposJSON, edge); err != nil {
		return err
	}
	return tx.Commit()
}

func readGraphExportNodes(ctx context.Context, tx *sql.Tx, reposJSON string, gen int64, visit func(*graph.Node) bool) (bool, error) {
	rows, err := tx.QueryContext(ctx, graphExportNodesSQL, reposJSON, gen)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		n, err := scanNodeSummary(rows)
		if err != nil {
			return false, err
		}
		if !visit(n) {
			return false, rows.Err()
		}
	}
	return true, rows.Err()
}

// readGraphExportEdges applies the structural read filter every other edge
// read applies, so a scoped dump never returns a legacy row the unscoped dump
// hides.
func (s *Store) readGraphExportEdges(ctx context.Context, tx *sql.Tx, reposJSON string, visit func(*graph.Edge) bool) error {
	rows, err := tx.QueryContext(ctx, graphExportEdgesSQL, reposJSON, s.viewGen)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		e := &graph.Edge{}
		var label, origin, tier sql.NullString
		var confidence sql.NullFloat64
		if err := rows.Scan(&e.From, &e.To, &e.Kind, &e.FilePath, &e.Line,
			&confidence, &label, &origin, &tier, &e.CrossRepo); err != nil {
			return err
		}
		e.Confidence, e.ConfidenceLabel, e.Origin, e.Tier = confidence.Float64, label.String, origin.String, tier.String
		if graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
			s.noteStructuralReadDrop(graph.StructuralPathSQLiteLightRead, e)
			continue
		}
		if !visit(e) {
			return rows.Err()
		}
	}
	return rows.Err()
}
