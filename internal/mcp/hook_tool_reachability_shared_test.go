package mcp

import "regexp"

// hookToolCallSite matches the two shapes a hook uses to name a tool: the
// shared dispatcher — callServerTool(port, "name", args) — and the raw
// tools/call frame's "name" member.
var hookToolCallSite = regexp.MustCompile(
	`callServerTool[A-Za-z]*\([^,]+,\s*"([a-z][a-z0-9_]*)"|"name":\s*"([a-z][a-z0-9_]*)"`,
)
