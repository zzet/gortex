package store_sqlite

import (
	"context"
	"database/sql"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.ReceiverMutationReader = (*Store)(nil)

const receiverMutationOutEdgeCols = `(SELECT text FROM symbol_ids WHERE key = from_key), (SELECT text FROM symbol_ids WHERE key = to_key), kind, (SELECT text FROM edge_paths WHERE key = file_key), line, meta`

// GetReceiverMutationNodesByIDs returns compact node rows carrying only the
// fields read by receiver-mutation walks (ID, Name, Kind, FilePath, and
// Meta["receiver"] when non-empty), avoiding full Meta/Shape decoding.
func (s *Store) GetReceiverMutationNodesByIDs(ids []string) map[string]*graph.Node {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil
	}
	out := make(map[string]*graph.Node, len(uniq))
	for i := 0; i < len(uniq); i += lookupChunkSize {
		chunk := uniq[i:minInt(i+lookupChunkSize, len(uniq))]
		q := `SELECT id, name, kind, file_path, meta FROM ` + nodesByIDSource +
			` WHERE id IN (` + inPlaceholders(len(chunk)) + `) AND view_gen = ?`
		rows, err := s.db.Query(q, append(toAnyArgs(chunk), s.viewGen)...)
		if err != nil {
			panicOnFatal(err)
			return out
		}
		for rows.Next() {
			var id, name, kind, filePath string
			var rawMeta sql.RawBytes
			if err := rows.Scan(&id, &name, &kind, &filePath, &rawMeta); err != nil {
				_ = rows.Close()
				panicOnFatal(err)
				return out
			}
			receiver, _, _, err := decodeReceiverMutationMeta(rawMeta)
			if err != nil {
				continue
			}
			n := &graph.Node{ID: id, Name: name, Kind: graph.NodeKind(kind), FilePath: filePath}
			if receiver != "" {
				n.Meta = map[string]any{"receiver": receiver}
			}
			out[id] = n
		}
		err = rows.Err()
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		panicOnFatal(err)
	}
	return out
}

// GetReceiverMutationOutEdgesByNodeIDs returns only valid EdgeWrites (without
// retaining Meta) and receiver EdgeCalls (recv_field or recv_self) per
// requested source ID. Metadata-less EdgeCalls are excluded in SQL; non-receiver
// calls are discarded before allocating graph.Edge / Meta maps.
func (s *Store) GetReceiverMutationOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil
	}
	out := make(map[string][]*graph.Edge, len(uniq))
	const kindFilter = ` AND kind IN (?, ?) AND (kind = ? OR length(meta) > 0)`
	extraArgs := []any{s.viewGen, string(graph.EdgeCalls), string(graph.EdgeWrites), string(graph.EdgeWrites)}
	fastCols := useKnownTexts(receiverMutationOutEdgeCols, []string{edgesOfSourceByKind.column, "wanted.text"})
	for i := 0; i < len(uniq); i += lookupChunkSize {
		chunk := uniq[i:minInt(i+lookupChunkSize, len(uniq))]
		args := append(toAnyArgs(chunk), extraArgs...)
		q := edgesOfSQL(fastCols, edgesOfSourceByKind, len(chunk)) + kindFilter
		rows, err := s.db.QueryContext(context.Background(), q, args...)
		if isNoSuchIndexErr(err) {
			fallback := `SELECT ` + receiverMutationOutEdgeCols + ` FROM edges WHERE ` +
				edgesOfSourceByKind.column + ` IN ` + symbolKeysSQL(len(chunk)) + ` AND view_gen = ?` + kindFilter
			rows, err = s.db.QueryContext(context.Background(), fallback, args...)
		}
		if err != nil {
			panicOnFatal(err)
			return out
		}
		for rows.Next() {
			var from, to, filePath sql.NullString
			var rawKind string
			var line int
			var rawMeta sql.RawBytes
			if err := rows.Scan(&from, &to, &rawKind, &filePath, &line, &rawMeta); err != nil {
				_ = rows.Close()
				panicOnFatal(err)
				return out
			}
			kind := graph.EdgeKind(rawKind)
			var meta map[string]any
			if kind == graph.EdgeCalls {
				_, recvField, recvSelf, metaErr := decodeReceiverMutationMeta(rawMeta)
				if metaErr != nil || (recvField == "" && !recvSelf) {
					continue
				}
				meta = make(map[string]any, 1)
				if recvField != "" {
					meta["recv_field"] = recvField
				}
				if recvSelf {
					meta["recv_self"] = true
				}
			} else if kind == graph.EdgeWrites {
				if validateReceiverMutationMeta(rawMeta) != nil {
					continue
				}
			} else {
				continue
			}
			if !from.Valid || !to.Valid || !filePath.Valid {
				s.noteLostEdgeText(&graph.Edge{
					From: from.String, To: to.String, Kind: kind,
					FilePath: filePath.String, Line: line,
				})
				continue
			}
			out[from.String] = append(out[from.String], &graph.Edge{
				From: from.String, To: to.String, Kind: kind,
				FilePath: filePath.String, Line: line, Meta: meta,
			})
		}
		err = rows.Err()
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		panicOnFatal(err)
	}
	return out
}
