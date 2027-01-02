package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// repo_work_outstanding holds generation zero's durable "work outstanding"
// records: a whole-repository replacement that started and has not published,
// passes a batch index deferred and has not run, and the workspace-wide passes
// a warmup still owes. Without them a kill in either window leaves a
// repository whose mtimes, alias digest and freshness row all look current, so
// the next start's census serves it as fresh.
//
// One row per (generation, repository, kind). Only generation zero is written:
// derived generations are rebuilt from their catalog, never resumed. view_gen
// is kept for symmetry with the sidecars; the purge, orphan and rekey
// statements stay generation-unscoped like every other sweep in
// store_purge.go. The workspace row is the only one with an empty prefix; the
// orphan scan never reports and PurgeRepo never deletes that prefix.
//
// passes is a JSON array: the deferred passes still owed, or for the
// workspace row the repository prefixes the global passes still have to
// cover. An empty string means none.
const repoWorkOutstandingSchemaSQL = `
CREATE TABLE IF NOT EXISTS repo_work_outstanding (
    view_gen    INTEGER NOT NULL DEFAULT 0,
    repo_prefix TEXT    NOT NULL,
    kind        TEXT    NOT NULL,
    phase       TEXT    NOT NULL DEFAULT '',
    passes      TEXT    NOT NULL DEFAULT '',
    started_at  INTEGER NOT NULL,
    attempts    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (view_gen, repo_prefix, kind)
) WITHOUT ROWID`

// createRepoWorkOutstanding is the in-place schema step. schemaSQL creates the
// table on every Open as well; the step exists so the version stamp records
// that a store carries it.
func createRepoWorkOutstanding(tx *sql.Tx) error {
	_, err := tx.Exec(repoWorkOutstandingSchemaSQL)
	return err
}

type repoWorkKey struct {
	prefix string
	kind   graph.RepoWorkKind
}

// Compile-time assertion: the store carries the capability the indexer looks
// for. A wrapping store must forward it, or the markers are silently skipped.
var _ graph.RepoWorkStore = (*Store)(nil)

func encodeRepoWorkPasses(passes []string) string {
	if len(passes) == 0 {
		return ""
	}
	encoded, err := json.Marshal(passes)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// decodeRepoWorkPasses reads the passes column. A value that does not decode
// keeps the row and drops its passes: the row itself is the signal that work
// is outstanding, and refusing to open the store over it would be worse.
func decodeRepoWorkPasses(encoded string) []string {
	if encoded == "" {
		return nil
	}
	var passes []string
	if err := json.Unmarshal([]byte(encoded), &passes); err != nil {
		return nil
	}
	return graph.NormalizeRepoWorkPasses(passes)
}

func cloneRepoWork(w graph.RepoWork) graph.RepoWork {
	if w.Passes != nil {
		w.Passes = append([]string(nil), w.Passes...)
	}
	return w
}

// loadRepoWork fills the mirror from the table once at Open.
func (s *Store) loadRepoWork() error {
	rows, err := s.writerDB.Query(`
SELECT repo_prefix, kind, phase, passes, started_at, attempts
  FROM repo_work_outstanding WHERE view_gen = ?`, baseViewGeneration)
	if err != nil {
		return err
	}
	defer rows.Close()
	loaded := make(map[repoWorkKey]graph.RepoWork)
	for rows.Next() {
		var (
			w      graph.RepoWork
			kind   string
			passes string
		)
		if err := rows.Scan(&w.RepoPrefix, &kind, &w.Phase, &passes, &w.StartedAt, &w.Attempts); err != nil {
			return err
		}
		w.Kind = graph.RepoWorkKind(kind)
		w.Passes = decodeRepoWorkPasses(passes)
		loaded[repoWorkKey{prefix: w.RepoPrefix, kind: w.Kind}] = w
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.repoWorkMu.Lock()
	s.repoWork = loaded
	s.syncRepoWorkRetrackLocked()
	s.repoWorkMu.Unlock()
	return nil
}

func (s *Store) repoWorkGet(prefix string, kind graph.RepoWorkKind) (graph.RepoWork, bool) {
	s.repoWorkMu.Lock()
	defer s.repoWorkMu.Unlock()
	w, ok := s.repoWork[repoWorkKey{prefix: prefix, kind: kind}]
	if !ok {
		return graph.RepoWork{}, false
	}
	return cloneRepoWork(w), true
}

func (s *Store) repoWorkPut(w graph.RepoWork) {
	s.repoWorkMu.Lock()
	defer s.repoWorkMu.Unlock()
	if s.repoWork == nil {
		s.repoWork = make(map[repoWorkKey]graph.RepoWork)
	}
	s.repoWork[repoWorkKey{prefix: w.RepoPrefix, kind: w.Kind}] = cloneRepoWork(w)
	s.syncRepoWorkRetrackLocked()
}

func (s *Store) repoWorkDelete(prefix string, kind graph.RepoWorkKind) {
	s.repoWorkMu.Lock()
	defer s.repoWorkMu.Unlock()
	delete(s.repoWork, repoWorkKey{prefix: prefix, kind: kind})
	s.syncRepoWorkRetrackLocked()
}

// repoWorkDeletePrefix drops every mirrored row of one repository, after a
// purge or rekey committed the matching DELETE.
func (s *Store) repoWorkDeletePrefix(prefix string) {
	s.repoWorkMu.Lock()
	defer s.repoWorkMu.Unlock()
	for key := range s.repoWork {
		if key.prefix == prefix {
			delete(s.repoWork, key)
		}
	}
	s.syncRepoWorkRetrackLocked()
}

func (s *Store) syncRepoWorkRetrackLocked() {
	for key := range s.repoWork {
		if key.kind == graph.RepoWorkRetrack && key.prefix != "" {
			s.repoWorkRetrack.Store(true)
			return
		}
	}
	s.repoWorkRetrack.Store(false)
}

// HasRepoWorkRetrack reports without locking whether any repository currently
// has an active RepoWorkRetrack record.
func (s *Store) HasRepoWorkRetrack() bool {
	if s.coreless() {
		return false
	}
	return s.repoWorkRetrack.Load()
}

func sortRepoWork(rows []graph.RepoWork) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].RepoPrefix != rows[j].RepoPrefix {
			return rows[i].RepoPrefix < rows[j].RepoPrefix
		}
		return rows[i].Kind < rows[j].Kind
	})
}

// RepoWork returns the records held for one repository, ordered by kind. It
// reads only the mirror.
func (s *Store) RepoWork(repoPrefix string) []graph.RepoWork {
	if s.coreless() {
		return nil
	}
	s.repoWorkMu.Lock()
	var out []graph.RepoWork
	for key, w := range s.repoWork {
		if key.prefix == repoPrefix {
			out = append(out, cloneRepoWork(w))
		}
	}
	s.repoWorkMu.Unlock()
	sortRepoWork(out)
	return out
}

// AllRepoWork returns every record, ordered by prefix and kind. It reads only
// the mirror.
func (s *Store) AllRepoWork() []graph.RepoWork {
	if s.coreless() {
		return nil
	}
	s.repoWorkMu.Lock()
	out := make([]graph.RepoWork, 0, len(s.repoWork))
	for _, w := range s.repoWork {
		out = append(out, cloneRepoWork(w))
	}
	s.repoWorkMu.Unlock()
	if len(out) == 0 {
		return nil
	}
	sortRepoWork(out)
	return out
}

func validRepoWorkKey(prefix string, kind graph.RepoWorkKind) error {
	if kind == "" {
		return fmt.Errorf("store_sqlite: work-outstanding record needs a kind")
	}
	if (prefix == "") != (kind == graph.RepoWorkGlobalPasses) {
		return fmt.Errorf("store_sqlite: work-outstanding kind %q with repository prefix %q: only the workspace record has an empty prefix", kind, prefix)
	}
	return nil
}

// BeginRepoWork upserts one record. The records belong to generation zero, so
// a derived handle writes through the base handle. Writes go through the
// active writer, which is the pinned bulk connection while a cold window is
// open: a cold first index marks its repository inside that window.
func (s *Store) BeginRepoWork(work graph.RepoWork) error {
	if s.viewGen != baseViewGeneration {
		return s.atBase().BeginRepoWork(work)
	}
	if err := validRepoWorkKey(work.RepoPrefix, work.Kind); err != nil {
		return err
	}
	next := graph.RepoWork{
		RepoPrefix: work.RepoPrefix,
		Kind:       work.Kind,
		Phase:      work.Phase,
		Passes:     graph.NormalizeRepoWorkPasses(work.Passes),
		StartedAt:  work.StartedAt,
		Attempts:   work.Attempts,
	}
	if next.StartedAt == 0 {
		next.StartedAt = time.Now().Unix()
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.execActiveWriteLocked(context.Background(), `
INSERT INTO repo_work_outstanding (view_gen, repo_prefix, kind, phase, passes, started_at, attempts)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (view_gen, repo_prefix, kind) DO UPDATE SET phase = excluded.phase, passes = excluded.passes`,
		baseViewGeneration, next.RepoPrefix, string(next.Kind), next.Phase,
		encodeRepoWorkPasses(next.Passes), next.StartedAt, next.Attempts); err != nil {
		return fmt.Errorf("store_sqlite: begin %s for %q: %w", next.Kind, next.RepoPrefix, err)
	}
	if prev, ok := s.repoWorkGet(next.RepoPrefix, next.Kind); ok {
		next.StartedAt = prev.StartedAt
		next.Attempts = prev.Attempts
	}
	s.repoWorkPut(next)
	return nil
}

// ClearRepoWorkPasses removes passes from one record and deletes it with its
// last pass. The mirror holds every row the table holds, so a record or pass
// it does not hold costs no write.
func (s *Store) ClearRepoWorkPasses(repoPrefix string, kind graph.RepoWorkKind, passes ...string) error {
	if s.viewGen != baseViewGeneration {
		return s.atBase().ClearRepoWorkPasses(repoPrefix, kind, passes...)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	cur, ok := s.repoWorkGet(repoPrefix, kind)
	if !ok {
		return nil
	}
	drop := make(map[string]struct{}, len(passes))
	for _, p := range passes {
		drop[p] = struct{}{}
	}
	var remaining []string
	for _, p := range cur.Passes {
		if _, gone := drop[p]; !gone {
			remaining = append(remaining, p)
		}
	}
	if len(remaining) == len(cur.Passes) {
		return nil
	}
	ctx := context.Background()
	if len(remaining) == 0 {
		if _, err := s.execActiveWriteLocked(ctx, `
DELETE FROM repo_work_outstanding WHERE view_gen = ? AND repo_prefix = ? AND kind = ?`,
			baseViewGeneration, repoPrefix, string(kind)); err != nil {
			return fmt.Errorf("store_sqlite: end %s for %q: %w", kind, repoPrefix, err)
		}
		s.repoWorkDelete(repoPrefix, kind)
		return nil
	}
	if _, err := s.execActiveWriteLocked(ctx, `
UPDATE repo_work_outstanding SET passes = ? WHERE view_gen = ? AND repo_prefix = ? AND kind = ?`,
		encodeRepoWorkPasses(remaining), baseViewGeneration, repoPrefix, string(kind)); err != nil {
		return fmt.Errorf("store_sqlite: clear %v of %s for %q: %w", passes, kind, repoPrefix, err)
	}
	cur.Passes = remaining
	s.repoWorkPut(cur)
	return nil
}

// EndRepoWork deletes one record.
func (s *Store) EndRepoWork(repoPrefix string, kind graph.RepoWorkKind) error {
	if s.viewGen != baseViewGeneration {
		return s.atBase().EndRepoWork(repoPrefix, kind)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, ok := s.repoWorkGet(repoPrefix, kind); !ok {
		return nil
	}
	if _, err := s.execActiveWriteLocked(context.Background(), `
DELETE FROM repo_work_outstanding WHERE view_gen = ? AND repo_prefix = ? AND kind = ?`,
		baseViewGeneration, repoPrefix, string(kind)); err != nil {
		return fmt.Errorf("store_sqlite: end %s for %q: %w", kind, repoPrefix, err)
	}
	s.repoWorkDelete(repoPrefix, kind)
	return nil
}

// SetRepoWorkAttempts records the recovery count of an existing record.
func (s *Store) SetRepoWorkAttempts(repoPrefix string, kind graph.RepoWorkKind, attempts int) error {
	if s.viewGen != baseViewGeneration {
		return s.atBase().SetRepoWorkAttempts(repoPrefix, kind, attempts)
	}
	if attempts < 0 {
		attempts = 0
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	cur, ok := s.repoWorkGet(repoPrefix, kind)
	if !ok || cur.Attempts == attempts {
		return nil
	}
	if _, err := s.execActiveWriteLocked(context.Background(), `
UPDATE repo_work_outstanding SET attempts = ? WHERE view_gen = ? AND repo_prefix = ? AND kind = ?`,
		attempts, baseViewGeneration, repoPrefix, string(kind)); err != nil {
		return fmt.Errorf("store_sqlite: record attempts of %s for %q: %w", kind, repoPrefix, err)
	}
	cur.Attempts = attempts
	s.repoWorkPut(cur)
	return nil
}

// PublishRepoIndexState is SetRepoIndexState for the end of a whole-repository
// replacement of generation zero. In one transaction on the active writer it
// writes the freshness row, ends the re-track record and replaces the
// deferred-passes record, so no crash point can leave a fresh-looking row over
// a repository whose replacement never finished, nor a published repository
// that still carries a re-track record.
//
// It never inserts a re-track record. Deferred passes are recorded only when
// the re-track record it ended was still there: a repository untracked while
// it was being indexed had its records purged, and gets none back. An older
// deferred-passes record is dropped either way, because the content that owed
// those passes has just been replaced.
//
// The new deferred-passes record inherits the larger recovery count of the two
// records it replaces. A recovery is itself a full index that ends here; if
// the count restarted at zero, a repository whose deferred passes kill the
// process would be re-parsed and killed again on every start without ever
// reaching the bound. An explicit index resets the counts when it starts
// (ResetRepoWorkAttempts), so a successful explicit index starts clean.
//
// A derived handle has no records; it writes only its freshness row.
func (s *Store) PublishRepoIndexState(st graph.RepoIndexState, deferredPasses []string) error {
	if s.viewGen != baseViewGeneration || st.RepoPrefix == "" {
		return s.SetRepoIndexState(st)
	}
	passes := graph.NormalizeRepoWorkPasses(deferredPasses)
	ctx := context.Background()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// Every write to the table holds writeMu and updates the mirror after its
	// commit, so under writeMu the mirror is exactly the table.
	carried := 0
	if prev, ok := s.repoWorkGet(st.RepoPrefix, graph.RepoWorkRetrack); ok {
		carried = prev.Attempts
	}
	if prev, ok := s.repoWorkGet(st.RepoPrefix, graph.RepoWorkDeferredPasses); ok && prev.Attempts > carried {
		carried = prev.Attempts
	}
	tx, err := s.beginWriteContext(ctx)
	if err != nil {
		return fmt.Errorf("store_sqlite: publish index state for %q: %w", st.RepoPrefix, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	dirty := 0
	if st.Dirty {
		dirty = 1
	}
	if _, err := tx.ExecContext(ctx, `
INSERT OR REPLACE INTO repo_index_state
  (view_gen, repo_prefix, indexed_sha, dirty, indexed_at, workspace_fp, node_count, edge_count, extractor_versions)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		baseViewGeneration, st.RepoPrefix, st.IndexedSHA, dirty, st.IndexedAt, st.WorkspaceFP,
		st.NodeCount, st.EdgeCount, st.ExtractorVersions); err != nil {
		return fmt.Errorf("store_sqlite: publish index state for %q: %w", st.RepoPrefix, err)
	}
	res, err := tx.ExecContext(ctx, `
DELETE FROM repo_work_outstanding WHERE view_gen = ? AND repo_prefix = ? AND kind = ?`,
		baseViewGeneration, st.RepoPrefix, string(graph.RepoWorkRetrack))
	if err != nil {
		return fmt.Errorf("store_sqlite: end re-track of %q: %w", st.RepoPrefix, err)
	}
	ended, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store_sqlite: end re-track of %q: %w", st.RepoPrefix, err)
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM repo_work_outstanding WHERE view_gen = ? AND repo_prefix = ? AND kind = ?`,
		baseViewGeneration, st.RepoPrefix, string(graph.RepoWorkDeferredPasses)); err != nil {
		return fmt.Errorf("store_sqlite: replace deferred passes of %q: %w", st.RepoPrefix, err)
	}
	record := ended > 0 && len(passes) > 0
	deferred := graph.RepoWork{
		RepoPrefix: st.RepoPrefix,
		Kind:       graph.RepoWorkDeferredPasses,
		Passes:     passes,
		StartedAt:  time.Now().Unix(),
		Attempts:   carried,
	}
	if record {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO repo_work_outstanding (view_gen, repo_prefix, kind, phase, passes, started_at, attempts)
VALUES (?, ?, ?, '', ?, ?, ?)`,
			baseViewGeneration, st.RepoPrefix, string(graph.RepoWorkDeferredPasses),
			encodeRepoWorkPasses(passes), deferred.StartedAt, deferred.Attempts); err != nil {
			return fmt.Errorf("store_sqlite: record deferred passes of %q: %w", st.RepoPrefix, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store_sqlite: publish index state for %q: %w", st.RepoPrefix, err)
	}
	committed = true
	s.repoWorkDelete(st.RepoPrefix, graph.RepoWorkRetrack)
	s.repoWorkDelete(st.RepoPrefix, graph.RepoWorkDeferredPasses)
	if record {
		s.repoWorkPut(deferred)
	}
	return nil
}

// ResetRepoWorkAttempts zeroes the recovery count of every record of one
// repository. An explicit index request calls it as it starts: the operator
// asked for this index, so the automatic-recovery bound starts over.
func (s *Store) ResetRepoWorkAttempts(repoPrefix string) error {
	if s.viewGen != baseViewGeneration {
		return s.atBase().ResetRepoWorkAttempts(repoPrefix)
	}
	if repoPrefix == "" {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var counted []graph.RepoWork
	s.repoWorkMu.Lock()
	for key, w := range s.repoWork {
		if key.prefix == repoPrefix && w.Attempts != 0 {
			counted = append(counted, w)
		}
	}
	s.repoWorkMu.Unlock()
	if len(counted) == 0 {
		return nil
	}
	if _, err := s.execActiveWriteLocked(context.Background(), `
UPDATE repo_work_outstanding SET attempts = 0 WHERE view_gen = ? AND repo_prefix = ?`,
		baseViewGeneration, repoPrefix); err != nil {
		return fmt.Errorf("store_sqlite: reset recovery attempts of %q: %w", repoPrefix, err)
	}
	for _, w := range counted {
		w.Attempts = 0
		s.repoWorkPut(w)
	}
	return nil
}
