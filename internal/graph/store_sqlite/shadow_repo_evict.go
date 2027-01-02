package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/killpoint"
)

// shadowEvictBatchRows caps the edges one eviction page scans and the nodes
// it deletes. A var, not a const, so a crash-recovery test can lower it and
// stop a small fixture between its first and last page; see
// SetShadowEvictBatchRowsForTest.
var shadowEvictBatchRows = 256

// SetShadowEvictBatchRowsForTest sets the eviction page size and returns a
// function that restores it. Tests in other packages use it to cut a small
// repository's eviction into several pages. Not safe against a live store:
// nothing synchronises the var. Set it, run the eviction, restore it.
func SetShadowEvictBatchRowsForTest(rows int) (restore func()) {
	prior := shadowEvictBatchRows
	shadowEvictBatchRows = max(rows, 1)
	return func() { shadowEvictBatchRows = prior }
}

type retiredRepo struct {
	viewGen int64
	repo    string
}

const repoRetiring = math.MaxUint64

// RepoRetirements is the number of repositories cleared so far for a
// replacement. Read it before the edges a FileReplacement is built from.
func (s *Store) RepoRetirements() uint64 { return s.repoRetirements.Load() }

// beginRepoRetirement takes writeMu, so that a file replacement either commits
// before the repository's incoming links are read or learns that they are gone.
// end says whether rows left: a clearing that was refused before that never
// happened for the replacements after it.
func (s *Store) beginRepoRetirement(ctx context.Context, repo string) (end func(retired bool), err error) {
	key := retiredRepo{s.viewGen, repo}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer s.writeMu.Unlock()
	if s.repoRetiredAt == nil {
		s.repoRetiredAt = make(map[retiredRepo]uint64)
	}
	last := s.repoRetiredAt[key]
	s.repoRetiredAt[key] = repoRetiring
	return func(retired bool) {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		if retired {
			last = s.repoRetirements.Add(1)
		}
		s.repoRetiredAt[key] = last
	}, nil
}

// repoRetiredSinceLocked returns nil when no repository was cleared after the
// given count.
func (s *Store) repoRetiredSinceLocked(count uint64) func(repo string) bool {
	for _, at := range s.repoRetiredAt {
		if at > count {
			return func(repo string) bool { return s.repoRetiredAt[retiredRepo{s.viewGen, repo}] > count }
		}
	}
	return nil
}

// EvictRepoForShadowReplacement retires mutable base or private building
// payload rows before a successfully parsed shadow is drained. The caller must own the repository's
// replacement lane and source/output receipt until the replacement completes.
// This is deliberately not the atomic EvictRepo/EvictFiles API: cancellation
// returns the counts already committed and the caller must abandon publication.
// Positive handles require explicit managed admission: each transaction verifies
// the payload remains unsealed and its catalog reservation is still building.
//
// park, when set, runs before the first row leaves, with the resolver locked out.
// It keeps the links of other repositories into this one; a link the resolver
// bound after it would leave with the rows.
func (s *Store) EvictRepoForShadowReplacement(ctx context.Context, repo string, park func() error) (nodesRemoved, edgesRemoved int, retErr error) {
	if !s.SupportsShadowReplacementRetirement() {
		return 0, 0, fmt.Errorf("shadow replacement requires a mutable base or managed building payload")
	}
	if s.viewGen > 0 {
		// Refuse ready/retired/sealed reservations before even taking a payload
		// snapshot. Every subsequent chunk repeats admission in its own tx.
		if _, err := s.shadowEvictStep(ctx, func(*sql.Tx) (int, *sqliteMutationReceiptAccumulator, error) { return 0, nil, nil }); err != nil {
			return 0, 0, err
		}
	}
	// Cross-repository resolution can create incoming edges. Fence this view while
	// the frozen retirement set is consumed; derived checkout resolver lanes are
	// independent. Do not hold writeMu while waiting for this fence or reading.
	mu := s.ResolveMutex()
	for !mu.TryLock() {
		select {
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	endRetirement, err := s.beginRepoRetirement(ctx, repo)
	if err != nil {
		return 0, 0, err
	}
	defer func() { endRetirement(retErr == nil || nodesRemoved+edgesRemoved > 0) }()
	if park != nil {
		if err := park(); err != nil {
			return 0, 0, err
		}
	}

	var ids []string
	doomed := make(map[string]struct{})
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM nodes WHERE repo_prefix = ? AND view_gen = ?`, repo, s.viewGen)
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
		doomed[id] = struct{}{}
	}
	if err == nil {
		err = rows.Err()
	}
	closeErr := rows.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, 0, err
	}

	// Retire successful replacement provenance before the first partial graph commit.
	// A canceled replacement must not be reused as a clean dedicated base.
	if _, err := s.shadowEvictStep(ctx, func(tx *sql.Tx) (int, *sqliteMutationReceiptAccumulator, error) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ts_alias_state WHERE view_gen = ? AND repo_prefix = ?`, s.viewGen, repo); err != nil {
			return 0, nil, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM repo_index_state WHERE view_gen = ? AND repo_prefix = ?`, s.viewGen, repo)
		if err != nil {
			return 0, nil, err
		}
		n, err := result.RowsAffected()
		return int(n), newSQLiteMutationReceiptAccumulator(), err
	}); err != nil {
		return 0, 0, err
	}
	// Physical AUTOINCREMENT keys provide a bounded scan independent of the
	// optional endpoint indexes. Scan actual rows across all generations, then
	// filter in Go: a generation predicate before LIMIT could skip an unbounded
	// positive-generation population. Catch up newly appended sibling edges in
	// the same writer transaction before each node deletion. This generation's endpoint
	// rebinds normally use ResolveMutex; the endpoint revision also catches
	// direct rebind APIs that update a physical row behind the cursor. Raw
	// sibling inserts receive fresh keys.
	var cursor int64
	endpointClock := s.shadowEndpointRevision()
	endpointRevision := endpointClock.Load()
	sweepIndexed := true
	for position := 0; len(ids) > 0; {
		if sweepIndexed {
			sweepIndexed = false
			endpointRevision = endpointClock.Load()
			swept, removed, err := s.evictShadowEdgesByEndpoint(ctx, repo, ids)
			edgesRemoved += removed
			if err != nil {
				return nodesRemoved, edgesRemoved, err
			}
			cursor = swept
		}
		var pageRows, nodeStep, edgeStep int
		nextCursor := cursor
		_, err := s.shadowEvictStep(ctx, func(tx *sql.Tx) (int, *sqliteMutationReceiptAccumulator, error) {
			if endpointClock.Load() != endpointRevision {
				sweepIndexed = true
				return 0, newSQLiteMutationReceiptAccumulator(), nil
			}
			rows, err := tx.QueryContext(ctx, `SELECT id, view_gen,
CASE view_gen WHEN ?1 THEN `+edgeFromText+` ELSE '' END, CASE view_gen WHEN ?1 THEN `+edgeToText+` ELSE '' END
FROM edges WHERE id > ?2 ORDER BY id LIMIT ?3`, s.viewGen, cursor, shadowEvictBatchRows)
			if err != nil {
				return 0, nil, err
			}
			var edgeKeys []int64
			var identityKeys []string
			for rows.Next() {
				var id, generation int64
				var from, to string
				if err = rows.Scan(&id, &generation, &from, &to); err != nil {
					break
				}
				pageRows++
				nextCursor = id
				if generation != s.viewGen {
					continue
				}
				_, fromDoomed := doomed[from]
				_, toDoomed := doomed[to]
				if fromDoomed || toDoomed {
					edgeKeys = append(edgeKeys, id)
					if fromDoomed {
						identityKeys = append(identityKeys, from)
					}
					if toDoomed {
						identityKeys = append(identityKeys, to)
					}
				}
			}
			if err == nil {
				err = rows.Err()
			}
			closeErr := rows.Close()
			if err == nil {
				err = closeErr
			}
			if err != nil {
				return 0, nil, err
			}
			var nodeKeys []string
			if pageRows < shadowEvictBatchRows && position < len(ids) {
				nodeKeys = ids[position:min(position+shadowEvictBatchRows, len(ids))]
				identityKeys = append(identityKeys, nodeKeys...)
			}
			delta := newSQLiteMutationReceiptAccumulator()
			if err := s.recordShadowEvictedNodes(ctx, tx, repo, identityKeys, delta); err != nil {
				return 0, nil, err
			}
			if edgeStep, err = s.deleteShadowEdges(ctx, tx, edgeKeys); err != nil {
				return 0, nil, err
			}
			if len(nodeKeys) > 0 {
				keys, err := json.Marshal(nodeKeys)
				if err != nil {
					return 0, nil, err
				}
				result, err := countNodeWrite(tx.ExecContext(ctx, `DELETE FROM nodes WHERE id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen=? AND repo_prefix=?`, string(keys), s.viewGen, repo))
				if err != nil {
					return 0, nil, err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return 0, nil, err
				}
				nodeStep = int(n)
			}
			return nodeStep + edgeStep, delta, nil
		})
		if err != nil {
			return nodesRemoved, edgesRemoved, err
		}
		if sweepIndexed {
			continue
		}
		cursor = nextCursor
		nodesRemoved += nodeStep
		edgesRemoved += edgeStep
		killpoint.Reached("eviction")
		if pageRows < shadowEvictBatchRows {
			if position >= len(ids) {
				break
			}
			position = min(position+shadowEvictBatchRows, len(ids))
		}
	}
	// Keep the same sidecar scope as atomic repository eviction, including a
	// repository with no remaining nodes. Each tuple is its table's primary key.
	for _, statement := range []string{
		`DELETE FROM semantic_binding_types WHERE (view_gen, repo_prefix, file_path, line, name) IN (SELECT view_gen, repo_prefix, file_path, line, name FROM semantic_binding_types WHERE view_gen = ? AND repo_prefix = ? LIMIT 256)`,
		`DELETE FROM file_index_failures WHERE (view_gen, repo_prefix, file_path) IN (SELECT view_gen, repo_prefix, file_path FROM file_index_failures WHERE view_gen = ? AND repo_prefix = ? LIMIT 256)`,
		// The indexer's resumeUntrusted latch (runDeferredEnrich) relies on this.
		`DELETE FROM enrichment_resume WHERE (view_gen, repo_prefix, provider) IN (SELECT view_gen, repo_prefix, provider FROM enrichment_resume WHERE view_gen = ? AND repo_prefix = ? LIMIT 256)`,
	} {
		for {
			n, err := s.shadowEvictStep(ctx, func(tx *sql.Tx) (int, *sqliteMutationReceiptAccumulator, error) {
				result, err := tx.ExecContext(ctx, statement, s.viewGen, repo)
				if err != nil {
					return 0, nil, err
				}
				n, err := result.RowsAffected()
				return int(n), newSQLiteMutationReceiptAccumulator(), err
			})
			if err != nil {
				return nodesRemoved, edgesRemoved, err
			}
			if n == 0 {
				break
			}
		}
	}
	return nodesRemoved, edgesRemoved, nil
}

// evictShadowEdgesByEndpoint returns the key after which edges may have been appended, or 0 when an endpoint index is missing.
func (s *Store) evictShadowEdgesByEndpoint(ctx context.Context, repo string, ids []string) (swept int64, removed int, err error) {
	indexed := true
	if _, err := s.shadowEvictStep(ctx, func(tx *sql.Tx) (int, *sqliteMutationReceiptAccumulator, error) {
		return 0, newSQLiteMutationReceiptAccumulator(), tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM edges`).Scan(&swept)
	}); err != nil {
		return 0, 0, err
	}
	for position := 0; position < len(ids); {
		batch := ids[position:min(position+shadowEvictBatchRows, len(ids))]
		keys, err := json.Marshal(batch)
		if err != nil {
			return 0, removed, err
		}
		var pageRows, step int
		if _, err := s.shadowEvictStep(ctx, func(tx *sql.Tx) (int, *sqliteMutationReceiptAccumulator, error) {
			var err error
			if indexed, err = hasBasePurgeEdgeIndexesTx(ctx, tx); err != nil || !indexed {
				return 0, newSQLiteMutationReceiptAccumulator(), err
			}
			var edgeKeys []int64
			var identityKeys []string
			for _, endpoint := range []struct{ column, index string }{{"from_key", "edges_by_from"}, {"to_key", "edges_by_to"}} {
				rows, err := tx.QueryContext(ctx, `SELECT e.id, `+qualifiedFromText+`, `+qualifiedToText+`
FROM json_each(?) AS doomed CROSS JOIN symbol_ids AS known ON known.text = doomed.value
CROSS JOIN edges AS e INDEXED BY `+endpoint.index+` ON e.view_gen = ? AND e.`+endpoint.column+` = known.key LIMIT ?`,
					string(keys), s.viewGen, shadowEvictBatchRows-pageRows)
				if err != nil {
					return 0, nil, err
				}
				for rows.Next() {
					var id int64
					var from, to string
					if err = rows.Scan(&id, &from, &to); err != nil {
						break
					}
					pageRows++
					edgeKeys = append(edgeKeys, id)
					identityKeys = append(identityKeys, from, to)
				}
				if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
					return 0, nil, err
				}
			}
			delta := newSQLiteMutationReceiptAccumulator()
			if err := s.recordShadowEvictedNodes(ctx, tx, repo, identityKeys, delta); err != nil {
				return 0, nil, err
			}
			step, err = s.deleteShadowEdges(ctx, tx, edgeKeys)
			return step, delta, err
		}); err != nil {
			return 0, removed, err
		}
		if !indexed {
			return 0, removed, nil
		}
		removed += step
		killpoint.Reached("eviction")
		if pageRows < shadowEvictBatchRows {
			position += len(batch)
		}
	}
	return swept, removed, nil
}

func (s *Store) recordShadowEvictedNodes(ctx context.Context, tx *sql.Tx, repo string, ids []string, delta *sqliteMutationReceiptAccumulator) error {
	if len(ids) == 0 || !s.hasActiveMutationReceiptsLocked() {
		return nil
	}
	keys, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,name,qual_name,file_path FROM nodes WHERE id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen=? AND repo_prefix=?`, string(keys), s.viewGen, repo)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, kind, name, qual, file string
		if err = rows.Scan(&id, &kind, &name, &qual, &file); err != nil {
			break
		}
		recordSQLiteEvictedNode(delta, id, kind, name, qual, file)
	}
	return errors.Join(err, rows.Err(), rows.Close())
}

func (s *Store) deleteShadowEdges(ctx context.Context, tx *sql.Tx, ids []int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	keys, err := json.Marshal(ids)
	if err != nil {
		return 0, err
	}
	result, err := countEdgeWrite(tx.ExecContext(ctx, `DELETE FROM edges WHERE id IN (SELECT CAST(value AS INTEGER) FROM json_each(?)) AND view_gen=?`, string(keys), s.viewGen))
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

// shadowEvictStep releases the writer gate after every bounded transaction.
// A queued checkout writer gets its turn before the next step; announced writes
// waiting on a coordinator must not prevent retirement itself from progressing.
func (s *Store) shadowEvictStep(ctx context.Context, mutate func(*sql.Tx) (int, *sqliteMutationReceiptAccumulator, error)) (changed int, err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return 0, err
	}
	defer s.writeMu.Unlock()
	tx, err := s.beginWriteContext(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // committed transactions have nothing left to roll back
	defer func() {
		if errors.Is(err, sql.ErrTxDone) && ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	n, delta, err := mutate(tx)
	if err != nil {
		return 0, err
	}
	invalidated := n > 0 && s.analysisGenerationPresent
	if invalidated {
		if err := s.invalidateAnalysisViewTx(tx); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if invalidated {
		s.analysisGenerationPresent = s.analysisLatchRemaining
	}
	s.finishAnalysisMutationLocked(n > 0)
	if n > 0 {
		s.mergeMutationReceiptLocked(delta)
	}
	return n, nil
}

// Endpoint-rewrite families call this after a successful transaction, still
// holding writeMu. Some families also delete collisions/change edge kind, so
// their changed flag is conservative; ordinary append and attribute writes do
// not touch this generation's clock. It is a retirement fence, not provenance.
func (s *Store) noteEdgeEndpointRewriteLocked(changed bool) {
	if changed {
		s.shadowEndpointRevision().Add(1)
	}
}

// SupportsShadowReplacementRetirement reports only the handle capability.
// Actual positive lifecycle admission is freshly checked by each transaction;
// a true result never authorizes writing a ready, retired or sealed payload.
func (s *Store) SupportsShadowReplacementRetirement() bool {
	return s != nil && (s.viewGen == 0 || s.managedPayloadGeneration)
}

func (s *Store) shadowEndpointRevision() *atomic.Uint64 {
	if s.viewGen == 0 {
		return &s.baseEdgeEndpointRevision
	}
	return &s.payloadSealFor(s.viewGen).endpointRevision
}
