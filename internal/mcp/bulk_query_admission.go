package mcp

import "github.com/mark3labs/mcp-go/mcp"

// BulkQueryBlocked lowers facade calls before checking physical-store admission.
func (s *Server) BulkQueryBlocked(name string, args map[string]any) bool {
	if !s.BulkQueryIndexesUnavailable() {
		return false
	}
	switch s.LegacyToolForCall(name, args) {
	case "search_symbols", "find_usages":
		return true
	}
	return false
}

func (s *Server) bulkQueryError(req mcp.CallToolRequest) *mcp.CallToolResult {
	if !s.BulkQueryBlocked(req.Params.Name, req.GetArguments()) {
		return nil
	}
	return bulkQueryLoadingError()
}

func bulkQueryLoadingError() *mcp.CallToolResult {
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeRepoLoading, Retriable: true,
		Message: "Query indexes are being built or repaired; retry in this session without reconnecting or changing tracking.",
		Data:    map[string]any{"phase": "bulk_load", "retryable": true},
	})
}

// BulkQueryIndexesUnavailable is a lock-free admission hint from stores that
// temporarily remove query indexes. Backends without bulk loading stay available.
func (s *Server) BulkQueryIndexesUnavailable() bool {
	provider, ok := s.graph.(interface{ BulkQueryIndexesUnavailable() bool })
	return ok && provider.BulkQueryIndexesUnavailable()
}

// Keep query admission separate from the daemon's warmup snapshot: a repair
// may finish or fall back after enrichment, or a successful seal may precede it.
func (s *Server) attachBulkQueryReadiness() {
	provider, ok := s.graph.(interface{ SetBulkQueryReadyCallback(func()) })
	if !ok {
		return
	}
	provider.SetBulkQueryReadyCallback(func() {
		if s.BulkQueryIndexesUnavailable() {
			return
		}
		payload := s.readinessBroadcaster.snapshot()
		if payload == nil {
			payload = map[string]any{}
		}
		delete(payload, "initial_replay")
		payload["event"] = "bulk_query_reopened"
		s.readinessBroadcaster.announce(payload)
	})
}
