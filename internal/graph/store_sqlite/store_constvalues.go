package store_sqlite

import (
	"database/sql"
	"github.com/zzet/gortex/internal/graph"
)

// Compile-time assertions that the SQLite Store satisfies the optional
// constant-value persistence capability. A KindConstant node's literal
// value lives in this queryable sidecar (not the JSON Meta blob)
// so the resolver can dereference a const-identifier dispatch name across
// files without an unindexable per-node blob decode.
var (
	_ graph.ConstantValueWriter       = (*Store)(nil)
	_ graph.ConstantValueRepoReplacer = (*Store)(nil)
	_ graph.ConstantValueReader       = (*Store)(nil)
)

// constValueChunk bounds rows per multi-row INSERT (5 params/row; 80 rows
// = 400 host params, well under SQLite's 999 default).
const constValueChunk = 80

// BulkSetConstantValues persists constant values for one repo prefix in a
// single transaction, chunked under the host-parameter limit. Idempotent
// on the node_id primary key. Empty input is a no-op.
func (s *Store) BulkSetConstantValues(repoPrefix string, rows []graph.ConstantValueRow) error {
	if len(rows) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.beginWrite()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after Commit is a no-op

	changed, err := s.setConstantValuesTx(tx, repoPrefix, rows)
	if err != nil {
		return err
	}
	return s.commitConstantInput(tx, changed)
}

// ReplaceConstantValues atomically replaces the authoritative repository
// projection. The repo-wide delete is index-backed and the insert remains
// bounded by constValueChunk; empty rows intentionally clear stale values.
func (s *Store) ReplaceConstantValues(repoPrefix string, rows []graph.ConstantValueRow) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.beginWrite()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after Commit is a no-op
	equal, err := s.constantRepoEqualsTx(tx, repoPrefix, rows)
	if err != nil {
		return err
	}
	if equal {
		return tx.Commit()
	}
	if _, err := tx.Exec(`DELETE FROM constant_values WHERE view_gen = ? AND repo_prefix = ?`, s.viewGen, repoPrefix); err != nil {
		return err
	}
	for start := 0; start < len(rows); start += constValueChunk {
		end := start + constValueChunk
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		args := make([]any, 0, len(batch)*5)
		stmt := make([]byte, 0, 96+len(batch)*16)
		stmt = append(stmt, "INSERT INTO constant_values (view_gen, node_id, repo_prefix, file_path, value) VALUES "...)
		for i, row := range batch {
			if i > 0 {
				stmt = append(stmt, ',')
			}
			stmt = append(stmt, "(?, ?, ?, ?, ?)"...)
			args = append(args, s.viewGen, row.NodeID, repoPrefix, row.FilePath, row.Value)
		}
		if _, err := tx.Exec(string(stmt), args...); err != nil {
			return err
		}
	}
	return s.commitConstantInput(tx, true)
}

// DeleteConstantValuesByFiles drops all constant values sourced in the
// supplied files for one repo prefix, chunked into `file_path IN (…)`
// DELETEs. Empty input is a no-op.
func (s *Store) DeleteConstantValuesByFiles(repoPrefix string, files []string) error {
	if len(files) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.beginWrite()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after Commit is a no-op

	changed, err := s.deleteConstantValuesTx(tx, repoPrefix, files)
	if err != nil {
		return err
	}
	return s.commitConstantInput(tx, changed)
}

// ReplaceConstantValuesByFiles makes rows everything that is stored for the
// supplied files, in one transaction: a failed insert keeps the prior rows.
func (s *Store) ReplaceConstantValuesByFiles(repoPrefix string, files []string, rows []graph.ConstantValueRow) error {
	if len(files) == 0 && len(rows) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.beginWrite()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after Commit is a no-op

	deleted, err := s.deleteConstantValuesTx(tx, repoPrefix, files)
	if err != nil {
		return err
	}
	set, err := s.setConstantValuesTx(tx, repoPrefix, rows)
	if err != nil {
		return err
	}
	return s.commitConstantInput(tx, deleted || set)
}

// setConstantValuesTx upserts rows and reports whether any of them changed.
func (s *Store) setConstantValuesTx(tx *sql.Tx, repoPrefix string, rows []graph.ConstantValueRow) (bool, error) {
	changed := false
	for start := 0; start < len(rows); start += constValueChunk {
		end := start + constValueChunk
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		args := make([]any, 0, len(batch)*5)
		stmt := make([]byte, 0, 96+len(batch)*16)
		stmt = append(stmt, "INSERT INTO constant_values (view_gen, node_id, repo_prefix, file_path, value) VALUES "...)
		for i, r := range batch {
			if i > 0 {
				stmt = append(stmt, ',')
			}
			stmt = append(stmt, "(?, ?, ?, ?, ?)"...)
			args = append(args, s.viewGen, r.NodeID, repoPrefix, r.FilePath, r.Value)
		}
		stmt = append(stmt, " ON CONFLICT(view_gen,node_id) DO UPDATE SET repo_prefix=excluded.repo_prefix,file_path=excluded.file_path,value=excluded.value WHERE repo_prefix IS NOT excluded.repo_prefix OR file_path IS NOT excluded.file_path OR value IS NOT excluded.value"...)
		result, err := tx.Exec(string(stmt), args...)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		changed = changed || n > 0
	}
	return changed, nil
}

// deleteConstantValuesTx deletes the rows of files and reports whether there
// were any.
func (s *Store) deleteConstantValuesTx(tx *sql.Tx, repoPrefix string, files []string) (bool, error) {
	changed := false
	for start := 0; start < len(files); start += constValueChunk {
		end := start + constValueChunk
		if end > len(files) {
			end = len(files)
		}
		chunk := files[start:end]
		args := make([]any, 0, len(chunk)+2)
		args = append(args, s.viewGen, repoPrefix)
		stmt := make([]byte, 0, 64+len(chunk)*2)
		stmt = append(stmt, "DELETE FROM constant_values WHERE view_gen = ? AND repo_prefix = ? AND file_path IN ("...)
		for i, f := range chunk {
			if i > 0 {
				stmt = append(stmt, ',')
			}
			stmt = append(stmt, '?')
			args = append(args, f)
		}
		stmt = append(stmt, ')')
		result, err := tx.Exec(string(stmt), args...)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		changed = changed || n > 0
	}
	return changed, nil
}

// ConstantValuesByNodeIDs returns the persisted values for the supplied
// node ids (omitting ids with no recorded value). Always non-nil.
func (s *Store) ConstantValuesByNodeIDs(nodeIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(nodeIDs))
	if len(nodeIDs) == 0 {
		return out, nil
	}
	for start := 0; start < len(nodeIDs); start += constValueChunk {
		end := start + constValueChunk
		if end > len(nodeIDs) {
			end = len(nodeIDs)
		}
		chunk := nodeIDs[start:end]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, s.viewGen)
		stmt := make([]byte, 0, 64+len(chunk)*2)
		stmt = append(stmt, "SELECT node_id, value FROM constant_values WHERE view_gen = ? AND node_id IN ("...)
		for i, id := range chunk {
			if i > 0 {
				stmt = append(stmt, ',')
			}
			stmt = append(stmt, '?')
			args = append(args, id)
		}
		stmt = append(stmt, ')')
		rows, err := s.db.Query(string(stmt), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, val string
			if err := rows.Scan(&id, &val); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[id] = val
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// commitConstantInput runs under writeMu. Failed or unchanged transactions do
// not withdraw an input witness; every committed sidecar change does.
func (s *Store) commitConstantInput(tx *sql.Tx, changed bool) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	if changed {
		s.constantInputCounter(s.viewGen).Add(1)
	}
	return nil
}

func (s *Store) constantRepoEqualsTx(tx *sql.Tx, repo string, want []graph.ConstantValueRow) (bool, error) {
	rows, err := tx.Query("SELECT node_id,file_path,value FROM constant_values WHERE view_gen=? AND repo_prefix=?", s.viewGen, repo)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	current := map[string]graph.ConstantValueRow{}
	for rows.Next() {
		var r graph.ConstantValueRow
		if err := rows.Scan(&r.NodeID, &r.FilePath, &r.Value); err != nil {
			return false, err
		}
		current[r.NodeID] = r
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(current) != len(want) {
		return false, nil
	}
	seen := map[string]bool{}
	for _, r := range want {
		if seen[r.NodeID] {
			return false, nil
		}
		seen[r.NodeID] = true
		old, ok := current[r.NodeID]
		if !ok || old != r {
			return false, nil
		}
	}
	return true, nil
}
