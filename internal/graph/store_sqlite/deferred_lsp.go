package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
)

const deferredLSPPagesSchemaSQL = `
CREATE TABLE IF NOT EXISTS deferred_lsp_pages (
    view_gen INTEGER NOT NULL,
    page_no  INTEGER NOT NULL CHECK (page_no >= 0),
    payload  BLOB NOT NULL,
    PRIMARY KEY (view_gen, page_no)
) WITHOUT ROWID;
`

func createDeferredLSPPages(tx *sql.Tx) error {
	_, err := tx.Exec(deferredLSPPagesSchemaSQL)
	return err
}

// HasDeferredLSP probes this generation without reading the checkpoint blobs.
func (s *Store) HasDeferredLSP(ctx context.Context) (bool, error) {
	var found bool
	err := s.readPool().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM deferred_lsp_pages WHERE view_gen = ?)`, s.viewGen).Scan(&found)
	return found, err
}

// LoadDeferredLSP reads one snapshot in page order. A gap must not silently
// renumber the remaining pages or turn a data page into the cursor.
func (s *Store) LoadDeferredLSP(ctx context.Context) ([][]byte, error) {
	rows, err := s.readPool().QueryContext(ctx, `
SELECT page_no, payload FROM deferred_lsp_pages WHERE view_gen = ? ORDER BY page_no`, s.viewGen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pages [][]byte
	for rows.Next() {
		var pos int
		var payload []byte
		if err := rows.Scan(&pos, &payload); err != nil {
			return nil, err
		}
		if pos != len(pages) {
			return nil, fmt.Errorf("store_sqlite: deferred LSP generation %d: missing page %d", s.viewGen, len(pages))
		}
		pages = append(pages, payload)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return pages, nil
}

// SaveDeferredLSP atomically replaces this generation's checkpoint. The resolver
// numbers pages from the tail so advancing the cursor leaves most blobs in place.
// This is resolver bookkeeping, not a graph or analysis mutation.
func (s *Store) SaveDeferredLSP(ctx context.Context, pages [][]byte) (err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if err := s.refuseSealedPayloadWriteContext(ctx); err != nil {
		return err
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return err
	}
	defer owner.finish(&err)

	if _, err := owner.tx.ExecContext(ctx,
		`DELETE FROM deferred_lsp_pages WHERE view_gen = ? AND page_no >= ?`, s.viewGen, len(pages)); err != nil {
		return err
	}
	if len(pages) != 0 {
		stmt, err := owner.tx.PrepareContext(ctx, `
INSERT INTO deferred_lsp_pages (view_gen, page_no, payload) VALUES (?, ?, ?)
ON CONFLICT(view_gen, page_no) DO UPDATE SET payload = excluded.payload
WHERE deferred_lsp_pages.payload <> excluded.payload`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for pos, payload := range pages {
			if _, err := stmt.ExecContext(ctx, s.viewGen, pos, payload); err != nil {
				return fmt.Errorf("store_sqlite: save deferred LSP page %d: %w", pos, err)
			}
		}
	}
	return owner.commit(ctx)
}
