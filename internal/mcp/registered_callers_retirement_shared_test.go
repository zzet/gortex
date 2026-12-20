package mcp

func callerRetryRequest(legacy, surface string, fresh bool) (string, map[string]any) {
	target := "main.go::Target"
	facadeTool, facadeOp := "relations", "callers"
	if legacy == "get_call_chain" {
		target = "main.go::Caller"
		facadeTool, facadeOp = "trace", "call_chain"
	}
	if surface == "facade" {
		args := map[string]any{
			"operation": facadeOp,
			"target":    map[string]any{"symbol": target},
			"output":    map[string]any{"format": "json", "max_bytes": 0},
		}
		if fresh {
			args["require_fresh"] = true
			args["freshness_scope"] = "relations"
		}
		return facadeTool, args
	}
	args := map[string]any{"id": target, "format": "json", "max_bytes": 0}
	if fresh {
		args["require_fresh"] = true
		args["freshness_scope"] = "relations"
	}
	return legacy, args
}
