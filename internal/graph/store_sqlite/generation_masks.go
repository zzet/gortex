package store_sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// The ownership-mask accessors.
//
// Every call here binds the handle's generation, exactly like a payload
// sidecar: a mask read returns only this generation's claims, and a mask write
// stamps them with this generation. Reading through a base handle is legal and
// returns nothing — the base corpus owns what it carries and states no claims.
// WRITING through a base handle is refused: a base-generation mask would be a
// claim about the only layer that has nothing beneath it, so it can only be a
// caller that forgot to derive a handle.
//
// Mask writes are not payload mutations. They add no node, edge or sidecar row,
// so they do not invalidate an analysis generation; they take the same mutation
// gate every durable write in this package takes, and nothing more.

// OwnershipMode is what a generation claims about a masked path or source. The
// two vocabularies below differ: a file may be replaced, deleted or declared
// read-only context, while an edge source may only be replaced.
type OwnershipMode string

const (
	// OwnershipReplace claims the generation's own payload supersedes the
	// layer below, including when that payload is empty.
	OwnershipReplace OwnershipMode = "replace"
	// OwnershipDelete claims the path is gone and nothing below shows through.
	OwnershipDelete OwnershipMode = "delete"
	// OwnershipContext claims NOTHING. It records that the generation needed
	// the path to resolve its own change set and deliberately carries no
	// payload of its own for it, so the layer below keeps answering for the
	// file whole — identity, adjacency, derived outputs and all.
	//
	// It is the third mode rather than the absence of a mask because the two
	// statements are different: an unmentioned path is one nothing was ever
	// said about, while a context path is one a generation read, decided was
	// unchanged by its own change, and declined to claim. The difference is
	// what makes "a generation claims exactly its change set" checkable at
	// publish instead of being an agreement between two lists — see the
	// context arm of ValidateGenerationMasks, which refuses the mask over any
	// payload at all.
	OwnershipContext OwnershipMode = "context"
)

var fileOwnershipModes = []OwnershipMode{OwnershipReplace, OwnershipDelete, OwnershipContext}

// edgeSourceOwnershipModes is deliberately narrower than fileOwnershipModes:
// withdrawing a source's edges without replacing them is what an empty
// replacement already says, so there is no delete marker to write.
var edgeSourceOwnershipModes = []OwnershipMode{OwnershipReplace}

// ProducerState is how complete one producer's contribution to a generation is.
type ProducerState string

const (
	// ProducerStateComplete means the producer finished and its payload is whole.
	ProducerStateComplete ProducerState = "complete"
	// ProducerStateIncomplete means the producer finished but its payload is
	// partial, so an absence it leaves behind is not a fact.
	ProducerStateIncomplete ProducerState = "incomplete"
	// ProducerStateBuilding means the producer is still running.
	ProducerStateBuilding ProducerState = "building"
	// ProducerStateUnavailable means the producer could not run at all.
	ProducerStateUnavailable ProducerState = "unavailable"
	// ProducerStateDisabledByConfig means the producer was switched off, so its
	// absence is intended rather than a failure.
	ProducerStateDisabledByConfig ProducerState = "disabled_by_config"
)

var producerStates = []ProducerState{
	ProducerStateComplete,
	ProducerStateIncomplete,
	ProducerStateBuilding,
	ProducerStateUnavailable,
	ProducerStateDisabledByConfig,
}

// Mask errors. A caller can tell a misuse of the base handle from a malformed
// value from a generation whose masks contradict its payload without matching
// on strings.
var (
	// ErrMasksAtBaseGeneration means a mask write was attempted through a
	// handle pinned to the base generation, where a mask has no meaning.
	ErrMasksAtBaseGeneration = errors.New("store_sqlite: ownership masks require a derived view generation")

	// ErrGenerationMaskInvalidValue means a mask write carried a value outside
	// its vocabulary, or left a required identifier empty.
	ErrGenerationMaskInvalidValue = errors.New("store_sqlite: invalid generation mask value")

	// ErrGenerationMaskIntegrity means a generation's masks contradict the
	// payload it carries at the same generation.
	ErrGenerationMaskIntegrity = errors.New("store_sqlite: generation mask contradicts its payload")
)

// FileMask is one file-level ownership claim.
type FileMask struct {
	RepoPrefix string
	FilePath   string
	Mode       OwnershipMode
}

// EdgeSourceMask is one source node whose outgoing edge set the generation
// replaces without owning the node's file.
type EdgeSourceMask struct {
	SourceID string
	Mode     OwnershipMode
}

// ProducerCompleteness is one producer's contribution state for a generation.
type ProducerCompleteness struct {
	Producer string
	State    ProducerState
	Reason   string
}

// generationMaskChunk bounds rows per multi-row INSERT. The widest mask row
// binds 4 host parameters, so 200 rows = 800 params, under SQLite's
// conservative 999 default.
const generationMaskChunk = 200

// generationMaskViolationLimit caps how many contradictions one integrity
// report names. A wholly broken generation must not build an unbounded error.
const generationMaskViolationLimit = 8

// requireDerivedGeneration rejects a mask write made through a base handle.
func (s *Store) requireDerivedGeneration() error {
	if s.viewGen == baseViewGeneration {
		return fmt.Errorf("%w: handle is pinned to generation %d", ErrMasksAtBaseGeneration, s.viewGen)
	}
	return nil
}

// requireMaskValue rejects a value outside its vocabulary.
func requireMaskValue[T ~string](field string, value T, allowed []T) error {
	if validCatalogValue(value, allowed) {
		return nil
	}
	return fmt.Errorf("%w: %s %q", ErrGenerationMaskInvalidValue, field, string(value))
}

// requireMaskID rejects an empty identifier, which would otherwise become a
// real row nothing can address.
func requireMaskID(field, value string) error {
	if value == "" {
		return fmt.Errorf("%w: %s must not be empty", ErrGenerationMaskInvalidValue, field)
	}
	return nil
}

// SetFileMasks upserts file-level ownership claims for this generation,
// chunked under the host-parameter limit and applied in one transaction.
// Idempotent on the (view_gen, repo_prefix, file_path) primary key; empty input
// is a no-op that still refuses a base handle, so a caller cannot discover the
// misuse only once it has rows.
func (s *Store) SetFileMasks(masks []FileMask) error {
	if err := s.requireDerivedGeneration(); err != nil {
		return err
	}
	for _, mask := range masks {
		if err := requireMaskID("file_path", mask.FilePath); err != nil {
			return err
		}
		if err := requireMaskValue("ownership_mode", mask.Mode, fileOwnershipModes); err != nil {
			return err
		}
	}
	return s.writeMaskRows(`INSERT OR REPLACE INTO generation_file_masks
  (view_gen, repo_prefix, file_path, ownership_mode) VALUES `,
		len(masks), func(i int) []any {
			return []any{s.viewGen, masks[i].RepoPrefix, masks[i].FilePath, string(masks[i].Mode)}
		})
}

// FileMasks returns every file-level claim this generation makes, ordered by
// the primary key so the read walks the table in index order.
func (s *Store) FileMasks() ([]FileMask, error) {
	rows, err := s.db.Query(`
SELECT repo_prefix, file_path, ownership_mode
  FROM generation_file_masks WHERE view_gen = ?
 ORDER BY repo_prefix, file_path`, s.viewGen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FileMask{}
	for rows.Next() {
		var mask FileMask
		var mode string
		if err := rows.Scan(&mask.RepoPrefix, &mask.FilePath, &mode); err != nil {
			return nil, err
		}
		mask.Mode = OwnershipMode(mode)
		out = append(out, mask)
	}
	return out, rows.Err()
}

// FileMaskFor reads one claim through the whole primary key. The bool is false
// when this generation makes no claim about the path, which is the common case:
// the masks are sparse and an unmentioned path is inherited.
func (s *Store) FileMaskFor(repoPrefix, filePath string) (OwnershipMode, bool, error) {
	var mode string
	err := s.db.QueryRow(`
SELECT ownership_mode FROM generation_file_masks
 WHERE view_gen = ? AND repo_prefix = ? AND file_path = ?`,
		s.viewGen, repoPrefix, filePath).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return OwnershipMode(mode), true, nil
}

// SetNodeTombstones records node identities this generation removes without
// claiming their whole file. Idempotent on (view_gen, node_id).
func (s *Store) SetNodeTombstones(nodeIDs []string) error {
	return s.setNodeIdentityMasks(nodeIDs, NodeIdentityMaskLegacy)
}

// NodeTombstones returns every node identity this generation removes.
func (s *Store) NodeTombstones() ([]string, error) {
	masks, err := s.NodeIdentityMasks()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(masks))
	for _, mask := range masks {
		if mask.Kind == NodeIdentityMaskLegacy {
			out = append(out, mask.NodeID)
		}
	}
	return out, nil
}

// SetEdgeSourceMasks upserts edge-set replacement markers for this generation.
// Idempotent on (view_gen, source_id).
func (s *Store) SetEdgeSourceMasks(masks []EdgeSourceMask) error {
	if err := s.requireDerivedGeneration(); err != nil {
		return err
	}
	for _, mask := range masks {
		if err := requireMaskID("source_id", mask.SourceID); err != nil {
			return err
		}
		if err := requireMaskValue("ownership_mode", mask.Mode, edgeSourceOwnershipModes); err != nil {
			return err
		}
	}
	return s.writeMaskRows(`INSERT OR REPLACE INTO generation_edge_sources
  (view_gen, source_id, ownership_mode) VALUES `,
		len(masks), func(i int) []any {
			return []any{s.viewGen, masks[i].SourceID, string(masks[i].Mode)}
		})
}

// EdgeSourceMasks returns every edge-set replacement marker this generation
// carries.
func (s *Store) EdgeSourceMasks() ([]EdgeSourceMask, error) {
	rows, err := s.db.Query(
		`SELECT source_id, ownership_mode FROM generation_edge_sources WHERE view_gen = ? ORDER BY source_id`,
		s.viewGen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EdgeSourceMask{}
	for rows.Next() {
		var mask EdgeSourceMask
		var mode string
		if err := rows.Scan(&mask.SourceID, &mode); err != nil {
			return nil, err
		}
		mask.Mode = OwnershipMode(mode)
		out = append(out, mask)
	}
	return out, rows.Err()
}

// SetProducerState records one producer's contribution state for this
// generation. One row per producer, replaced by each report.
func (s *Store) SetProducerState(row ProducerCompleteness) error {
	return s.SetProducerStates([]ProducerCompleteness{row})
}

// SetProducerStates records a generation's producer states atomically. The
// batch form avoids opening one SQLite write transaction per producer while a
// derived view is being prepared.
func (s *Store) SetProducerStates(rows []ProducerCompleteness) error {
	if err := s.requireDerivedGeneration(); err != nil {
		return err
	}
	for _, row := range rows {
		if err := requireMaskID("producer", row.Producer); err != nil {
			return err
		}
		if err := requireMaskValue("state", row.State, producerStates); err != nil {
			return err
		}
	}
	return s.writeMaskRows(`INSERT OR REPLACE INTO generation_producer_completeness
  (view_gen, producer, state, reason) VALUES `,
		len(rows), func(i int) []any {
			row := rows[i]
			return []any{s.viewGen, row.Producer, string(row.State), row.Reason}
		})
}

const producerStatesSQL = `SELECT producer, state, reason FROM generation_producer_completeness WHERE view_gen = ? ORDER BY producer`

// ProducerStates returns every producer's contribution state for this
// generation.
func (s *Store) ProducerStates() ([]ProducerCompleteness, error) {
	rows, err := s.db.Query(producerStatesSQL, s.viewGen)
	if err != nil {
		return nil, err
	}
	return scanProducerStates(rows)
}

// scanProducerStates reads and closes the rows of producerStatesSQL.
func scanProducerStates(rows *sql.Rows) ([]ProducerCompleteness, error) {
	defer rows.Close()
	out := []ProducerCompleteness{}
	for rows.Next() {
		var row ProducerCompleteness
		var state string
		if err := rows.Scan(&row.Producer, &state, &row.Reason); err != nil {
			return nil, err
		}
		row.State = ProducerState(state)
		out = append(out, row)
	}
	return out, rows.Err()
}

// writeMaskRows applies one multi-row INSERT per chunk inside a single
// transaction. row(i) returns the bound values for row i, all of the same
// width, so the VALUES fragment is built once. Empty input opens no
// transaction.
func (s *Store) writeMaskRows(insert string, total int, row func(i int) []any) error {
	return s.writeMaskRowsWithSuffix(insert, "", total, row)
}

// writeMaskRowsWithSuffix keeps the same mutation gate and single transaction,
// with an optional trailing conflict policy after each bounded VALUES batch.
func (s *Store) writeMaskRowsWithSuffix(insert, suffix string, total int, row func(i int) []any) error {
	if total == 0 {
		return nil
	}
	width := len(row(0))
	placeholders := "(?" + strings.Repeat(", ?", width-1) + ")"

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.beginWrite()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after Commit is a no-op

	for start := 0; start < total; start += generationMaskChunk {
		end := min(start+generationMaskChunk, total)
		var stmt strings.Builder
		stmt.WriteString(insert)
		args := make([]any, 0, (end-start)*width)
		for i := start; i < end; i++ {
			if i > start {
				stmt.WriteByte(',')
			}
			stmt.WriteString(placeholders)
			args = append(args, row(i)...)
		}
		stmt.WriteString(suffix)
		if _, err := tx.Exec(stmt.String(), args...); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.constantInputCounter(s.viewGen).Add(1)
	return nil
}

// ContextMaskPaths returns the paths this generation declared read-only
// context, sorted by the primary key. It reads only the context rows, so a
// generation that declares none pays one empty indexed range scan.
func (s *Store) ContextMaskPaths() ([]string, error) {
	rows, err := s.db.Query(`
SELECT file_path FROM generation_file_masks
 WHERE view_gen = ? AND ownership_mode = ?
 ORDER BY repo_prefix, file_path`, s.viewGen, string(OwnershipContext))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var filePath string
		if err := rows.Scan(&filePath); err != nil {
			return nil, err
		}
		out = append(out, filePath)
	}
	return out, rows.Err()
}

// validateContextMaskClaims refuses the one contradiction the file-mask probe
// cannot see: an edge-source marker standing over a context-masked path.
//
// The two claims are opposites. A context mask says the layer below answers
// for the path whole; an edge-source marker says THIS generation replaces the
// named node's outgoing set. graphview honours the marker for any id whose
// file the generation does not claim — and a context path is, deliberately,
// not claimed — so the pair would make the composition serve an empty edge
// set for a node whose edges only the layer below still holds. That is a
// silent drop, which is why it is refused at publish rather than resolved by
// precedence at read time.
//
// The check is skipped outright when the generation writes no edge-source
// markers, which is every ordinary file delta; when it does write them there
// are a handful (the resolver's pathless stubs), so the context rows are read
// once and probed in memory.
func (s *Store) validateContextMaskClaims() error {
	sources, err := s.EdgeSourceMasks()
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		return nil
	}
	contextPaths, err := s.ContextMaskPaths()
	if err != nil {
		return err
	}
	if len(contextPaths) == 0 {
		return nil
	}
	declared := make(map[string]struct{}, len(contextPaths))
	for _, filePath := range contextPaths {
		declared[filePath] = struct{}{}
	}
	var violations []string
	for _, source := range sources {
		key := graph.IDFile(source.SourceID)
		if key == "" {
			key = source.SourceID
		}
		if _, isContext := declared[key]; !isContext {
			continue
		}
		violations = append(violations,
			fmt.Sprintf("edge-source marker on %q claims adjacency at context path %q", source.SourceID, key))
		if len(violations) == generationMaskViolationLimit {
			break
		}
	}
	if len(violations) == 0 {
		return nil
	}
	return fmt.Errorf("%w: generation %d: %s", ErrGenerationMaskIntegrity, s.viewGen, strings.Join(violations, "; "))
}

// ValidateGenerationMasks checks this generation's file masks against the
// payload the same generation carries.
//
// The rule, and why it is the cheapest sound one available. A generation
// records the files it processed in the files sidecar — one row per file it
// read, carrying a node count that may legitimately be zero — its symbols in
// nodes, the call sites it extracted in edges, and its indexed documents in
// the content docid map. All four key the file by the repo-prefixed graph
// path (see persistFileMeta in internal/indexer), so one value probes them
// all:
//
//   - a 'replace' mask is valid when the generation has a files row for the
//     path, OR at least one node at that path. The files row IS the explicit
//     empty-file marker the rule needs — "I read this file and it produced no
//     symbols" is already expressible as a row with node_count 0 — so replacing
//     a file with nothing needs no extra marker table. The node probe keeps the
//     rule sound for a producer that writes payload without the optional files
//     sidecar.
//   - a 'delete' mask is valid when the generation carries NOTHING at the
//     path: no files row, no node, no edge whose call site sits there, and no
//     content document indexed at it. A generation that carries a file and
//     simultaneously claims to have deleted it is self-contradictory, and the
//     two claims cannot both be served.
//   - a 'context' mask takes the SAME emptiness probe as 'delete', for a
//     different reason: the mask says the generation read the path only to
//     resolve its own change set and claims nothing about it, so the layer
//     below must be the one answering. A context mask standing over payload
//     would be exactly the duplicate-payload defect it exists to forbid — the
//     generation would carry a second copy of rows it does not speak for — so
//     the probe is the guard that makes "read-only context gains no payload"
//     a checked fact rather than a convention.
//   - a mode outside the vocabulary above is a violation in itself. The column
//     is plain TEXT validated in Go (see schema.go), so a row written by a
//     newer binary with a wider vocabulary reaches this reader as an
//     unrecognised claim; refusing it is the only sound answer, because every
//     other arm would have to guess whether it hides the layer below.
//
// The edge and content probes belong to the delete arm alone. An edge or a
// document at a path is payload the delete claim contradicts, but neither is
// the generation claiming the FILE — a re-emitted edge set names its source
// symbols, not the file it re-derived them from — so a replace mask still
// needs a files row or a node behind it.
//
// The probes are indexed: files on the leading columns of its (view_gen,
// repo_prefix, file_path) primary key; nodes on nodes_by_file, which is a
// COVERING index here because a WITHOUT ROWID index entry carries the primary
// key — view_gen included — so the generation filter costs no table lookup;
// content docids on content_fts_rowid_by_file, whose leading columns are
// exactly (view_gen, file_path). The edge probe is different, because no
// index leads with (view_gen, file_path): it is one uncorrelated list of the
// paths this generation's own edges are recorded at, built once — and only
// when a delete or context mask survives the cheaper probes — and then looked
// up per mask. Its cost is the generation's own edge count. The per-mask
// alternative, a seek on edges_by_file(file_path) filtered to the generation,
// reads every edge recorded at the path in EVERY generation, base included,
// with a table lookup each; for a sparse layer's read-only context (every
// declared file is a context mask, and a context file of a large package
// carries thousands of base edges) that made the probe the whole cost of
// publishing (~300–490 ms on this repository for a 1,619- or 105-edge
// generation, against well under a millisecond for the generation's own
// list). The whole check is one set-oriented query returning only the
// violating rows, capped at generationMaskViolationLimit.
//
// The CTE is deliberately left un-materialized: SQLite flattens it, so mask
// rows stream and the LIMIT stops the walk at the first few contradictions
// instead of probing every mask first. The price is that `covered` is
// evaluated once per arm of the OR, which is two indexed point seeks.
//
// A base handle has no masks, so this reports nothing rather than refusing.
func (s *Store) ValidateGenerationMasks() error {
	return s.validateGenerationMasksTimed(nil)
}

// validateGenerationMasksTimed is ValidateGenerationMasks with each of its
// three probes charged to the publish window's timings (nil: untimed).
func (s *Store) validateGenerationMasksTimed(timings *publishTimings) error {
	if err := s.validateNodeIdentityMasks(); err != nil {
		return err
	}
	timings.mark(publishStepIdentityMasks)
	if err := s.validateContextMaskClaims(); err != nil {
		return err
	}
	timings.mark(publishStepContextClaims)
	defer timings.mark(publishStepFileMasks)
	rows, err := s.db.Query(validateGenerationMasksSQL,
		s.viewGen, string(OwnershipReplace), string(OwnershipDelete), string(OwnershipContext),
		s.viewGen, s.viewGen,
		string(OwnershipReplace), string(OwnershipDelete), string(OwnershipContext),
		generationMaskViolationLimit)
	if err != nil {
		return err
	}
	defer rows.Close()
	var violations []string
	for rows.Next() {
		var repoPrefix, filePath, mode string
		if err := rows.Scan(&repoPrefix, &filePath, &mode); err != nil {
			return err
		}
		reason := "no payload row at this generation"
		switch OwnershipMode(mode) {
		case OwnershipDelete:
			reason = "payload rows still present at this generation"
		case OwnershipContext:
			reason = "context masks claim nothing, so the generation must carry no payload for the path"
		case OwnershipReplace:
		default:
			reason = "ownership mode is outside this reader's vocabulary"
		}
		violations = append(violations, fmt.Sprintf("%s mask on %s/%s: %s", mode, repoPrefix, filePath, reason))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(violations) == 0 {
		return nil
	}
	return fmt.Errorf("%w: generation %d: %s", ErrGenerationMaskIntegrity, s.viewGen, strings.Join(violations, "; "))
}

// validateGenerationMasksSQL is shared with its plan guard. The edge probe is
// an uncorrelated IN list — SQLite builds it once, on first use, into an
// ephemeral index — of the paths the generation's own edges are recorded at,
// so its cost is bounded by the generation's payload and never by how many
// edges other generations keep at a masked path (see ValidateGenerationMasks).
const validateGenerationMasksSQL = `
WITH masked(repo_prefix, file_path, ownership_mode, covered) AS (
    SELECT m.repo_prefix, m.file_path, m.ownership_mode,
           EXISTS (SELECT 1 FROM files AS f
                    WHERE f.view_gen = m.view_gen
                      AND f.repo_prefix = m.repo_prefix
                      AND f.file_path = m.file_path)
        OR EXISTS (SELECT 1 FROM nodes AS n
                    WHERE n.file_path = m.file_path AND n.view_gen = m.view_gen)
      FROM generation_file_masks AS m
     WHERE m.view_gen = ?
)
SELECT repo_prefix, file_path, ownership_mode FROM masked
 WHERE (ownership_mode = ? AND covered = 0)
    OR (ownership_mode IN (?, ?) AND (covered = 1
        OR masked.file_path IN (SELECT e.file_path FROM edges AS e
                                 WHERE e.view_gen = ?)
        OR EXISTS (SELECT 1 FROM content_fts_rowid AS c
                    WHERE c.view_gen = ? AND c.file_path = masked.file_path)))
    OR ownership_mode NOT IN (?, ?, ?)
 ORDER BY repo_prefix, file_path
 LIMIT ?`
