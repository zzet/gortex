package persistence

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Scopes of rows that belong to no single repository. They take the place of
// a repository path. The NUL sets them apart from every real path.
const (
	// DaemonScope holds what the daemon saves for all its repositories.
	DaemonScope = "\x00daemon"
	// GlobalMemoryScope holds the memories that all projects share.
	GlobalMemoryScope = "\x00global"
)

// sharedKeys are the repo keys of these scopes. Unlike the key of a
// repository they are no hash, so they can't be the key of a path.
var sharedKeys = map[string]string{
	DaemonScope:       "daemon_latest",
	GlobalMemoryScope: "global_latest",
}

// joinedKeysMark is the migration_marks kind of a finished JoinDaemonRows.
const joinedKeysMark = "join-earlier-keys"

// joinedTable is a table whose rows move to a shared key. Of the rows with
// the same id, the one with the highest value in newest stays, and the others
// go. But if text names a column, a row with another text in it stays too,
// with a new id. uses is the new value of the column that counts how often the
// row was used.
type joinedTable struct{ name, id, newest, text, counter, uses string }

var (
	notesTable = joinedTable{name: "notes", id: "id", newest: "updated_at", text: "body"}
	// Two rows of one memory are copies: a process of an earlier version that
	// still runs saves the memories it has loaded again, with their count. So
	// the sum would count the same uses twice.
	memoriesTable = joinedTable{name: "memories", id: "id", newest: "updated_at", text: "body",
		counter: "access_count", uses: "MAX(access_count)"}
	suppressionsTable = joinedTable{name: "suppressions", id: "identity_key", newest: "created_at",
		counter: "hit_count", uses: "SUM(hit_count)"}
	promotedToolsTable = joinedTable{name: "promoted_tools", id: "tool", newest: "updated_at",
		counter: "use_count", uses: "SUM(use_count)"}
)

// JoinDaemonRows moves the rows that daemons of earlier versions saved in the
// sidecar of dir to the key of DaemonScope, once.
//
// Those versions made the key from "<working folder>/daemon", so the rows are
// spread over one key for each folder that a daemon was started in, and only
// the hashes are left. A sidecar can also hold the rows of "gortex mcp", when
// its --cache-dir is dir. These have the key of the project's own path and
// must stay. If there are any, only the keys of daemons that ran in one of
// folders are known for certain, and the others are left.
func JoinDaemonRows(dir string, folders []string) (moved, left []string, err error) {
	s, err := OpenSidecar(DefaultSidecarPath(dir))
	if err != nil {
		return nil, nil, err
	}
	key := RepoCacheKey(DaemonScope)
	if s.migrationDone(key, joinedKeysMark) {
		return nil, nil, nil
	}
	tables := []joinedTable{notesTable, memoriesTable, suppressionsTable, promotedToolsTable}
	keys, err := s.earlierKeys(dir, key, tables)
	if err != nil {
		return nil, nil, err
	}
	keys, left = daemonKeys(dir, keys, folders)
	importErr := errors.Join(s.importLegacyNotesOf(dir, keys), s.importLegacyMemoriesOf(dir, keys))
	mark := joinedKeysMark
	if importErr != nil {
		mark = "" // the next start tries the file again
	}
	moved, err = s.joinKeys(keys, key, mark, tables)
	return moved, left, errors.Join(importErr, err)
}

// JoinGlobalMemories moves the memories in the sidecar of dir to the key of
// GlobalMemoryScope. Earlier versions made the key from "<working
// folder>/global". The file holds no other memories, so all of them move.
func JoinGlobalMemories(dir string) error {
	s, err := OpenSidecar(DefaultSidecarPath(dir))
	if err != nil {
		return err
	}
	key := RepoCacheKey(GlobalMemoryScope)
	tables := []joinedTable{memoriesTable}
	keys, err := s.earlierKeys(dir, key, tables)
	if err != nil || len(keys) == 0 {
		return err
	}
	importErr := s.importLegacyMemoriesOf(dir, keys)
	_, err = s.joinKeys(keys, key, "", tables)
	return errors.Join(importErr, err)
}

// earlierKeys returns the keys other than key that have rows in tables, or
// notes or memories in the files of a version before the sidecar.
func (s *SidecarStore) earlierKeys(dir, key string, tables []joinedTable) ([]string, error) {
	keys, err := keysOfRows(s.db, tables)
	if err != nil {
		return nil, fmt.Errorf("persistence: earlier keys: %w", err)
	}
	folders, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("persistence: earlier keys: %w", err)
	}
	for _, folder := range folders {
		if k := folder.Name(); strings.HasSuffix(k, "_latest") && !slices.Contains(keys, k) &&
			hasFile(filepath.Join(dir, k), notesFile, memoriesFile) {
			keys = append(keys, k)
		}
	}
	return slices.DeleteFunc(keys, func(k string) bool { return k == key }), nil
}

// keysOfRows returns the keys that have rows in tables.
func keysOfRows(db interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, tables []joinedTable) ([]string, error) {
	var parts []string
	for _, t := range tables {
		parts = append(parts, `SELECT repo_key FROM `+t.name)
	}
	rows, err := db.Query(strings.Join(parts, ` UNION `) + ` ORDER BY repo_key`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// daemonKeys returns which of keys belong to daemons, and the ones that may
// belong to a "gortex mcp" of one project (see JoinDaemonRows).
func daemonKeys(dir string, keys, folders []string) (daemon, left []string) {
	ran, own := map[string]bool{}, map[string]bool{}
	for _, folder := range folders {
		ran[RepoCacheKey(filepath.Join(folder, "daemon"))] = true
		own[RepoCacheKey(folder)] = true
	}
	mixed := false
	for _, key := range keys {
		// "gortex mcp" writes these files next to its rows; the daemon never did.
		signals := hasFile(filepath.Join(dir, key), feedbackFile, comboFile, frecencyFile)
		mixed = mixed || !ran[key] && (own[key] || signals)
	}
	if !mixed {
		return keys, nil
	}
	for _, key := range keys {
		if ran[key] {
			daemon = append(daemon, key)
		} else {
			left = append(left, key)
		}
	}
	return daemon, left
}

// hasFile reports whether dir holds a file with one of names.
func hasFile(dir string, names ...string) bool {
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

func (s *SidecarStore) importLegacyNotesOf(dir string, keys []string) error {
	var errs []error
	for _, key := range keys {
		errs = append(errs, s.MigrateLegacyNotes(key, filepath.Join(dir, key)))
	}
	return errors.Join(errs...)
}

func (s *SidecarStore) importLegacyMemoriesOf(dir string, keys []string) error {
	var errs []error
	for _, key := range keys {
		errs = append(errs, s.MigrateLegacyMemories(key, filepath.Join(dir, key)))
	}
	return errors.Join(errs...)
}

// joinKeys moves the rows of tables from the keys in from to the key to, in
// one transaction, and records mark for to unless it is empty. It returns
// the keys that had rows, and writes nothing if there are none and no mark.
func (s *SidecarStore) joinKeys(from []string, to, mark string, tables []joinedTable) (moved []string, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	defer func() {
		if err != nil {
			moved, err = nil, fmt.Errorf("persistence: join earlier keys: %w", err)
		}
	}()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() // no-op once Commit succeeds

	keys, err := keysOfRows(tx, tables)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if slices.Contains(from, key) {
			moved = append(moved, key)
		}
	}
	if len(moved) > 0 {
		if err := joinRows(tx, moved, to, tables); err != nil {
			return nil, err
		}
	}
	if mark != "" {
		if err := setMigrationMark(tx, to, mark); err != nil {
			return nil, err
		}
	}
	return moved, tx.Commit()
}

func joinRows(tx *sql.Tx, from []string, to string, tables []joinedTable) error {
	args := []any{to}
	for _, key := range from {
		args = append(args, key)
	}
	earlier := `(?` + strings.Repeat(`,?`, len(from)-1) + `)`
	all := `(?` + strings.Repeat(`,?`, len(from)) + `)`

	for _, t := range tables {
		if t == promotedToolsTable {
			if err := joinSessionEpochs(tx, args, all); err != nil {
				return err
			}
		}
		order := ` OVER (PARTITION BY ` + t.id + ` ORDER BY ` + t.newest + ` DESC, repo_key)`
		if t.text != "" {
			if _, err := tx.Exec(`
				UPDATE `+t.name+` SET `+t.id+` = `+t.id+` || '-' || lower(hex(randomblob(4)))
				WHERE (repo_key, `+t.id+`) IN (
					SELECT repo_key, `+t.id+` FROM (
						SELECT repo_key, `+t.id+`, `+t.text+` <> FIRST_VALUE(`+t.text+`)`+order+` AS differs
						FROM `+t.name+` WHERE repo_key IN `+all+`
					) WHERE differs
				)`, args...); err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
		}
		if t.counter != "" {
			if _, err := tx.Exec(`
				UPDATE `+t.name+` SET `+t.counter+` = joined.uses
				FROM (
					SELECT repo_key AS key, `+t.id+` AS id, ROW_NUMBER()`+order+` AS place,
						`+t.uses+` OVER (PARTITION BY `+t.id+`) AS uses
					FROM `+t.name+` WHERE repo_key IN `+all+`
				) AS joined
				WHERE place = 1 AND `+t.name+`.repo_key = joined.key AND `+t.name+`.`+t.id+` = joined.id
					AND `+t.counter+` <> joined.uses`, args...); err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
		}
		if _, err := tx.Exec(`
			DELETE FROM `+t.name+` WHERE (repo_key, `+t.id+`) IN (
				SELECT repo_key, `+t.id+` FROM (
					SELECT repo_key, `+t.id+`, ROW_NUMBER()`+order+` AS place
					FROM `+t.name+` WHERE repo_key IN `+all+`
				) WHERE place > 1
			)`, args...); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		if _, err := tx.Exec(`UPDATE `+t.name+` SET repo_key = ? WHERE repo_key IN `+earlier, args...); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
	}
	// The rows that came in may still have symbol ids of the old form.
	_, err := tx.Exec(`DELETE FROM migration_marks WHERE repo_key = ? AND kind = ?`, to, prefixSymbolIDsMark)
	return err
}

// joinSessionEpochs gives the keys in args the session count of the highest
// one. Each key counted its own sessions, so the epochs of its tools shift by
// the same number, and a tool stays unused for as many sessions as before.
func joinSessionEpochs(tx *sql.Tx, args []any, all string) error {
	var epoch int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(session_epoch), 0) FROM tool_surface_meta WHERE repo_key IN `+all,
		args...).Scan(&epoch); err != nil {
		return fmt.Errorf("tool_surface_meta: %w", err)
	}
	if epoch == 0 {
		return nil
	}
	const own = `COALESCE((SELECT session_epoch FROM tool_surface_meta AS m
		WHERE m.repo_key = promoted_tools.repo_key), last_used_epoch)`
	if _, err := tx.Exec(`
		UPDATE promoted_tools SET
			promoted_epoch  = promoted_epoch  + ? - `+own+`,
			last_used_epoch = last_used_epoch + ? - `+own+`
		WHERE repo_key IN `+all, append([]any{epoch, epoch}, args...)...); err != nil {
		return fmt.Errorf("promoted_tools: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM tool_surface_meta WHERE repo_key IN `+all, args...); err != nil {
		return fmt.Errorf("tool_surface_meta: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO tool_surface_meta (repo_key, session_epoch) VALUES (?, ?)`,
		args[0], epoch); err != nil {
		return fmt.Errorf("tool_surface_meta: %w", err)
	}
	return nil
}
