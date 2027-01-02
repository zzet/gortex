package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	modernsqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// builtinSeenKey namespaces a materialised builtin stub by the generation it
// was written into.
func builtinSeenKey(viewGen int64, id string) string {
	return strconv.FormatInt(viewGen, 10) + "\x00" + id
}

// view_gen leads both insert column lists: it is part of the nodes primary key
// and of the edges dedup key, and every writer binds the handle's pinned
// generation for it. It is NOT part of the read column lists — reads scan a row
// into a graph.Node / graph.Edge, which carry no generation.
const (
	nodeInsertColumns = viewGenColumnName + ", " + lookupNodeCols
	nodeInsertParams  = 36
	// The package-private compatibility writer retains the conservative shape.
	nodeInsertChunkSize = 35
	// AddBatch uses the runtime SQLite variable limit, but never lets one node
	// statement retain more than 256 rows or the shared byte cap below.
	nodeInsertMaxChunkSize = 256

	edgeInsertColumns = viewGenColumnName + ", from_key, to_key, kind, file_key, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source, is_unresolved"
	edgeInsertParams  = 16
	// The package-private compatibility writer retains the conservative shape.
	// Edges carry half as many parameters as nodes, so the same variable and
	// byte budgets permit twice as many rows per statement.
	edgeInsertMaxChunkSize = 512

	// SQLite historically defaulted to 999 variables. Modern builds allow far
	// more, but row and byte caps keep statement preparation and driver argument
	// retention bounded even when SQLITE_LIMIT_VARIABLE_NUMBER is very large.
	sqliteFallbackVariableLimit = 999
	sqliteBatchVariableHeadroom = 16
	sqliteBatchVariableHardCap  = 8192
	sqliteBatchMaxBoundBytes    = 4 << 20
)

// nodeUpsertClause is shared by the single-row prepared statement and the
// bounded multi-row AddBatch writer. Keeping one conflict predicate preserves
// exact no-op/change semantics across both paths. The conflict target names the
// whole nodes primary key: a write for one generation must update that
// generation's row, never another's.
//
// A shared annotation node is written by every file that uses it, and a whole
// index keeps the copy from the smallest file path, so a larger path never
// replaces a smaller one here. The indexer also asks for the synthetic flag
// (isSharedAnnotationNode), which is inside the encoded meta blob and cannot be
// read cheaply in SQL. The ID shape is enough: the ID of a declared type starts
// with its own file path, so two rows with that ID never differ in file_path.
// A license and a CODEOWNERS owner are shared the same way, by their kind.
const nodeUpsertClause = ` ON CONFLICT(id, view_gen) DO UPDATE SET
kind=excluded.kind, name=excluded.name, qual_name=excluded.qual_name,
file_path=excluded.file_path, start_line=excluded.start_line, end_line=excluded.end_line,
start_column=excluded.start_column, end_column=excluded.end_column,
language=excluded.language, repo_prefix=excluded.repo_prefix,
workspace_id=excluded.workspace_id, project_id=excluded.project_id,
signature=excluded.signature, visibility=excluded.visibility, doc=excluded.doc,
external=excluded.external, return_type=excluded.return_type,
is_async=excluded.is_async, is_static=excluded.is_static,
is_abstract=excluded.is_abstract, is_exported=excluded.is_exported,
updated_at=excluded.updated_at, data_class=excluded.data_class,
semantic_type=excluded.semantic_type, semantic_source=excluded.semantic_source,
clone_sig=COALESCE(excluded.clone_sig, nodes.clone_sig),
entry_point=excluded.entry_point, entry_point_kind=excluded.entry_point_kind, meta=excluded.meta,
search_signature=excluded.search_signature, search_qual_name=excluded.search_qual_name,
search_doc=excluded.search_doc, search_metadata_suppressed=excluded.search_metadata_suppressed,
section_text=excluded.section_text
WHERE NOT (excluded.kind = nodes.kind AND
      (excluded.kind IN ('license', 'team') OR (excluded.kind = 'type' AND instr(excluded.id, 'annotation::') > 0)) AND
      nodes.file_path <> '' AND excluded.file_path <> '' AND nodes.file_path < excluded.file_path) AND (
      nodes.kind IS NOT excluded.kind OR nodes.name IS NOT excluded.name OR
      nodes.qual_name IS NOT excluded.qual_name OR nodes.file_path IS NOT excluded.file_path OR
      nodes.start_line IS NOT excluded.start_line OR nodes.end_line IS NOT excluded.end_line OR
      nodes.start_column IS NOT excluded.start_column OR nodes.end_column IS NOT excluded.end_column OR
      nodes.language IS NOT excluded.language OR nodes.repo_prefix IS NOT excluded.repo_prefix OR
      nodes.workspace_id IS NOT excluded.workspace_id OR nodes.project_id IS NOT excluded.project_id OR
      nodes.signature IS NOT excluded.signature OR nodes.visibility IS NOT excluded.visibility OR
      nodes.doc IS NOT excluded.doc OR nodes.external IS NOT excluded.external OR
      nodes.return_type IS NOT excluded.return_type OR nodes.is_async IS NOT excluded.is_async OR
      nodes.is_static IS NOT excluded.is_static OR nodes.is_abstract IS NOT excluded.is_abstract OR
      nodes.is_exported IS NOT excluded.is_exported OR nodes.updated_at IS NOT excluded.updated_at OR
      nodes.data_class IS NOT excluded.data_class OR nodes.semantic_type IS NOT excluded.semantic_type OR
      nodes.semantic_source IS NOT excluded.semantic_source OR
      (excluded.clone_sig IS NOT NULL AND nodes.clone_sig IS NOT excluded.clone_sig) OR
      nodes.entry_point IS NOT excluded.entry_point OR
      nodes.entry_point_kind IS NOT excluded.entry_point_kind OR
      nodes.search_signature IS NOT excluded.search_signature OR
      nodes.search_qual_name IS NOT excluded.search_qual_name OR
      nodes.search_doc IS NOT excluded.search_doc OR
      nodes.search_metadata_suppressed IS NOT excluded.search_metadata_suppressed OR
      nodes.section_text IS NOT excluded.section_text OR
      nodes.meta IS NOT excluded.meta)`

type sqliteAddBatchStats struct {
	targetNodeChanged      bool
	nodeStatements         int
	edgeStatements         int // INSERT statements only; excludes collision handling.
	nodeRowsChanged        int
	edgeRowsInserted       int
	analysisNodeStatements int
	analysisEdgeStatements int
}

// sqliteBatchVariableLimitLocked reads the actual runtime limit from the
// writer connection. Coordinated cold loading has a pinned connection, so the
// probe and every subsequent AddBatch transaction observe the same limit.
// The hard cap is a memory policy, not a SQLite assumption.
func (s *Store) sqliteBatchVariableLimitLocked() int {
	limit, _ := s.sqliteBatchVariableLimitLockedContext(context.Background())
	return limit
}

func (s *Store) sqliteBatchVariableLimitLockedContext(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.batchVariableLimit > 0 {
		return s.batchVariableLimit, nil
	}
	limit := sqliteFallbackVariableLimit
	conn, release, err := s.acquireWriteConnContext(ctx)
	if err != nil {
		return limit, err
	}
	observed, probeErr := modernsqlite.Limit(conn, int(sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER), -1)
	if err := errors.Join(ctx.Err(), release()); err != nil {
		return limit, err
	}
	if probeErr == nil && observed > 0 {
		limit = observed
	}
	if limit > sqliteBatchVariableHardCap {
		limit = sqliteBatchVariableHardCap
	}
	s.batchVariableLimit = limit
	return limit, nil
}

func batchRowsForVariableLimit(variableLimit, paramsPerRow, maxRows int) int {
	usable := variableLimit - sqliteBatchVariableHeadroom
	if usable < paramsPerRow {
		return 1
	}
	rows := usable / paramsPerRow
	if rows > maxRows {
		rows = maxRows
	}
	if rows < 1 {
		return 1
	}
	return rows
}

func sqliteBoundArgsBytes(args []any) int {
	bytes := 0
	for _, arg := range args {
		// Count driver/interface retention as well as variable payload. This is
		// deliberately conservative; the cap protects memory, not wire format.
		bytes += 16
		switch value := arg.(type) {
		case string:
			bytes += len(value)
		case []byte:
			bytes += len(value)
		case nil:
		case bool:
			bytes++
		default:
			bytes += 8
		}
	}
	return bytes
}

func tooManySQLVariables(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "too many sql variables")
}

// lowerBatchVariableLimit halves the failed statement shape and persists a
// conservative inferred limit. The next AddBatch therefore avoids repeating
// an oversized prepare even if a connection-specific runtime limit was lower
// than the initial writer probe.
func lowerBatchVariableLimit(variableLimit *int, paramsPerRow, failedRows int) int {
	rows := failedRows / 2
	if rows < 1 {
		rows = 1
	}
	inferred := rows*paramsPerRow + sqliteBatchVariableHeadroom
	if inferred < *variableLimit {
		*variableLimit = inferred
	}
	return rows
}

func appendNodeInsertArgs(args []any, viewGen int64, n *graph.Node) ([]any, error) {
	promoted, blobMeta := extractPromotedMeta(WithoutCloneTransportMeta(n.Meta))
	metaBlob, err := encodeMeta(blobMeta)
	if err != nil {
		return nil, err
	}
	return append(args,
		viewGen,
		n.ID, string(n.Kind), n.Name, n.QualName, n.FilePath,
		n.StartLine, n.EndLine, n.StartColumn, n.EndColumn, n.Language,
		n.RepoPrefix, n.WorkspaceID, n.ProjectID,
		promoted.sig, promoted.vis, promoted.doc, promoted.external, promoted.returnType,
		promoted.isAsync, promoted.isStatic, promoted.isAbstract, promoted.isExported, promoted.updatedAt,
		promoted.dataClass, promoted.semanticType, promoted.semanticSource, promoted.cloneSig,
		promoted.entryPoint, promoted.entryPointKind, metaBlob,
		promoted.searchSig, promoted.searchQualName, promoted.searchDoc,
		promoted.searchSuppressed, promoted.sectionText,
	), nil
}

func appendEdgeInsertArgs(args []any, viewGen int64, e *graph.Edge, keys edgeKeys) ([]any, error) {
	promoted, blobMeta := extractPromotedEdgeMeta(e.Meta)
	metaBlob, err := encodeMeta(blobMeta)
	if err != nil {
		return nil, err
	}
	var crossRepo int64
	if e.CrossRepo {
		crossRepo = 1
	}
	k, err := keys.of(e)
	if err != nil {
		return nil, err
	}
	return append(args,
		viewGen,
		k.from, k.to, string(k.kind), k.file, k.line,
		e.Confidence, e.ConfidenceLabel, e.Origin, e.Tier,
		crossRepo, metaBlob, promoted.resolveTerminal, promoted.resolveTerminalReason, promoted.semanticSource,
		unresolvedFlag(e.To),
	), nil
}

// edgeInsertReturning reports the rows an insert added, as an edgeIdentityKeys.
const edgeInsertReturning = ` RETURNING from_key, to_key, kind, file_key, line`

// unresolvedFlag is the is_unresolved value of an edge to target.
func unresolvedFlag(target string) int64 {
	if graph.IsUnresolvedTarget(target) {
		return 1
	}
	return 0
}

func multiValues(rows, params int) string {
	var values strings.Builder
	values.Grow(rows * (params*2 + 2))
	for row := 0; row < rows; row++ {
		if row > 0 {
			values.WriteByte(',')
		}
		values.WriteByte('(')
		for param := 0; param < params; param++ {
			if param > 0 {
				values.WriteByte(',')
			}
			values.WriteByte('?')
		}
		values.WriteByte(')')
	}
	return values.String()
}

// sqliteTargetNodeChanges collects only statement-accepted rows for an
// observed point write. Ordinary writers keep their existing projections.
type sqliteTargetNodeChanges struct {
	path   string
	target map[string]bool
	other  map[string]bool
}

func (o *sqliteTargetNodeChanges) scan(rows *sql.Rows, id *string) error {
	if o == nil {
		return rows.Scan(id)
	}
	var path string
	if err := rows.Scan(id, &path); err != nil {
		return err
	}
	if path == o.path {
		o.target[*id] = true
	} else {
		o.other[*id] = true
	}
	return nil
}

// SQLite does not promise RETURNING row order. For an identity changed by
// both paths, read its final owner in the same writer transaction.
func (o *sqliteTargetNodeChanges) ownsFinalRow(ctx context.Context, tx *sql.Tx, viewGen int64) bool {
	if o == nil {
		return false
	}
	var mixed []string
	for id := range o.target {
		if !o.other[id] {
			return true
		}
		mixed = append(mixed, id)
	}
	if len(mixed) == 0 {
		return false
	}
	current, err := mutationNodeIdentitiesTxContext(ctx, tx, viewGen, mixed)
	if err != nil {
		return false
	}
	for _, identity := range current {
		if identity.filePath == o.path {
			return true
		}
	}
	return false
}

func insertNodeChunksTx(tx *sql.Tx, viewGen int64, nodes []*graph.Node, returnChanged bool) (rowsChanged, statements int, changedIDs map[string]int, err error) {
	variableLimit := sqliteFallbackVariableLimit
	return insertNodeChunksTxLimited(tx, viewGen, nodes, returnChanged, &variableLimit)
}

func insertNodeChunksTxLimited(tx *sql.Tx, viewGen int64, nodes []*graph.Node, returnChanged bool, variableLimit *int) (rowsChanged, statements int, changedIDs map[string]int, err error) {
	return insertNodeChunksTxWithConflict(tx, viewGen, nodes, returnChanged, variableLimit, nodeUpsertClause)
}

// Generated fallback sentinels use DO NOTHING rather than the real-node upsert:
// materialization must never replace an explicit or already stored node.
func insertNodeChunksTxWithConflict(tx *sql.Tx, viewGen int64, nodes []*graph.Node, returnChanged bool, variableLimit *int, conflict string) (rowsChanged, statements int, changedIDs map[string]int, err error) {
	return insertNodeChunksTxWithConflictContext(context.Background(), tx, viewGen, nodes, returnChanged, variableLimit, conflict, nil)
}

func insertNodeChunksTxWithConflictContext(ctx context.Context, tx *sql.Tx, viewGen int64, nodes []*graph.Node, returnChanged bool, variableLimit *int, conflict string, observed *sqliteTargetNodeChanges) (rowsChanged, statements int, changedIDs map[string]int, err error) {
	if returnChanged {
		changedIDs = make(map[string]int)
	}
	if variableLimit == nil || *variableLimit <= 0 {
		fallback := sqliteFallbackVariableLimit
		variableLimit = &fallback
	}

	rowLimit := batchRowsForVariableLimit(*variableLimit, nodeInsertParams, nodeInsertMaxChunkSize)
	var fullStmt *sql.Stmt
	defer func() {
		if fullStmt != nil {
			err = errors.Join(err, fullStmt.Close())
		}
	}()

	for pos := 0; pos < len(nodes); {
		if err := ctx.Err(); err != nil {
			return rowsChanged, statements, changedIDs, err
		}
		chunkStart := pos
		chunk := make([]*graph.Node, 0, rowLimit)
		args := make([]any, 0, rowLimit*nodeInsertParams)
		argBytes := 0
		for pos < len(nodes) && len(chunk) < rowLimit {
			if err := ctx.Err(); err != nil {
				return rowsChanged, statements, changedIDs, err
			}
			node := nodes[pos]
			if node == nil || node.ID == "" || graph.IsProxyNode(node) {
				pos++
				continue
			}
			candidate, appendErr := appendNodeInsertArgs(args, viewGen, node)
			if appendErr != nil {
				return rowsChanged, statements, changedIDs, appendErr
			}
			rowBytes := sqliteBoundArgsBytes(candidate[len(args):])
			if len(chunk) > 0 && argBytes+rowBytes > sqliteBatchMaxBoundBytes {
				break
			}
			pos++
			args = candidate
			argBytes += rowBytes
			chunk = append(chunk, node)
		}
		if len(chunk) == 0 {
			continue
		}

		query := `INSERT INTO nodes (` + nodeInsertColumns + `) VALUES ` + multiValues(len(chunk), nodeInsertParams) + conflict
		if returnChanged {
			query += ` RETURNING id`
			if observed != nil {
				query += `, file_path`
			}
		}
		statements++

		retryAtLowerLimit := func(queryErr error) bool {
			if !tooManySQLVariables(queryErr) || len(chunk) <= 1 {
				return false
			}
			rowLimit = lowerBatchVariableLimit(variableLimit, nodeInsertParams, len(chunk))
			pos = chunkStart
			if fullStmt != nil {
				_ = fullStmt.Close()
				fullStmt = nil
			}
			return true
		}

		var stmt *sql.Stmt
		if len(chunk) == rowLimit {
			if fullStmt == nil {
				fullStmt, err = tx.PrepareContext(ctx, query)
				if err != nil {
					if retryAtLowerLimit(err) {
						continue
					}
					return rowsChanged, statements, changedIDs, err
				}
			}
			stmt = fullStmt
		}

		if returnChanged {
			rowsAt := rowsChanged
			var rows *sql.Rows
			if stmt != nil {
				rows, err = stmt.QueryContext(ctx, args...)
			} else {
				rows, err = tx.QueryContext(ctx, query, args...)
			}
			if err != nil {
				if retryAtLowerLimit(err) {
					continue
				}
				return rowsChanged, statements, changedIDs, err
			}
			for rows.Next() {
				var id string
				if scanErr := observed.scan(rows, &id); scanErr != nil {
					_ = rows.Close()
					return rowsChanged, statements, changedIDs, scanErr
				}
				rowsChanged++
				changedIDs[id]++
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				_ = rows.Close()
				return rowsChanged, statements, changedIDs, rowsErr
			}
			if closeErr := rows.Close(); closeErr != nil {
				return rowsChanged, statements, changedIDs, closeErr
			}
			nodeRowsWritten.Add(int64(rowsChanged - rowsAt))
			continue
		}

		var result sql.Result
		if stmt != nil {
			result, err = countNodeWrite(stmt.ExecContext(ctx, args...))
		} else {
			result, err = countNodeWrite(tx.ExecContext(ctx, query, args...))
		}
		if err != nil {
			if retryAtLowerLimit(err) {
				continue
			}
			return rowsChanged, statements, changedIDs, err
		}
		changed, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			return rowsChanged, statements, changedIDs, rowsErr
		}
		rowsChanged += int(changed)
	}
	return rowsChanged, statements, changedIDs, nil
}

func insertEdgeChunksTx(tx *sql.Tx, viewGen int64, edges []*graph.Edge, returnInserted bool) (rowsInserted, statements int, insertedRows insertedEdges, err error) {
	variableLimit := sqliteFallbackVariableLimit
	return insertEdgeChunksTxLimited(tx, viewGen, edges, returnInserted, &variableLimit)
}

func insertEdgeChunksTxLimited(tx *sql.Tx, viewGen int64, edges []*graph.Edge, returnInserted bool, variableLimit *int) (rowsInserted, statements int, insertedRows insertedEdges, err error) {
	return insertEdgeChunksTxLimitedContext(context.Background(), tx, viewGen, edges, returnInserted, variableLimit)
}

func insertEdgeChunksTxLimitedContext(ctx context.Context, tx *sql.Tx, viewGen int64, edges []*graph.Edge, returnInserted bool, variableLimit *int) (rowsInserted, statements int, insertedRows insertedEdges, err error) {
	if returnInserted {
		insertedRows.rows = make(map[edgeIdentityKeys]struct{})
	}
	if variableLimit == nil || *variableLimit <= 0 {
		fallback := sqliteFallbackVariableLimit
		variableLimit = &fallback
	}

	keys, err := internEdgeTexts(ctx, tx, edges, false)
	if err != nil {
		return 0, 0, insertedRows, err
	}
	insertedRows.keys = keys
	rowLimit := batchRowsForVariableLimit(*variableLimit, edgeInsertParams, edgeInsertMaxChunkSize)
	var fullStmt *sql.Stmt
	defer func() {
		if fullStmt != nil {
			err = errors.Join(err, fullStmt.Close())
		}
	}()

	for pos := 0; pos < len(edges); {
		if err := ctx.Err(); err != nil {
			return rowsInserted, statements, insertedRows, err
		}
		chunkStart := pos
		chunk := make([]*graph.Edge, 0, rowLimit)
		args := make([]any, 0, rowLimit*edgeInsertParams)
		argBytes := 0
		for pos < len(edges) && len(chunk) < rowLimit {
			if err := ctx.Err(); err != nil {
				return rowsInserted, statements, insertedRows, err
			}
			edge := edges[pos]
			if edge == nil || graph.IsProxyID(edge.From) || graph.IsProxyID(edge.To) {
				pos++
				continue
			}
			candidate, appendErr := appendEdgeInsertArgs(args, viewGen, edge, keys)
			if appendErr != nil {
				return rowsInserted, statements, insertedRows, appendErr
			}
			rowBytes := sqliteBoundArgsBytes(candidate[len(args):])
			if len(chunk) > 0 && argBytes+rowBytes > sqliteBatchMaxBoundBytes {
				break
			}
			pos++
			args = candidate
			argBytes += rowBytes
			chunk = append(chunk, edge)
		}
		if len(chunk) == 0 {
			continue
		}

		query := `INSERT OR IGNORE INTO edges (` + edgeInsertColumns + `) VALUES ` + multiValues(len(chunk), edgeInsertParams)
		if returnInserted {
			query += edgeInsertReturning
		}
		statements++

		retryAtLowerLimit := func(queryErr error) bool {
			if !tooManySQLVariables(queryErr) || len(chunk) <= 1 {
				return false
			}
			rowLimit = lowerBatchVariableLimit(variableLimit, edgeInsertParams, len(chunk))
			pos = chunkStart
			if fullStmt != nil {
				_ = fullStmt.Close()
				fullStmt = nil
			}
			return true
		}

		var stmt *sql.Stmt
		if len(chunk) == rowLimit {
			if fullStmt == nil {
				fullStmt, err = tx.PrepareContext(ctx, query)
				if err != nil {
					if retryAtLowerLimit(err) {
						continue
					}
					return rowsInserted, statements, insertedRows, err
				}
			}
			stmt = fullStmt
		}

		if returnInserted {
			rowsAt := rowsInserted
			var rows *sql.Rows
			if stmt != nil {
				rows, err = stmt.QueryContext(ctx, args...)
			} else {
				rows, err = tx.QueryContext(ctx, query, args...)
			}
			if err != nil {
				if retryAtLowerLimit(err) {
					continue
				}
				return rowsInserted, statements, insertedRows, err
			}
			for rows.Next() {
				if scanErr := insertedRows.add(rows); scanErr != nil {
					_ = rows.Close()
					return rowsInserted, statements, insertedRows, scanErr
				}
				rowsInserted++
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				_ = rows.Close()
				return rowsInserted, statements, insertedRows, rowsErr
			}
			if closeErr := rows.Close(); closeErr != nil {
				return rowsInserted, statements, insertedRows, closeErr
			}
			edgeRowsWritten.Add(int64(rowsInserted - rowsAt))
			continue
		}

		var result sql.Result
		if stmt != nil {
			result, err = countEdgeWrite(stmt.ExecContext(ctx, args...))
		} else {
			result, err = countEdgeWrite(tx.ExecContext(ctx, query, args...))
		}
		if err != nil {
			if retryAtLowerLimit(err) {
				continue
			}
			return rowsInserted, statements, insertedRows, err
		}
		inserted, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			return rowsInserted, statements, insertedRows, rowsErr
		}
		rowsInserted += int(inserted)
	}
	return rowsInserted, statements, insertedRows, nil
}

// SetBatchWriteHookForTest installs a hook every AddBatch-family write on this
// store calls inside its transaction, under the write gate and before any row
// is written, with the batch's node and edge counts. A returned error fails the
// batch exactly as a failed insert would (the transaction rolls back and the
// error reaches the caller the way that caller reports storage errors); a panic
// unwinds the batch the same way. The hook runs under the write gate, so it
// must not call the store's write methods. restore puts the previous hook back.
func (s *Store) SetBatchWriteHookForTest(hook func(nodeRows, edgeRows int) error) (restore func()) {
	previous := s.batchWriteHook.Swap(&hook)
	return func() { s.batchWriteHook.Store(previous) }
}

func (s *Store) runBatchWriteHook(nodeRows, edgeRows int) error {
	hook := s.batchWriteHook.Load()
	if hook == nil || *hook == nil {
		return nil
	}
	return (*hook)(nodeRows, edgeRows)
}

func (s *Store) addBatchSetOriented(nodes []*graph.Node, edges []*graph.Edge) (sqliteAddBatchStats, error) {
	return s.addBatchSetOrientedContext(context.Background(), nodes, edges, "")
}

func (s *Store) addBatchSetOrientedContext(ctx context.Context, nodes []*graph.Node, edges []*graph.Edge, targetPath string) (stats sqliteAddBatchStats, err error) {
	return s.addBatchAfterContext(ctx, nodes, edges, targetPath, nil)
}

// batchPrelude is a write that has to land with a batch: write runs first in
// the batch's transaction, and committed, still under writeMu, once it is
// durable.
type batchPrelude struct {
	write     func(ctx context.Context, tx *sql.Tx) error
	committed func()
}

func (s *Store) addBatchAfterContext(ctx context.Context, nodes []*graph.Node, edges []*graph.Edge, targetPath string, prelude *batchPrelude) (stats sqliteAddBatchStats, err error) {
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if len(nodes) == 0 && len(edges) == 0 {
		return stats, nil
	}
	// Structural-shape backstop covering every SQLite ingest path (AddEdge
	// and AddBatch route here; the bulk JSONB chunks are emitted below).
	// See graph.StructuralEdgeTargetInvalid for the mapper-bug class this
	// stops at the door.
	if kept, rejected := graph.FilterStructuralEdgeViolations(edges); len(rejected) > 0 {
		edges = kept
		inputRepos := structuralInputNodeRepos(nodes)
		for _, edge := range rejected {
			repo := inputRepos[edge.From]
			if repo == "" {
				source, readErr := s.GetNodeContext(ctx, edge.From)
				if ctx.Err() != nil {
					return stats, errors.Join(ctx.Err(), readErr)
				}
				if source != nil {
					repo = source.RepoPrefix
				}
			}
			s.recordStructuralEdge(graph.StructuralDropWrite, graph.StructuralPathSQLiteAddBatch, repo, edge)
		}
	}
	// Lazy builtin-sentinel materialization, mirroring Graph.AddBatch: give
	// every ::builtin:: edge target a real KindBuiltin node so those edges
	// stop reading as orphans. The per-store seen-set keeps warm re-indexes
	// from re-upserting identical stubs on every batch. It is keyed by
	// generation: the set is shared by every handle over one core, so a stub
	// the base corpus already holds must not suppress the same stub in a
	// derived generation that has never had it written.
	// builtinSeen is shared by every generation handle over one store. Pair its
	// admission with the writer lock so another batch cannot observe a key whose
	// transaction later rolls back and omit the corresponding stub.
	if err := s.writeMu.LockContext(ctx); err != nil {
		return stats, err
	}
	defer s.writeMu.Unlock()
	var freshBuiltinKeys []string
	builtinKeysCommitted := false
	defer func() {
		if builtinKeysCommitted {
			return
		}
		for _, key := range freshBuiltinKeys {
			s.builtinSeen.Delete(key)
		}
	}()
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	realNodes := nodes
	var fallbackBuiltins []*graph.Node
	if stubs := graph.BuiltinStubNodes(edges); len(stubs) > 0 {
		explicit := make(map[string]struct{}, len(nodes))
		for _, node := range nodes {
			if node != nil && node.ID != "" && !graph.IsProxyNode(node) {
				explicit[node.ID] = struct{}{}
			}
		}
		var fresh []*graph.Node
		for _, stub := range stubs {
			if _, supplied := explicit[stub.ID]; supplied {
				continue
			}
			key := builtinSeenKey(s.viewGen, stub.ID)
			if _, dup := s.builtinSeen.LoadOrStore(key, struct{}{}); !dup {
				fresh = append(fresh, stub)
				freshBuiltinKeys = append(freshBuiltinKeys, key)
			}
		}
		if len(fresh) > 0 {
			fallbackBuiltins = fresh
			nodes = append(append(make([]*graph.Node, 0, len(nodes)+len(fresh)), fresh...), nodes...)
		}
	}

	if err := ctx.Err(); err != nil {
		return stats, err
	}
	hasGraphInput := false
	for _, node := range nodes {
		if node != nil && node.ID != "" && !graph.IsProxyNode(node) {
			hasGraphInput = true
			break
		}
	}
	if !hasGraphInput {
		for _, edge := range edges {
			if edge != nil && !graph.IsProxyID(edge.From) && !graph.IsProxyID(edge.To) {
				hasGraphInput = true
				break
			}
		}
	}
	if !hasGraphInput {
		return stats, nil
	}
	edgeInputs := 0
	for _, edge := range edges {
		if edge == nil || graph.IsProxyID(edge.From) || graph.IsProxyID(edge.To) {
			continue
		}
		edgeInputs++
		if graph.IsUnresolvedTarget(edge.To) {
			s.unresolvedInserts.Add(1)
		}
	}

	variableLimit, err := s.sqliteBatchVariableLimitLockedContext(ctx)
	if err != nil {
		return stats, err
	}
	defer func() {
		// Persist any automatic fallback discovered by a connection-specific
		// "too many SQL variables" error for subsequent AddBatch calls.
		s.batchVariableLimit = variableLimit
	}()

	if s.analysisGenerationPresent {
		nodesChanged, statements, err := s.batchContainsAnalysisNodeChangeLockedContext(ctx, nodes)
		stats.analysisNodeStatements = statements
		if err != nil {
			return stats, err
		}
		if nodesChanged {
			if err := s.invalidateAnalysisGenerationLockedContext(ctx); err != nil {
				return stats, err
			}
		}
		if s.analysisGenerationPresent {
			edgesChanged, statements, err := s.batchContainsNewEdgeLockedContext(ctx, edges)
			stats.analysisEdgeStatements = statements
			if err != nil {
				return stats, err
			}
			if edgesChanged {
				if err := s.invalidateAnalysisGenerationLockedContext(ctx); err != nil {
					return stats, err
				}
			}
		}
	}

	if err := s.refuseSealedPayloadWriteContext(ctx); err != nil {
		return stats, err
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return stats, err
	}
	defer owner.finish(&err)
	tx := owner.tx
	if prelude != nil {
		if err := prelude.write(ctx, tx); err != nil {
			return stats, err
		}
	}
	if err := s.runBatchWriteHook(len(nodes), len(edges)); err != nil {
		return stats, err
	}

	var (
		receiptDelta  *sqliteMutationReceiptAccumulator
		identities    map[string]sqliteMutationNodeIdentity
		identityExact = true
	)
	if s.hasActiveMutationReceiptsLocked() {
		receiptDelta = newSQLiteMutationReceiptAccumulator()
		ids := make([]string, 0, len(nodes)+len(edges))
		for _, node := range nodes {
			if node != nil && node.ID != "" && !graph.IsProxyNode(node) {
				ids = append(ids, node.ID)
			}
		}
		for _, edge := range edges {
			if edge != nil && edge.FilePath == "" && !graph.IsProxyID(edge.From) && !graph.IsProxyID(edge.To) {
				ids = append(ids, edge.From)
			}
		}
		identities, err = mutationNodeIdentitiesTxContext(ctx, tx, s.viewGen, ids)
		if err != nil {
			if ctx.Err() != nil {
				return stats, errors.Join(ctx.Err(), err)
			}
			identityExact = false
			identities = make(map[string]sqliteMutationNodeIdentity)
		}
	}

	// JSONB bulk fast path: two bounded payload binds per statement instead
	// of thousands of per-row variable binds (see add_batch_json.go). Active
	// receipts collect exact identities through bounded RETURNING result sets;
	// the placeholder writer remains the kill-switch/compatibility fallback.
	useJSONB := false
	if jsonbIngestEnabled() {
		useJSONB, err = jsonbIngestSupportedContext(ctx, tx)
		if err != nil {
			return stats, err
		}
	}
	if useJSONB {
		defer func() {
			if s.bulkConn == nil && !s.coordinatedBulkLoad {
				s.jsonbIngestBuffers.release()
				return
			}
			s.jsonbIngestBuffers.trim()
		}()
	}
	var changedNodeIDs map[string]int
	var observed *sqliteTargetNodeChanges
	if targetPath != "" {
		observed = &sqliteTargetNodeChanges{path: targetPath, target: make(map[string]bool), other: make(map[string]bool)}
	}
	collectChangedNodes := receiptDelta != nil || observed != nil
	if useJSONB {
		stats.nodeRowsChanged, stats.nodeStatements, changedNodeIDs, err = insertNodeChunksJSONBTxWithBuffersContext(ctx, tx, s.viewGen, realNodes, collectChangedNodes, &s.jsonbIngestBuffers, observed)
	} else {
		stats.nodeRowsChanged, stats.nodeStatements, changedNodeIDs, err = insertNodeChunksTxWithConflictContext(ctx, tx, s.viewGen, realNodes, collectChangedNodes, &variableLimit, nodeUpsertClause, observed)
	}
	if err != nil {
		return stats, err
	}
	if len(fallbackBuiltins) > 0 {
		inserted, statements, ids, insertErr := insertNodeChunksTxWithConflictContext(ctx, tx, s.viewGen, fallbackBuiltins, receiptDelta != nil, &variableLimit, ` ON CONFLICT(id, view_gen) DO NOTHING`, nil)
		if insertErr != nil {
			return stats, insertErr
		}
		stats.nodeRowsChanged += inserted
		stats.nodeStatements += statements
		if receiptDelta != nil {
			if changedNodeIDs == nil {
				changedNodeIDs = make(map[string]int, len(ids))
			}
			for id, count := range ids {
				changedNodeIDs[id] += count
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if corpusRows := cloneCorpusRowsFromNodes(nodes); len(corpusRows) > 0 {
		if err := upsertCloneCorpusTxContext(ctx, tx, s.viewGen, "", corpusRows); err != nil {
			return stats, err
		}
	}
	if receiptDelta != nil && stats.nodeRowsChanged > 0 {
		inputCounts := make(map[string]int, len(changedNodeIDs))
		lastNodes := make(map[string]*graph.Node, len(changedNodeIDs))
		for _, node := range nodes {
			if node == nil || node.ID == "" || graph.IsProxyNode(node) {
				continue
			}
			inputCounts[node.ID]++
			lastNodes[node.ID] = node
		}
		for id := range changedNodeIDs {
			node := lastNodes[id]
			oldIdentity, oldFound := identities[id]
			if !identityExact {
				receiptDelta.noteIncomplete("node_identity_preload_failed")
			} else if !oldFound {
				// The transaction exposes only the final duplicate occurrence. A
				// newly created final identity is therefore exact even when earlier
				// occurrences of the same ID carried enrichment-only differences.
				recordSQLiteAddedNode(receiptDelta, node)
			} else if !oldIdentity.equalsNode(node) {
				if inputCounts[id] > 1 &&
					(graph.IsReferenceableSymbol(graph.NodeKind(oldIdentity.kind)) || graph.IsReferenceableSymbol(node.Kind)) {
					receiptDelta.noteIncomplete("duplicate_node_batch")
				} else {
					recordSQLiteChangedNodeIdentity(receiptDelta, oldIdentity, node)
				}
			}
		}
		for id, node := range lastNodes {
			if changedNodeIDs[id] > 0 {
				identities[id] = sqliteIdentityForNode(node)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return stats, err
	}
	var inserted insertedEdges
	if useJSONB {
		stats.edgeRowsInserted, stats.edgeStatements, inserted, err = insertEdgeChunksJSONBTxWithBuffersContext(ctx, tx, s.viewGen, edges, receiptDelta != nil, &s.jsonbIngestBuffers)
	} else {
		stats.edgeRowsInserted, stats.edgeStatements, inserted, err = insertEdgeChunksTxLimitedContext(ctx, tx, s.viewGen, edges, receiptDelta != nil, &variableLimit)
	}
	if err != nil {
		return stats, err
	}
	var replaced, revisedOrigins int64
	if stats.edgeRowsInserted < edgeInputs {
		var buffers *jsonbIngestBuffers
		if useJSONB {
			buffers = &s.jsonbIngestBuffers
		}
		replaced, revisedOrigins, err = replaceCollidingEdgesTx(ctx, tx, s.viewGen, edges, inserted, &variableLimit, receiptDelta, buffers)
		if err != nil {
			return stats, err
		}
	}
	invalidatedAnalysis := replaced > 0 && s.analysisGenerationPresent
	if invalidatedAnalysis {
		if err := s.invalidateAnalysisViewTxContext(ctx, tx); err != nil {
			return stats, err
		}
	}
	if receiptDelta != nil && replaced > 0 {
		receiptDelta.noteIncomplete("edge_payload_replaced")
	}
	if receiptDelta != nil && stats.edgeRowsInserted > 0 {
		// The final occurrence owns the durable payload and its receipt.
		for i := len(edges) - 1; i >= 0; i-- {
			edge := edges[i]
			if edge == nil || graph.IsProxyID(edge.From) || graph.IsProxyID(edge.To) || math.IsNaN(edge.Confidence) {
				continue
			}
			if added, err := inserted.take(edge); err != nil {
				return stats, err
			} else if !added {
				continue
			}
			file := edge.FilePath
			if file == "" {
				if source, found := identities[edge.From]; found {
					file = source.filePath
				} else if !identityExact {
					receiptDelta.noteIncomplete("edge_source_identity_preload_failed")
				}
			}
			recordSQLiteAddedEdge(receiptDelta, edge, file)
		}
	}

	targetChanged := observed.ownsFinalRow(ctx, tx, s.viewGen)
	if err := owner.commit(ctx); err != nil {
		return stats, err
	}
	builtinKeysCommitted = true
	if stats.nodeRowsChanged > 0 {
		s.noteImportWrites(nodes)
	}
	stats.targetNodeChanged = targetChanged
	if prelude != nil {
		prelude.committed()
	}
	if invalidatedAnalysis {
		s.analysisGenerationPresent = s.analysisLatchRemaining
	}
	if revisedOrigins > 0 {
		s.noteEdgeIdentityRevisions(revisedOrigins)
	}
	changed := stats.nodeRowsChanged > 0 || stats.edgeRowsInserted > 0 || replaced > 0
	s.finishAnalysisMutationLocked(changed)
	if changed {
		s.mergeMutationReceiptLocked(receiptDelta)
	}
	// The transaction is durable before index sealing. If the bounded cold
	// threshold was reached, build the dense indexes now on the same pinned
	// connection; a failure remains retryable at the repository/final boundary.
	return stats, s.noteBulkRowsLocked(stats.nodeRowsChanged, stats.edgeRowsInserted)
}
