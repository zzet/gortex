package mcp

// argReadExemptKey reports whether every closed tool accepts key without
// declaring it: the guard's own exempt sets, and nothing else.
func argReadExemptKey(key string) bool {
	if _, ok := toolArgShapingKeys[key]; ok {
		return true
	}
	_, ok := requestFreshnessArgKeys[key]
	return ok
}
