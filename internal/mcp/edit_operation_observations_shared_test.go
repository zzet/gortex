package mcp

import "github.com/mark3labs/mcp-go/mcp"

func editOperationRequest(name, operation string) mcp.CallToolRequest {
	var req mcp.CallToolRequest
	req.Params.Name = name
	if operation != "" {
		req.Params.Arguments = map[string]any{"operation": operation}
	}
	return req
}

// A bare batch_edit is a status lookup, not a call to the mutation handler.
func batchEditOperationRequest() mcp.CallToolRequest {
	req := editOperationRequest("batch_edit", "")
	req.Params.Arguments = map[string]any{"edits": worktreeBatchChanges("New")}
	return req
}
