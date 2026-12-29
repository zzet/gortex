package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

// unresolvedEdgeSource walks the handle's unresolved edges in row id order, each
// with its target's text. edges_by_unresolved (view_gen) holds those rows and no
// others, so a sparse generation never reads through another one's backlog.
//
// Placeholders of the fn-value gate are left out: the master resolver can never
// bind them (EdgesWithUnresolvedTarget).
const (
	unresolvedEdgeSource = `edges INDEXED BY edges_by_unresolved
CROSS JOIN symbol_ids AS target ON target.key = to_key
WHERE is_unresolved = 1 AND view_gen = ?`
	notFnValuePlaceholder = ` AND NOT (target.text >= 'unresolved::fnvalue::' AND target.text < 'unresolved::fnvalue:;')
  AND target.text NOT LIKE '%::unresolved::fnvalue::%'`
)

// edgeSourceRepoSQL is the repository of an edge's source.
const edgeSourceRepoSQL = `(SELECT repo FROM symbol_ids WHERE key = from_key)`

// unresolvedWaterMarkSQL walks the handle's own frontier to one end. direction
// is `DESC` for the high-water mark and `ASC` for the low.
func unresolvedWaterMarkSQL(direction string) string {
	return `SELECT id FROM ` + unresolvedEdgeSource + notFnValuePlaceholder + `
ORDER BY id ` + direction + `
LIMIT 1`
}

// unresolvedEdgePageSQL is one bounded keyset page. extra carries the optional
// terminal-skip and scope predicates, each already prefixed with ` AND `; its
// parameters bind after the rowid bounds and before the row limit.
func unresolvedEdgePageSQL(extra string) string {
	return `SELECT id, ` + lookupEdgeCols + ` FROM ` + unresolvedEdgeSource + `
  AND id > ? AND id <= ?` + notFnValuePlaceholder + extra + `
ORDER BY id
LIMIT ?`
}

var _ graph.UnresolvedEdgePager = (*Store)(nil)

// BeginUnresolvedEdgeScan captures a stable rowid window. Reindexing an edge
// may delete and insert its row; the replacement receives a larger id and
// therefore cannot be visited twice by the same resolver pass.
//
// A derived generation also captures the LOW end, so its pass is bounded below
// by its own first row rather than by the base corpus's. Generation 0 owns the
// whole frontier and leaves it at 0.
//
// PendingBefore is deliberately unknown for a non-empty frontier. Computing
// it with COUNT(*) made every warm scoped resolve walk the entire unresolved
// partial index before the first scoped page could run. The descending id
// probe stops after one indexed entry; the resolver derives the exact
// diagnostic count while consuming pages.
func (s *Store) BeginUnresolvedEdgeScan(ctx context.Context) (graph.UnresolvedEdgeScan, error) {
	scan := graph.UnresolvedEdgeScan{PendingBefore: -1}
	err := s.db.QueryRowContext(ctx, unresolvedWaterMarkSQL(`DESC`), s.viewGen).Scan(&scan.HighWaterID)
	if errors.Is(err, sql.ErrNoRows) {
		scan.PendingBefore = 0
		return scan, nil
	}
	if err != nil || s.viewGen == baseViewGeneration {
		return scan, err
	}
	err = s.db.QueryRowContext(ctx, unresolvedWaterMarkSQL(`ASC`), s.viewGen).Scan(&scan.LowWaterID)
	if errors.Is(err, sql.ErrNoRows) {
		return scan, nil
	}
	return scan, err
}

// ReadUnresolvedEdgePage returns one row- and byte-bounded keyset page. The
// byte bound is measured from the encoded row plus scalar/string fields before
// Meta is decoded; one individually oversized row is admitted to guarantee
// cursor progress.
func (s *Store) ReadUnresolvedEdgePage(ctx context.Context, scan graph.UnresolvedEdgeScan, afterID int64, maxRows, maxBytes int) (graph.UnresolvedEdgePage, error) {
	if maxRows <= 0 {
		maxRows = 2048
	}
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	page := graph.UnresolvedEdgePage{NextID: afterID}
	if afterID >= scan.HighWaterID || scan.HighWaterID == 0 {
		page.Exhausted = true
		return page, nil
	}
	// The cursor the caller keeps stays its own; only the row the statement
	// starts after is lifted to the scan's floor, so a pass that begins at 0
	// never looks below the generation it is pinned to.
	lowerBound := afterID
	if floor := scan.LowWaterID - 1; floor > lowerBound {
		lowerBound = floor
	}

	extra := ""
	args := []any{s.viewGen, lowerBound, scan.HighWaterID}
	anchorIn := func(column string) (string, []any) {
		if len(scan.ScopeAnchors) == 0 {
			return "", nil
		}
		clause := column + ` IN (`
		anchorArgs := make([]any, 0, len(scan.ScopeAnchors))
		for i, anchor := range scan.ScopeAnchors {
			if i > 0 {
				clause += `,`
			}
			clause += `?`
			anchorArgs = append(anchorArgs, anchor)
		}
		return clause + `)`, anchorArgs
	}
	if scan.SkipTerminal {
		// The durable stamp lives in the promoted resolve_terminal column,
		// so a scoped pass's terminal skip runs at the store instead of
		// loading + decoding the row first. NULL (never-stamped /
		// pre-promotion) always passes. A stamped row anchored to a scope
		// repo in either endpoint stays included, tested on the repo and
		// unresolved_repo columns of symbol_ids (SQL mirrors of the Go
		// prefix helpers, parity-asserted); stub-qualified targets read as
		// NULL there and fail open to the exact in-memory rule.
		cond := `(resolve_terminal IS NOT 1 OR target.unresolved_repo IS NULL`
		if fromIn, fromArgs := anchorIn(edgeSourceRepoSQL); fromIn != "" {
			cond += ` OR ` + fromIn
			args = append(args, fromArgs...)
		}
		if toIn, toArgs := anchorIn(`target.unresolved_repo`); toIn != "" {
			cond += ` OR ` + toIn
			args = append(args, toArgs...)
		}
		cond += `)`
		extra += ` AND ` + cond
	}
	if scan.ScopeFilter && len(scan.ScopeAnchors) > 0 {
		// Scoped-pass pushdown of edgeInResolveScope: keep when the source
		// repo is in scope, the target is bare (''), the target's unresolved
		// repo qualifier is in scope, or the shape is one only Go can parse
		// (NULL — fail open). Rows dropped here are exactly the rows the
		// consumer's filterPendingByScope would drop; the in-memory filter
		// still runs and remains the authority.
		cond := `(target.unresolved_repo IS NULL OR target.unresolved_repo = ''`
		if fromIn, fromArgs := anchorIn(edgeSourceRepoSQL); fromIn != "" {
			cond += ` OR ` + fromIn
			args = append(args, fromArgs...)
		}
		if toIn, toArgs := anchorIn(`target.unresolved_repo`); toIn != "" {
			cond += ` OR ` + toIn
			args = append(args, toArgs...)
		}
		cond += `)`
		extra += ` AND ` + cond
	}
	if scan.SourceOnly {
		if fromIn, fromArgs := anchorIn(edgeSourceRepoSQL); fromIn != "" {
			extra += ` AND ` + fromIn
			args = append(args, fromArgs...)
		}
	}
	if len(scan.Kinds) > 0 {
		extra += ` AND kind IN (` + inPlaceholders(len(scan.Kinds)) + `)`
		for _, kind := range scan.Kinds {
			args = append(args, string(kind))
		}
	}
	if scan.MetaContains != "" {
		extra += ` AND meta IS NOT NULL AND instr(CAST(meta AS BLOB), CAST(? AS BLOB)) > 0`
		args = append(args, []byte(scan.MetaContains))
	}
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		extra += ` AND ` + edgePred
		args = append(args, wArgs...)
	}
	args = append(args, maxRows)
	query := unresolvedEdgePageSQL(extra)
	indexed := s.edgeGenerationIndexPresent()
	rowsRead, bytesUsed := 0, 0
	byteStopped := false
	// The scope and terminal filters can drop almost every row, so the row limit
	// does not bound what one statement reads. Each statement stops at the
	// row-id window, which ends its read snapshot, and the page continues.
	for lowerBound < scan.HighWaterID && rowsRead < maxRows && !byteStopped {
		end := min(scan.HighWaterID, lowerBound+edgeRowIDScanWindow)
		args[1], args[2], args[len(args)-1] = lowerBound, end, maxRows-rowsRead
		var err error
		if byteStopped, err = s.readUnresolvedEdgeWindow(ctx, query, args, &page, &rowsRead, &bytesUsed, maxBytes); err != nil {
			return page, err
		}
		if lowerBound, err = s.edgesLightGapEnd(ctx, s.db, indexed, end, scan.HighWaterID); err != nil {
			return page, err
		}
	}
	page.Exhausted = page.NextID >= scan.HighWaterID || (!byteStopped && rowsRead < maxRows)
	return page, nil
}

// readUnresolvedEdgeWindow appends the rows of one statement to page. It
// reports whether the page reached its byte bound. A row that names a lost text
// counts, and gives no edge.
func (s *Store) readUnresolvedEdgeWindow(ctx context.Context, query string, args []any, page *graph.UnresolvedEdgePage, rowsRead, bytesUsed *int, maxBytes int) (bool, error) {
	read := s.newEdgeReader()
	rows, err := s.db.QueryContext(ctx, read.sql(query), args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		id, edge, encodedBytes, scanErr := read.scanUnresolved(rows)
		if scanErr != nil {
			return false, scanErr
		}
		page.NextID = id
		*rowsRead++
		if edge != nil {
			page.Edges = append(page.Edges, edge)
		}
		*bytesUsed += encodedBytes
		if *bytesUsed >= maxBytes {
			return true, nil
		}
	}
	return false, rows.Err()
}

// scanUnresolved reads a row of an id and lookupEdgeCols, and measures it. The edge
// is nil when a text it names is lost.
func (r *edgeReader) scanUnresolved(rows rowScanner) (id int64, edge *graph.Edge, encodedBytes int, err error) {
	row := analysisEdgePageScanner{rows: rows}
	if edge, err = r.scanAny(&row); err != nil {
		return 0, nil, 0, fmt.Errorf("scan unresolved edge %d: %w", row.id, err)
	}
	if edge == nil {
		return row.id, nil, 0, nil
	}
	encodedBytes = 192 + len(edge.From) + len(edge.To) + len(edge.Kind) +
		len(edge.FilePath) + len(edge.ConfidenceLabel) + len(edge.Origin) +
		len(edge.Tier) + len(r.meta)
	return row.id, edge, encodedBytes, nil
}
