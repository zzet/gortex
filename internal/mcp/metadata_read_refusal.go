package mcp

import (
	"context"
	"encoding/json"
	"errors"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/daemon"
)

func (s *Server) metadataReadRetryScope(req mcplib.CallToolRequest) bool {
	name, known := s.legacyToolName(&req)
	return known && (name == "get_file_summary" || name == "get_editing_context") && auditedProjectionReadRetry(name, req)
}

func metadataTransientResult(code ErrorCode, message, reason string) *mcplib.CallToolResult {
	data := map[string]any{"retry_scope": "read_only", "delivery_unknown": false}
	if reason != "" {
		data["reason"] = reason
	}
	return NewStructuredErrorResult(StructuredError{ErrorCode: code, Message: message, Retriable: true, Data: data})
}

// projectionReadRetryScope reports whether req is a read whose superseded
// projection refusal is a typed retriable result. A refused read served
// nothing, so a new request may select the current owner of every file. Tools
// with any durable, external or session effect keep the generic error.
func (s *Server) projectionReadRetryScope(req mcplib.CallToolRequest) bool {
	name, known := s.legacyToolName(&req)
	return known && !daemon.IsEffectful(name)
}

// metadataReadError is the one classification point for a read that refused
// a superseded projection selection. Classification is by error identity at
// the refusal boundary, never by message text: no selection, replay, new
// allowance, physical guard or successful response changes here. Every
// read-only tool reports the same typed result, whichever pending-file
// transition superseded its selection.
func (s *Server) metadataReadError(ctx context.Context, req mcplib.CallToolRequest, err error) *mcplib.CallToolResult {
	retainPredicateError(ctx, err)
	original := searchRefusalToolResult(err)
	typed := s.typedProjectionReadRefusal(ctx, req, err)
	if typed == nil {
		return original
	}
	typed.Meta = original.Meta
	return typed
}

// typedProjectionReadRefusal returns the typed retriable refusal for a
// superseded projection on a read, or nil when the caller keeps its own
// error shape.
func (s *Server) typedProjectionReadRefusal(ctx context.Context, req mcplib.CallToolRequest, err error) *mcplib.CallToolResult {
	if ctx.Err() != nil || !errors.Is(err, projectionSuperseded) || !s.projectionReadRetryScope(req) {
		return nil
	}
	return metadataTransientResult(ErrCodeProjectionSuperseded, err.Error(), "")
}

// An ordinary audited caller read: not exact, not require_fresh, no explicit
// wait deadline or freshness scope, and not a committed-tree read.
func (s *Server) ordinaryCallerRead(ctx context.Context, req mcplib.CallToolRequest) bool {
	legacy, known := s.legacyToolName(&req)
	if !known || (legacy != "get_callers" && legacy != "get_call_chain") || requestReadsCommittedTree(ctx) {
		return false
	}
	freshness := takeRequestFreshness(&req)
	if freshness.err != nil || freshness.requireExact || freshness.requireFresh || freshness.hasDeadline || freshness.scope != "" {
		return false
	}
	allowance, _ := ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
	return allowance != nil && allowance.tool == legacy && !allowance.afterFreshness
}

// Only an actual request-local unavailable-file observation qualifies. Empty
// canonical results and scope-denial results keep their original error shape.
func (s *Server) pendingEmptyMetadataRead(ctx context.Context, req mcplib.CallToolRequest, file string) *mcplib.CallToolResult {
	name, known := s.legacyToolName(&req)
	if ctx.Err() != nil || !known || name != "get_editing_context" || !s.metadataReadRetryScope(req) {
		return nil
	}
	reason := ""
	if _, pending := requestDeferredProjectionFiles(ctx)[file]; pending {
		reason = "projection_deferred"
	}
	if reason == "" {
		for _, busy := range requestStoreBusyFiles(ctx) {
			if busy == file {
				reason = "store_busy"
				break
			}
		}
	}
	if reason == "" {
		return nil
	}
	return metadataTransientResult(ErrCodeFileViewPending, "file metadata is pending for this read", reason)
}

// A data-free typed refusal has no successful file/relations answer to label.
// Do not let error decoration wait on the same unavailable reader that caused
// it. Generic errors retain their existing decoration and wire behavior.
func metadataTransientRefusal(result *mcplib.CallToolResult) bool {
	return metadataTransientRefusalCode(result) != ""
}

// metadataTransientRefusalCode returns the code of such a refusal, or "".
func metadataTransientRefusalCode(result *mcplib.CallToolResult) ErrorCode {
	if result == nil || !result.IsError {
		return ""
	}
	text, ok := singleTextContent(result)
	if !ok {
		return ""
	}
	var body StructuredError
	if json.Unmarshal([]byte(text), &body) != nil {
		return ""
	}
	if body.ErrorCode != ErrCodeProjectionSuperseded && body.ErrorCode != ErrCodeFileViewPending {
		return ""
	}
	scope, scoped := body.Data["retry_scope"].(string)
	unknown, deliveryKnown := body.Data["delivery_unknown"].(bool)
	if !body.Retriable || !scoped || scope != "read_only" || !deliveryKnown || unknown {
		return ""
	}
	return body.ErrorCode
}
