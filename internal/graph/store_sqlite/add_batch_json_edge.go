package store_sqlite

import (
	"encoding/json"
	"encoding/json/jsontext"
	"math"

	"github.com/zzet/gortex/internal/graph"
)

// appendJSONBEdgeRow emits the scalar row consumed by jsonbEdgeIngestSQL
// without boxing each column in []any. Like the placeholder writer, it
// extracts promoted fields and encodes the remaining metadata separately.
func appendJSONBEdgeRow(buffers *jsonbIngestBuffers, viewGen int64, edge *graph.Edge, key edgeIdentityKeys, rows int) (bool, error) {
	promoted, blobMeta := extractPromotedEdgeMeta(edge.Meta)
	meta, err := encodeMeta(blobMeta)
	if err != nil {
		return false, err
	}
	if math.IsNaN(edge.Confidence) || math.IsInf(edge.Confidence, 0) {
		// jsontext.Float encodes non-finite numbers as strings. Preserve
		// the old row encoder's rejection instead.
		_, err := json.Marshal(edge.Confidence)
		return false, err
	}

	offset, length := jsontext.Null, jsontext.Null
	if meta != nil {
		offset = jsontext.Int(int64(buffers.blobs.Len()))
		length = jsontext.Int(int64(len(meta)))
	}
	crossRepo := jsontext.Int(0)
	if edge.CrossRepo {
		crossRepo = jsontext.Int(1)
	}
	terminal := jsontext.Null
	if promoted.resolveTerminal.Valid {
		terminal = jsontext.Bool(promoted.resolveTerminal.Bool)
	}
	reason, semantic := jsontext.Null, jsontext.Null
	if promoted.resolveTerminalReason.Valid {
		reason = jsontext.String(promoted.resolveTerminalReason.String)
	}
	if promoted.semanticSource.Valid {
		semantic = jsontext.String(promoted.semanticSource.String)
	}

	rowStart := buffers.payload.Len()
	if rows > 0 {
		buffers.payload.WriteByte(',')
	}
	if buffers.edgeEncoder == nil {
		buffers.edgeEncoder = new(jsontext.Encoder)
	}
	encoder := buffers.edgeEncoder
	encoder.Reset(&buffers.payload, json.DefaultOptionsV1())
	for _, token := range [...]jsontext.Token{
		jsontext.BeginArray, jsontext.Int(viewGen),
		jsontext.Int(key.from), jsontext.Int(key.to), jsontext.String(string(key.kind)),
		jsontext.Int(key.file), jsontext.Int(int64(key.line)), jsontext.Float(edge.Confidence),
		jsontext.String(edge.ConfidenceLabel), jsontext.String(edge.Origin), jsontext.String(edge.Tier),
		crossRepo, offset, length, terminal, reason, semantic, jsontext.Int(unresolvedFlag(edge.To)), jsontext.EndArray,
	} {
		if err := encoder.WriteToken(token); err != nil {
			buffers.payload.Truncate(rowStart)
			return false, err
		}
	}
	return finishJSONBIngestRow(buffers, rowStart, rows, meta)
}
