package mcp

import "github.com/mark3labs/mcp-go/mcp"

func freshReq(args map[string]any) mcp.CallToolRequest {
	var req mcp.CallToolRequest
	req.Params.Arguments = args
	return req
}
