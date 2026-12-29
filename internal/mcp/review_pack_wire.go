package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	wire "github.com/gortexhq/gcx-go"
	"github.com/zzet/gortex/internal/review"
)

func reviewPackWithTiers(req mcp.CallToolRequest) bool {
	return req.Params.Name == "review_pack" && requestBoolDefault(req, "include_pack", false)
}

// Emit only the pack the review already built. The summary records the sizes
// before transport, even when there isn't room for a single tier header.
func appendReviewPackGCX(buf *bytes.Buffer, pack *review.ReviewPack, budget int) ([]byte, error) {
	for _, tier := range []struct {
		name, field string
		entries     []review.PackEntry
	}{
		{"changed", "diff", pack.Changed},
		{"callers", "source", pack.Callers},
		{"outline", "signature", pack.Outline},
	} {
		if budget > 0 && buf.Len() > budget {
			break
		}
		// A numeric first field keeps paths and IDs starting with # or GCX1
		// out of the wire grammar. Preserve CRs as in review.patch.
		enc := newGCX(buf, "review_pack.pack_"+tier.name, []string{"line", "id", "file", "tier", "json_quoted", tier.field})
		for _, entry := range tier.entries {
			text := entry.Diff
			switch entry.Tier {
			case review.TierCaller:
				text = entry.Source
			case review.TierOutline:
				text = entry.Signature
			}
			quote := strings.Contains(text, "\r") || strings.Contains(entry.ID, "\r") || strings.Contains(entry.File, "\r")
			if err := enc.WriteRow(entry.Line, patchGCXText(entry.ID, quote), patchGCXText(entry.File, quote),
				entry.Tier, quote, patchGCXText(text, quote)); err != nil {
				return nil, err
			}
			if budget > 0 && buf.Len() > budget {
				break
			}
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
	}
	data := buf.Bytes()
	if budget > 0 && len(data) > budget {
		data = trimReviewPackGCX(data, budget)
		if len(data) > budget {
			return nil, fmt.Errorf("review verdict and checks require at least %d bytes; increase max_bytes or max_tokens", len(data))
		}
	}
	return data, nil
}

// A pack is in priority order. Cut only a suffix, never a partial row or
// a check. Also used if late freshness metadata pushes it over the limit.
// Return the intact mandatory prefix if the caller needs to refuse the cap.
func trimReviewPackGCX(data []byte, budget int) []byte {
	header, rows, _ := bytes.Cut(data, []byte(wire.RowSep))
	marked := setGCXHeaderToken(string(header), "truncated_by_budget", "true")
	mandatory := true
	keep := 0
	for line := range bytes.SplitAfterSeq(rows, []byte(wire.RowSep)) {
		if bytes.HasPrefix(line, []byte(wire.Tag+" ")) && !bytes.HasPrefix(line, []byte(wire.Tag+" tool=review_pack.checks ")) {
			mandatory = false
		}
		if !mandatory && len(marked)+len(wire.RowSep)+keep+len(line) > budget {
			break
		}
		keep += len(line)
	}
	// rows aliases data. Reuse its buffer only if the new header cannot
	// overwrite the first row before it is moved.
	if len(marked) > len(header) {
		data = make([]byte, 0, len(marked)+len(wire.RowSep)+keep)
	}
	out := append(data[:0], marked...)
	out = append(out, wire.RowSep...)
	return append(out, rows[:keep]...)
}

// The response is already field-filtered. Encode once, sizing the exact body
// before any top-level budgeter can discard findings ahead of nested source.
func reviewPackJSON(ctx context.Context, req mcp.CallToolRequest, payload any, budget int) (*mcp.CallToolResult, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if len(data) <= budget {
		return mcp.NewToolResultStructured(payload, string(data)), nil
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	return fitReviewPackJSON(ctx, req, nil, fields, budget), nil
}

// Only called on oversized JSON. The generic budgeter sees top-level lists
// but not pack rows, so it would discard findings before trimming source.
// Keep pack.truncated as produced by review; transport has its own flag.
func fitReviewPackJSON(ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult, fields map[string]any, budget int) *mcp.CallToolResult {
	respond := func(data []byte, payload any) *mcp.CallToolResult {
		out := rebuildTextResult(res, string(data))
		out.StructuredContent = payload
		return out
	}
	fields[budgetTruncatedKey] = true
	decorateTokenBudgetJSONWithContext(ctx, fields, req)
	// A non-object pack has no addressable tiers. Nil map lookups skip the
	// loop body and leave the ordinary top-level budgeter in charge.
	pack, _ := fields["pack"].(map[string]any)
	for _, key := range []string{"outline", "callers", "changed"} {
		rows, _ := pack[key].([]any)
		if len(rows) == 0 {
			continue
		}
		pack[key] = rows[:0]
		base, err := json.Marshal(fields)
		if err != nil {
			return mcp.NewToolResultError(err.Error())
		}
		room := budget - len(base)
		if room < 0 {
			continue
		}
		// The empty array already includes both brackets. Only commas and
		// whole encoded entries cost additional bytes.
		kept := 0
		for _, row := range rows {
			entry, err := json.Marshal(row)
			if err != nil {
				return mcp.NewToolResultError(err.Error())
			}
			if len(entry) > room {
				break
			}
			kept++
			room -= len(entry) + 1
		}
		if kept == 0 {
			return respond(base, fields)
		}
		pack[key] = rows[:kept]
		encoded, err := json.Marshal(fields)
		if err != nil {
			return mcp.NewToolResultError(err.Error())
		}
		return respond(encoded, fields)
	}
	fitted, _ := applyBudget(fields, budget)
	encoded, err := json.Marshal(fitted)
	if err != nil {
		return mcp.NewToolResultError(err.Error())
	}
	if len(encoded) > budget {
		// Even the scalar skeleton exceeded the cap. Preserve the verdict,
		// checks and pack status rather than silently dropping any of them.
		essential := map[string]any{budgetTruncatedKey: true}
		for _, key := range []string{"verdict", "checks", "pack", "total", "freshness", "_max_tokens", "_truncated_by_tokens"} {
			if value, ok := fields[key]; ok {
				essential[key] = value
			}
		}
		fitted = essential
		encoded, err = json.Marshal(fitted)
		if err != nil {
			return mcp.NewToolResultError(err.Error())
		}
		if len(encoded) > budget {
			return responseBudgetError(len(encoded), budget)
		}
	}
	return respond(encoded, fitted)
}
