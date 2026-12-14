package mcp

import (
	"context"
	"path/filepath"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/pathkey"
)

// Absence in a projection is not by itself evidence of removal. The same
// selected checked base must positively contain the requested, visible ID.
//
// The projection layer records only the file's current declarations, never
// the ones it dropped, so the base read below is the only evidence that the
// ID existed. It runs under the request's own deadline, not a shorter budget
// of its own: the answer must not depend on how busy the store is. A slow
// store slows this read as it slows the plain miss that would follow, whose
// suggestions read the store without a budget. Only a failed base read (an
// unsupported reader, an over-limit file, a store error or a cancelled
// request) leaves removal unproven, and the caller then answers its plain
// miss.
func (s *Server) removedByPendingProjection(ctx context.Context, req mcplib.CallToolRequest, id string) (bool, error) {
	file, _, ok := strings.Cut(id, "::")
	if !ok {
		return false, nil
	}
	abs, err := s.resolveGraphPath(ctx, file)
	if err != nil {
		return false, nil
	}
	facts, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if !ok {
		return false, nil
	}
	facts.mu.RLock()
	entry := facts.entries[pathkey.MutationKey(abs)]
	facts.mu.RUnlock()
	if entry == nil || entry.graphPath != file || !liveProjectionForAcknowledgement(entry) || entry.layer.NodeByID(id) != nil {
		return false, nil
	}
	if !entry.tombstone {
		owner, _ := s.indexerForRel(file)
		if owner == nil {
			return false, nil
		}
		root, rel, key, err := selectedProjectionReadPath(ctx, owner.RootPath(), owner.RepoPrefix(), abs)
		if err != nil || key != entry.key {
			return false, nil
		}
		files, err := source.NewFilesystemSource(root)
		if err != nil {
			return false, err
		}
		raw, _, err := files.ReadRegularFile(ctx, filepath.ToSlash(rel), 1<<20)
		files.Close()
		if err != nil {
			return false, err
		}
		if blake3.Sum256(raw) != entry.rawHash {
			return false, invalidateProjectedSource(entry)
		}
	}
	rows, err := graph.ContractFileNodesContext(ctx, s.requestSelectedBaseReader(ctx), entry.repoPrefix, []string{file})
	if err != nil {
		return false, nil
	}
	scope, refused := s.resolveScope(ctx, req, toolIntentForName(req.Params.Name))
	if refused != nil {
		return false, nil
	}
	for _, node := range rows[file] {
		if node != nil && node.ID == id && node.FilePath == file && s.nodeInSessionScope(ctx, node) && s.contractScopeAllowsNode(ctx, scope, node) && liveProjectionForAcknowledgement(entry) {
			return true, nil
		}
	}
	return false, nil
}

// removedProjectedSymbolReason names why a known declaration is absent from
// the current parsed projection.
const removedProjectedSymbolReason = "removed by pending edit"

// removedProjectedSymbolTools are the tools that find what a removed
// declaration's file holds now.
var removedProjectedSymbolTools = []string{"get_file_summary", "search_symbols"}

// removedProjectedSymbolGuidance is get_symbol's answer for a declaration a
// pending edit removed: success-shaped guidance, like its plain miss.
func removedProjectedSymbolGuidance(id string) *mcplib.CallToolResult {
	return newRecoverableResult(RecoverableGuidance{
		Condition:      ErrCodeSymbolNotFound,
		Message:        "symbol not found: " + removedProjectedSymbolReason,
		SuggestedTools: removedProjectedSymbolTools,
		Data:           map[string]any{"id": id, "reason": removedProjectedSymbolReason},
	})
}

// removedProjectedSymbolData builds the structured error data payload shared
// by single-symbol and batch_symbols removal misses.
func (s *Server) removedProjectedSymbolData(ctx context.Context, id string) map[string]any {
	data := map[string]any{
		"id":              id,
		"reason":          removedProjectedSymbolReason,
		"suggested_tools": removedProjectedSymbolTools,
	}
	if candidates := s.suggestedSymbolIDs(ctx, id); len(candidates) != 0 {
		data["did_you_mean"] = candidates
	}
	return data
}

// removedProjectedSymbolRow is batch_symbols' per-row error for a declaration
// a pending edit removed, matching removedProjectedSymbolError's fields.
func (s *Server) removedProjectedSymbolRow(ctx context.Context, id string) map[string]any {
	return map[string]any{
		"id":         id,
		"error_code": ErrCodeSymbolNotFound,
		"error":      "symbol not found: " + id,
		"data":       s.removedProjectedSymbolData(ctx, id),
	}
}

// removedProjectedSymbolError is get_symbol_source's answer for the same
// absence. A source read reports a miss as an error, so this one is typed:
// the ordinary not-found headline for the id, and the removal in data. data
// also carries the recovery hints the plain miss gives: the tools to look
// with and, when there are any, the "did you mean" candidates, which include
// the new name after a rename.
func (s *Server) removedProjectedSymbolError(ctx context.Context, id string) *mcplib.CallToolResult {
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeSymbolNotFound,
		Message:   "symbol not found: " + id,
		Data:      s.removedProjectedSymbolData(ctx, id),
	})
}
