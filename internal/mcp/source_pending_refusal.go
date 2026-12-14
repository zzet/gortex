package mcp

import (
	"context"
	"path"
	"path/filepath"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
)

// pendingSourceMiss classifies only an unresolved lookup after the checked
// removal path. A request-local deferral cannot certify absence; it also does
// not prove that the requested symbol exists. This boundary authorizes no
// internal replay, source extraction, new allowance or successful response.
func (s *Server) isPendingSourceMiss(ctx context.Context, req mcplib.CallToolRequest, id string) bool {
	name, known := s.legacyToolName(&req)
	if ctx.Err() != nil || !known || (name != "get_symbol_source" && name != "batch_symbols") {
		return false
	}
	args := req.GetArguments()
	values := []map[string]any{args}
	if raw, present := args["options"]; present {
		options, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		values = append(values, options)
	}
	for _, options := range values {
		if raw, present := options["compress_bodies"]; present {
			value, ok := raw.(bool)
			if !ok || value {
				return false
			}
		}
	}
	file, symbol, qualified := strings.Cut(id, "::")
	if !qualified || symbol == "" || file == "" || filepath.IsAbs(file) || file != path.Clean(file) {
		return false
	}
	reason := requestDeferredProjectionFiles(ctx)[file]
	if reason != "external_write" && reason != "storm" {
		return false
	}
	// A selected complete layer can answer absence. Historical deferral alone
	// must not replace its checked removal/not-found result with a transient.
	for _, layer := range requestProjectionLayers(ctx) {
		if layer.HasFile(file) {
			return false
		}
	}
	if editor := OverlayViewFromContext(ctx); editor != nil && editor.LayerReader() != nil && editor.LayerReader().HasFile(file) {
		return false
	}
	owner, _ := s.indexerForRel(file)
	if owner == nil {
		return false
	}
	_, normalized, err := s.resolveFilePath(ctx, file)
	if err != nil || graphPathKey(normalized) != file {
		return false
	}
	attribution := &graph.Node{FilePath: file, RepoPrefix: owner.RepoPrefix(), WorkspaceID: owner.WorkspaceID(), ProjectID: owner.ProjectID()}
	if !s.nodeInSessionScope(ctx, attribution) || ctx.Err() != nil {
		return false
	}
	return true
}

func (s *Server) pendingSourceMiss(ctx context.Context, req mcplib.CallToolRequest, id string) *mcplib.CallToolResult {
	if !s.isPendingSourceMiss(ctx, req, id) {
		return nil
	}
	return metadataTransientResult(ErrCodeFileViewPending, "source file view is pending for this read", "projection_deferred")
}
