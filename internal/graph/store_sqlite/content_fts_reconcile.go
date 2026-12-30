package store_sqlite

import (
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

type contentSectionKey struct {
	filePath string
	nodeID   string
	ordinal  string
}

type contentSectionMatch struct {
	docid     int64
	found     bool
	identical bool
}

type contentSectionUpdate struct {
	docid int64
	body  string
}

// reconcileContentFileGroupTx prunes unwanted owned documents, updates changed
// bodies, and returns only new sections for the usual shared insert path. The
// caller's write transaction keeps the ownership proof and mutations together.
func (s *Store) reconcileContentFileGroupTx(
	tx *sql.Tx,
	repoPrefix, pathsJSON string,
	items []graph.ContentFTSItem,
) ([]graph.ContentFTSItem, error) {
	matches, stale, err := s.matchContentFileGroupTx(tx, repoPrefix, pathsJSON, items)
	if err != nil {
		return nil, err
	}
	if len(stale) > 0 {
		idsJSON, err := json.Marshal(stale)
		if err != nil {
			return nil, err
		}
		predicate := `view_gen = ? AND repo_prefix = ?
AND fts_rowid IN (SELECT CAST(value AS INTEGER) FROM json_each(?))`
		if _, err := deleteContentFTSByOwnershipTx(tx, predicate, s.viewGen, repoPrefix, string(idsJSON)); err != nil {
			return nil, err
		}
	}

	var updates []contentSectionUpdate
	insert := items[:0]
	for i, item := range items {
		match := matches[i]
		switch {
		case !match.found:
			insert = append(insert, item)
		case !match.identical:
			updates = append(updates, contentSectionUpdate{docid: match.docid, body: item.Body})
		}
	}
	if len(updates) != 0 {
		if err := updateContentBodiesTx(tx, updates); err != nil {
			return nil, err
		}
		if err := s.noteContentBodyChangeTx(tx, repoPrefix); err != nil {
			return nil, err
		}
	}
	return insert, nil
}

func (s *Store) matchContentFileGroupTx(
	tx *sql.Tx,
	repoPrefix, pathsJSON string,
	items []graph.ContentFTSItem,
) ([]contentSectionMatch, []int64, error) {
	wanted := make(map[contentSectionKey]int, len(items))
	for i, item := range items {
		wanted[contentSectionKey{filePath: item.FilePath, nodeID: item.NodeID, ordinal: strconv.Itoa(item.Ordinal)}] = i
	}

	rows, err := tx.Query(`SELECT m.file_path, m.fts_rowid, f.node_id, CAST(f.ordinal AS TEXT), f.body
FROM content_fts_rowid AS m
LEFT JOIN content_fts AS f ON f.rowid=m.fts_rowid AND f.repo_prefix=m.repo_prefix AND f.file_path=m.file_path
WHERE m.view_gen=? AND m.repo_prefix=?
  AND m.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))
ORDER BY m.file_path, m.fts_rowid`, s.viewGen, repoPrefix, pathsJSON)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	matches := make([]contentSectionMatch, len(items))
	var stale []int64
	for rows.Next() {
		var path string
		var docid int64
		var nodeID, ordinal, body sql.NullString
		if err := rows.Scan(&path, &docid, &nodeID, &ordinal, &body); err != nil {
			return nil, nil, err
		}
		index, wantedSection := wanted[contentSectionKey{filePath: path, nodeID: nodeID.String, ordinal: ordinal.String}]
		if !wantedSection || !nodeID.Valid || !ordinal.Valid || !body.Valid {
			stale = append(stale, docid)
			continue
		}

		identical := body.String == items[index].Body
		match := matches[index]
		// Old append callers could leave duplicates. Prefer one exact
		// document and retire the other owned docids, even if they match too.
		if match.found {
			if match.identical || !identical {
				stale = append(stale, docid)
				continue
			}
			stale = append(stale, match.docid)
		}
		matches[index] = contentSectionMatch{docid: docid, found: true, identical: identical}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return matches, stale, nil
}

func updateContentBodiesTx(tx *sql.Tx, updates []contentSectionUpdate) error {
	for start := 0; start < len(updates); start += contentInsertChunkRows {
		chunk := updates[start:minInt(start+contentInsertChunkRows, len(updates))]
		var statement strings.Builder
		statement.WriteString(`WITH changed(docid,body) AS (VALUES `)
		args := make([]any, 0, len(chunk)*2)
		for _, update := range chunk {
			if len(args) > 0 {
				statement.WriteByte(',')
			}
			statement.WriteString(`(?,?)`)
			args = append(args, update.docid, update.body)
		}
		statement.WriteString(`)
UPDATE content_fts
SET body = (SELECT changed.body FROM changed WHERE changed.docid=content_fts.rowid)
WHERE rowid IN (SELECT docid FROM changed)`)
		if _, err := countContentFTSWrite(tx.Exec(statement.String(), args...)); err != nil {
			return err
		}
	}
	return nil
}
