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
