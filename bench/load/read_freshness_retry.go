package main

const readFreshnessRetryLimit = 2

func readFreshnessCode(code string) bool {
	return code == "projection_superseded" || code == "file_view_pending"
}

// readFreshnessRequest names the workload reads whose typed read-only refusal
// permits a fresh RPC. Callers and symbol search bind every pending file of
// the checkout, so a peer's edit can supersede their selection exactly as it
// can a summary's. Other workload reads never bind a pending projection.
func readFreshnessRequest(r request, args map[string]any, role string) bool {
	if role != "workload" || args["operation"] != r.Operation {
		return false
	}
	switch r.name() {
	case "read.summary", "relations.callers", "search.symbols":
		return true
	case "read.editing_context", "read.source":
	default:
		return false
	}
	values := []map[string]any{args}
	if value, present := args["options"]; present {
		options, valid := value.(map[string]any)
		if !valid {
			return false
		}
		values = append(values, options)
	}
	for _, options := range values {
		if value, present := options["compress_bodies"]; present {
			compressed, valid := value.(bool)
			if !valid || compressed {
				return false
			}
		}
	}
	return true
}

// readFreshnessCodeFor narrows the shared codes per read. Source retries a
// deferred miss or a superseded selection; callers and symbol search can only
// refuse a superseded selection.
func readFreshnessCodeFor(tool, code string, reason any) bool {
	switch tool {
	case "read.source":
		return code == "projection_superseded" || code == "file_view_pending" && reason == "projection_deferred"
	case "relations.callers", "search.symbols":
		return code == "projection_superseded"
	default:
		return readFreshnessCode(code)
	}
}

func (e *rpcError) retryReadFreshness(r request, args map[string]any, role string) bool {
	if e == nil || e.Code != -32000 || !readFreshnessRequest(r, args, role) {
		return false
	}
	code, _ := e.Data["error_code"].(string)
	if !readFreshnessCodeFor(r.name(), code, e.Data["reason"]) {
		return false
	}
	retriable, _ := e.Data["retriable"].(bool)
	unknown, known := e.Data["delivery_unknown"].(bool)
	return retriable && known && !unknown && e.Data["retry_scope"] == "read_only"
}
