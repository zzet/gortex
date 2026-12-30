package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

// The max-one writer pool and its pinned bulk connection share one TEMP
// database. A row is one capture, not one repo: a second capture cannot clear
// a prior failure, and a replacement connection cannot reuse a live token.
var nextInitialCopyID atomic.Int64

const initialCopyWatch = "gortex_initial_copy_watch"

var initialCopyTables = append(payloadSweepTables(), "nodes", "edges")
var initialCopyEvents = [...]string{"INSERT", "UPDATE", "DELETE"}

// INSERT OR REPLACE can silently delete a row without firing DELETE.
// Only the displaced owner needs a BEFORE check: AFTER INSERT/UPDATE
// handles the new row and skips ignored inserts and no-op upserts.
var initialCopyReplacements = [...]struct{ table, when, owners string }{
	{"nodes", "NEW.view_gen=0", `EXISTS (SELECT 1 FROM main.nodes displaced
		WHERE displaced.view_gen=0 AND displaced.id=NEW.id AND displaced.repo_prefix<>NEW.repo_prefix
		AND (` + initialCopyNodeOwner("displaced") + `))`},
	{"edges", "NEW.id>0", `EXISTS (SELECT 1 FROM main.edges displaced
		WHERE displaced.view_gen=0 AND displaced.id=NEW.id AND ` + initialCopyEdgeOwner("displaced") + `)`},
}

// CaptureInitialCopyWitness starts watching generation zero before planning.
// The caller must release the witness after publication or abandonment.
func (s *Store) CaptureInitialCopyWitness(ctx context.Context, repo string) (*PayloadInputWitness, error) {
	if ctx == nil || s.coreless() || repo == "" {
		return nil, fmt.Errorf("%w: invalid initial copy witness", ErrCatalogInvalidValue)
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer s.writeMu.Unlock()
	conn, release, err := s.activeWriteConnLocked(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	tx, err := s.beginWriteOnConnContext(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var installed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM temp.sqlite_schema WHERE type='table' AND name=?)`, initialCopyWatch).Scan(&installed); err != nil {
		return nil, err
	}
	if !installed {
		if err := installInitialCopyWatch(ctx, tx); err != nil {
			return nil, err
		}
	}
	id := nextInitialCopyID.Add(1)
	if id <= 0 {
		panic("store_sqlite: initial copy witness identity exhausted")
	}
	// data_version changes only for commits by another connection. An
	// out-of-band writer cannot fire our TEMP triggers; fail closed there.
	if _, err := tx.ExecContext(ctx, `INSERT INTO temp.`+initialCopyWatch+` (id, watched_repo, version)
		SELECT ?, ?, data_version FROM pragma_data_version`, id, repo); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.initialCopyWatchActive = true
	return &PayloadInputWitness{core: s.storeCore, admin: s.payloadInputAdminRevision.Load(), initialCopyID: id, initialRepo: repo}, nil
}

func (w *PayloadInputWitness) initialCopyRepo() string {
	if w == nil {
		return ""
	}
	return w.initialRepo
}

func (w *PayloadInputWitness) validateInitialCopyTx(ctx context.Context, tx *sql.Tx) error {
	if tx == nil {
		return ErrPayloadInputChanged
	}
	return w.validateInitialCopy(ctx, tx)
}

func (w *PayloadInputWitness) validateInitialCopy(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	if w == nil || w.initialCopyID == 0 || w.core == nil || w.core.closed.Load() || w.admin != w.core.payloadInputAdminRevision.Load() {
		return ErrPayloadInputChanged
	}
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT NOT dirty AND version = (SELECT data_version FROM pragma_data_version)
		AND (SELECT count(*) FROM temp.sqlite_schema WHERE type='trigger' AND name GLOB '`+initialCopyWatch+`_*') = ?
		FROM temp.`+initialCopyWatch+` WHERE id = ? AND watched_repo = ?`,
		len(initialCopyTables)*len(initialCopyEvents)+len(initialCopyReplacements), w.initialCopyID, w.initialRepo).Scan(&valid)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, sql.ErrConnDone) || isNoSuchTableErr(err) {
			return ErrPayloadInputChanged
		}
		return err
	}
	if !valid {
		return ErrPayloadInputChanged
	}
	return nil
}

// ReleaseInitialCopyWitness tears down the triggers only after the last
// capture on this writer. It must also work after cancellation or reconnect.
func (w *PayloadInputWitness) ReleaseInitialCopyWitness(s *Store) error {
	if w == nil || w.initialCopyID == 0 {
		return nil
	}
	if s.coreless() || w.core != s.storeCore {
		return ErrPayloadInputChanged
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() {
		return nil
	}
	ctx := context.Background()
	conn, release, err := s.activeWriteConnLocked(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM temp.`+initialCopyWatch+` WHERE id=?`, w.initialCopyID); err != nil {
		if isNoSuchTableErr(err) {
			s.initialCopyWatchActive = false
			return nil
		}
		return err
	}
	var active bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM temp.` + initialCopyWatch + `)`).Scan(&active); err != nil {
		return err
	}
	if !active {
		var ddl strings.Builder
		for _, table := range initialCopyTables {
			for _, event := range initialCopyEvents {
				fmt.Fprintf(&ddl, "DROP TRIGGER IF EXISTS temp.%s_%s_%s;", initialCopyWatch, table, event)
			}
		}
		for _, r := range initialCopyReplacements {
			fmt.Fprintf(&ddl, "DROP TRIGGER IF EXISTS temp.%s_%s_displaced;", initialCopyWatch, r.table)
		}
		ddl.WriteString(`DROP TABLE temp.` + initialCopyWatch)
		if _, err := tx.Exec(ddl.String()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.initialCopyWatchActive = active
	return nil
}

// SQLite cannot attach a trigger to a virtual table. An in-place content
// update keeps the docid map unchanged, so mark its owner explicitly in
// the same transaction. A replacement writer has lost all TEMP witnesses;
// validation already refuses them, but the edit itself must still succeed.
func (s *Store) noteContentBodyChangeTx(tx *sql.Tx, repo string) error {
	if s.viewGen != baseViewGeneration || !s.initialCopyWatchActive {
		return nil
	}
	_, err := tx.Exec(`UPDATE temp.`+initialCopyWatch+` SET dirty=1 WHERE dirty=0 AND watched_repo=?`, repo)
	if err != nil && isNoSuchTableErr(err) {
		s.initialCopyWatchActive = false
		return nil
	}
	return err
}

// The trigger write rolls back with its input write. Its dirty bit is sticky
// across commits, including an edit followed by a byte-identical restoration.
// Only internal table names enter the DDL; repo names are bound as data.
func installInitialCopyWatch(ctx context.Context, tx *sql.Tx) error {
	var ddl strings.Builder
	ddl.WriteString(`CREATE TEMP TABLE ` + initialCopyWatch + ` (
		id INTEGER PRIMARY KEY, watched_repo TEXT NOT NULL, version INTEGER NOT NULL, dirty INTEGER NOT NULL DEFAULT 0);`)
	for _, table := range initialCopyTables {
		columns, err := generationCopyColumns(ctx, tx, table)
		if err != nil {
			return err
		}
		for _, event := range initialCopyEvents {
			timing, when, owners := initialCopyTrigger(table, event, columns)
			fmt.Fprintf(&ddl, `CREATE TEMP TRIGGER %[1]s_%[2]s_%[3]s %[4]s %[3]s ON main.%[2]s WHEN %[5]s
				BEGIN UPDATE %[1]s SET dirty=1 WHERE dirty=0 AND (%[6]s); END;`,
				initialCopyWatch, table, event, timing, when, owners)
		}
	}
	for _, r := range initialCopyReplacements {
		fmt.Fprintf(&ddl, `CREATE TEMP TRIGGER %[1]s_%[2]s_displaced BEFORE INSERT ON main.%[2]s WHEN %[3]s
			BEGIN UPDATE %[1]s SET dirty=1 WHERE dirty=0 AND (%[4]s); END;`,
			initialCopyWatch, r.table, r.when, r.owners)
	}
	_, err := tx.ExecContext(ctx, ddl.String())
	return err
}

func initialCopyTrigger(table, event string, columns []string) (timing, when, owners string) {
	timing = "AFTER"
	var guards, predicates []string
	for _, row := range []string{"OLD", "NEW"} {
		if row == "OLD" && event == "INSERT" || row == "NEW" && event == "DELETE" {
			continue
		}
		guard := row + ".view_gen=0"
		predicate := "1"
		switch {
		case table == "nodes":
			predicate = initialCopyNodeOwner(row)
			// Even a foreign node can suppress or expose a sourceless link.
			keyChange := "1"
			if event == "UPDATE" {
				keyChange = "(OLD.id <> NEW.id OR OLD.view_gen <> NEW.view_gen)"
			}
			predicate += ` OR (` + keyChange + ` AND EXISTS (
				SELECT 1 FROM main.symbol_ids s CROSS JOIN main.edges e ON e.view_gen=0 AND e.from_key=s.key
				WHERE s.text=` + row + `.id AND ` + initialCopySourceless("e") + `))`
		case table == "edges":
			predicate = initialCopyEdgeOwner(row)
		case slices.Contains(columns, "repo_prefix"):
			predicate = row + ".repo_prefix=watched_repo"
			// INSERT OR REPLACE does not fire DELETE triggers. Inspect the
			// displaced owner before writes to keys not scoped by repo.
			if row == "NEW" && slices.Contains(columns, "node_id") {
				timing = "BEFORE"
				predicate += ` OR watched_repo=(SELECT repo_prefix FROM main.` + table + ` WHERE view_gen=0 AND node_id=NEW.node_id)`
			}
			if row == "NEW" && slices.Contains(columns, "fts_rowid") {
				// Docids are unique even across generations.
				timing = "BEFORE"
				guard = "1"
				predicate = `(NEW.view_gen=0 AND (` + predicate + `)) OR watched_repo=(SELECT repo_prefix FROM main.` + table + ` WHERE view_gen=0 AND fts_rowid=NEW.fts_rowid)`
			}
		}
		guards = append(guards, guard)
		predicates = append(predicates, guard+" AND ("+predicate+")")
	}
	return timing, strings.Join(guards, " OR "), strings.Join(predicates, " OR ")
}

func initialCopyNodeOwner(row string) string {
	key := "(SELECT key FROM main.symbol_ids WHERE text=" + row + ".id)"
	return row + `.repo_prefix=watched_repo OR (` + row + `.repo_prefix='' AND ` + initialCopySharedOwner(key) + `)`
}

// A shared node may not have been copied yet. Walk its incoming links in
// generation zero, not the partial destination. UNION breaks shared cycles.
// An owned or eligible sourceless predecessor ends the walk; a shared source
// is itself a root if it has any link recorded in a watched file.
func initialCopySharedOwner(key string) string {
	return `EXISTS (WITH RECURSIVE sources(k, root) AS (
		SELECT ` + key + `, 0
		UNION
		SELECT e.from_key, n.repo_prefix IS NOT '' FROM sources a
		CROSS JOIN main.edges e ON e.view_gen=0 AND e.to_key=a.k
		CROSS JOIN main.symbol_ids s ON s.key=e.from_key
		LEFT JOIN main.nodes n ON n.view_gen=0 AND n.id=s.text
		WHERE NOT a.root AND (` + initialCopyRootEdge("e") + ` OR (` + initialCopySharedLink("e") + `))
	) SELECT 1 FROM sources a WHERE a.root OR EXISTS (
		SELECT 1 FROM main.edges e WHERE e.view_gen=0 AND e.from_key=a.k AND ` + initialCopyFileOwner("e") + `))`
}

// Match generationCopyEdgesFromSQL, generationCopySharedLinkSQL and
// generationCopySourcelessEdgesSQL. A shared source's own link is copied
// only when the source is reachable; a link in a watched file seeds it.
func initialCopyEdgeOwner(row string) string {
	return `EXISTS (SELECT 1 FROM main.symbol_ids s LEFT JOIN main.nodes n ON n.view_gen=0 AND n.id=s.text
		WHERE s.key=` + row + `.from_key AND (` + initialCopyRootEdge(row) + ` OR
		 (` + initialCopySharedLink(row) + ` AND ` + initialCopySharedOwner(row+".from_key") + `)))`
}

func initialCopyRootEdge(row string) string {
	return `n.repo_prefix=watched_repo OR (n.repo_prefix='' AND ` + initialCopyFileOwner(row) + `)
		OR (n.id IS NULL AND ` + initialCopySourceless(row) + `)`
}

func initialCopySharedLink(row string) string {
	return `n.repo_prefix='' AND ` + row + `.file_key=(SELECT key FROM main.edge_paths WHERE text=n.file_path)`
}

func initialCopyFileOwner(row string) string {
	return `EXISTS (SELECT 1 FROM main.edge_paths p CROSS JOIN main.nodes f ON f.view_gen=0 AND f.id=p.text
		WHERE p.key=` + row + `.file_key AND f.repo_prefix=watched_repo)`
}

func initialCopySourceless(row string) string {
	return `s.text >= watched_repo || '/' AND s.text < watched_repo || '0' AND
		((s.text >= watched_repo || '/` + graph.UnresolvedMarker + `' AND s.text < watched_repo || '/unresolved:;') OR ` + initialCopyFileOwner(row) + `)`
}
