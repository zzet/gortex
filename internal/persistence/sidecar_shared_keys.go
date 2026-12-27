package persistence

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
// with a new id.
type joinedTable struct{ name, id, newest, text string }

var (
	notesTable         = joinedTable{"notes", "id", "updated_at", "body"}
	memoriesTable      = joinedTable{"memories", "id", "updated_at", "body"}
	suppressionsTable  = joinedTable{"suppressions", "identity_key", "created_at", ""}
	promotedToolsTable = joinedTable{"promoted_tools", "tool", "updated_at", ""}
)

// JoinDaemonRows moves the rows that daemons of earlier versions saved in the
// sidecar of dir to the key of DaemonScope, once.
//
// Those versions made the key from "<working folder>/daemon", so the rows are
// spread over one key for each folder that a daemon was started in, and only
// the hashes are left. A sidecar can also hold the rows of "gortex mcp", when
// its --cache-dir is dir. These have the key of the project's own path and
// must stay. If there are any, only the keys of daemons that ran in one of
// folders are known for certain, and JoinDaemonRows returns the others.
func JoinDaemonRows(dir string, folders []string) (left []string, err error) {
	s, err := OpenSidecar(DefaultSidecarPath(dir))
	if err != nil {
		return nil, err
	}
	key := RepoCacheKey(DaemonScope)
	if s.migrationDone(key, joinedKeysMark) {
		return nil, nil
	}
	tables := []joinedTable{notesTable, memoriesTable, suppressionsTable, promotedToolsTable}
	keys, err := s.keysExcept(dir, key, tables)
	if err != nil {
		return nil, err
	}
	keys, left = daemonKeys(dir, keys, folders)
	importErr := errors.Join(s.importLegacyNotesOf(dir, keys), s.importLegacyMemoriesOf(dir, keys))
	mark := joinedKeysMark
	if importErr != nil {
		mark = "" // the next start tries the file again
	}
	return left, errors.Join(importErr, s.joinKeys(keys, key, mark, tables))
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
	keys, err := s.keysExcept(dir, key, tables)
	if err != nil || len(keys) == 0 {
		return err
	}
	return errors.Join(s.importLegacyMemoriesOf(dir, keys), s.joinKeys(keys, key, "", tables))
}

// keysExcept returns the keys other than key that have rows in tables, or
// notes or memories in the files of a version before the sidecar.
func (s *SidecarStore) keysExcept(dir, key string, tables []joinedTable) ([]string, error) {
	seen := map[string]bool{key: true}
	var keys []string
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, t := range tables {
		rows, err := s.db.Query(`SELECT DISTINCT repo_key FROM ` + t.name + ` ORDER BY repo_key`)
		if err != nil {
			return nil, fmt.Errorf("persistence: keys of %s: %w", t.name, err)
		}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("persistence: keys of %s: %w", t.name, err)
			}
			add(k)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("persistence: keys of %s: %w", t.name, err)
		}
	}
	folders, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("persistence: earlier keys: %w", err)
	}
	for _, folder := range folders {
		if k := folder.Name(); strings.HasSuffix(k, "_latest") && hasFile(filepath.Join(dir, k), notesFile, memoriesFile) {
			add(k)
		}
	}
	return keys, nil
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
// one transaction, and records mark for to unless it is empty.
func (s *SidecarStore) joinKeys(from []string, to, mark string, tables []joinedTable) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("persistence: join earlier keys: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op once Commit succeeds

	if len(from) > 0 {
		if err := joinRows(tx, from, to, tables); err != nil {
			return fmt.Errorf("persistence: join earlier keys: %w", err)
		}
	}
	if mark != "" {
		if err := setMigrationMark(tx, to, mark); err != nil {
			return fmt.Errorf("persistence: join earlier keys: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("persistence: join earlier keys: %w", err)
	}
	return nil
}

func joinRows(tx *sql.Tx, from []string, to string, tables []joinedTable) error {
	args := []any{to}
	for _, key := range from {
		args = append(args, key)
	}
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
		if _, err := tx.Exec(`
			DELETE FROM `+t.name+` WHERE (repo_key, `+t.id+`) IN (
				SELECT repo_key, `+t.id+` FROM (
					SELECT repo_key, `+t.id+`, ROW_NUMBER()`+order+` AS place
					FROM `+t.name+` WHERE repo_key IN `+all+`
				) WHERE place > 1
			)`, args...); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		if _, err := tx.Exec(`UPDATE `+t.name+` SET repo_key = ? WHERE repo_key IN `+all,
			append([]any{to}, args...)...); err != nil {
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
