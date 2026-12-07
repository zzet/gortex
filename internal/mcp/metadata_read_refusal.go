package mcp

import (
	"context"
	"encoding/json"
	"errors"

	mcplib "github.com/mark3labs/mcp-go/mcp"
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

// Classification is at the existing refusal boundary: no selection, replay,
// new allowance, physical guard or successful response changes here.
func (s *Server) metadataReadError(ctx context.Context, req mcplib.CallToolRequest, err error) *mcplib.CallToolResult {
	retainPredicateError(ctx, err)
	original := searchRefusalToolResult(err)
	if ctx.Err() != nil || !errors.Is(err, projectionSuperseded) {
		return original
	}
	if !s.metadataReadRetryScope(req) && !s.callerPeerRefusalRetryScope(ctx, req) {
		return original
	}
	result := metadataTransientResult(ErrCodeProjectionSuperseded, err.Error(), "")
	result.Meta = original.Meta
	return result
}

// A caller can retry from a new request only after a live physical commit
// replaced the one file this completed read selected, with identical bytes.
// This proof never changes the selection or grants internal replay authority.
func (s *Server) callerPeerRefusalRetryScope(ctx context.Context, req mcplib.CallToolRequest) bool {
	legacy, known := s.legacyToolName(&req)
	if !known || legacy != "get_callers" || requestReadsCommittedTree(ctx) {
		return false
	}
	freshness := takeRequestFreshness(&req)
	if freshness.err != nil || freshness.requireExact || freshness.requireFresh || freshness.hasDeadline || freshness.scope != "" {
		return false
	}
	state, _ := ctx.Value(freshSymbolAttemptKey{}).(*freshSymbolAttempt)
	if state == nil || state.replayUnsafe || state.withdrawn {
		return false
	}
	_, available, ok := fileReadRetryWindow(ctx, legacy)
	if !ok {
		return false
	}
	facts, _ := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if facts == nil {
		return false
	}
	facts.mu.RLock()
	var selected *projectionEntry
	if len(facts.entries) == 1 {
		for _, entry := range facts.entries {
			selected = entry
		}
	}
	facts.mu.RUnlock()
	if selected == nil || selected.tombstone || selected.layer == nil ||
		selected.sourceCommitSeq == 0 || selected.contentSHA256 == "" {
		return false
	}
	pendingFileProjections.mu.Lock()
	current := pendingFileProjections.snap.Load().entries[selected.key]
	replaced := committedVersionOwner(current) && current.commitSeq != 0 && current.sourceCommitSeq > selected.sourceCommitSeq &&
		current.key == selected.key && current.absPath == selected.absPath &&
		current.graphPath == selected.graphPath && current.repoPrefix == selected.repoPrefix &&
		current.rawHash == selected.rawHash && current.contentSHA256 == selected.contentSHA256
	pendingFileProjections.mu.Unlock()
	if !replaced {
		return false
	}
	// The ledger attests to the physical publisher; liveness rechecks the
	// same pointer and its disk stamp before and after the stat.
	return s.mutationCommits.publishedProjection(current) && liveProjectionForAcknowledgement(current) && available()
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
	if result == nil || !result.IsError {
		return false
	}
	text, ok := singleTextContent(result)
	if !ok {
		return false
	}
	var body StructuredError
	if json.Unmarshal([]byte(text), &body) != nil {
		return false
	}
	if body.ErrorCode != ErrCodeProjectionSuperseded && body.ErrorCode != ErrCodeFileViewPending {
		return false
	}
	scope, scoped := body.Data["retry_scope"].(string)
	unknown, deliveryKnown := body.Data["delivery_unknown"].(bool)
	return body.Retriable && scoped && scope == "read_only" && deliveryKnown && !unknown
}
