package graph

import "context"

// SQLFunctionPlaceholder keeps SQL call sites separate from ordinary host
// language calls. A qualified reference must never fall back to a bare name.
func SQLFunctionPlaceholder(schema, name string) string {
	if schema != "" {
		name = schema + "." + name
	}
	return UnresolvedMarker + "sqlfn::" + name
}

// SQLFunctionPlaceholders returns the exact reverse keys for a qualified
// declaration, including the repository-prefixed form used by multi-repo COPY.
func SQLFunctionPlaceholders(n *Node) []string {
	if n == nil || n.Kind != KindFunction || n.Language != "sql" || n.Meta["sql_type"] == "procedure" {
		return nil
	}
	schema, _ := n.Meta["schema"].(string)
	if schema == "" {
		return nil
	}
	key := SQLFunctionPlaceholder(schema, n.Name)
	if n.RepoPrefix != "" {
		return []string{key, n.RepoPrefix + "::" + key}
	}
	return []string{key}
}

// A call parked on a qualified SQL name (e.g. overloaded functions) is
// evidence of a possible caller, not an incoming call to every declaration.
func sqlCallerBoundaries(ctx context.Context, g Reader, ids []string, seeds map[string]*Node, out []EpistemicBoundary, remaining int) ([]EpistemicBoundary, bool) {
	var keys []string
	for _, id := range ids {
		keys = append(keys, SQLFunctionPlaceholders(seeds[id])...)
	}
	if len(keys) == 0 {
		return out, false
	}
	if len(out) >= maxBoundaries {
		return out, true
	}
	batch, err := ReadImpactEdges(ctx, g, keys, ImpactEdgeQuery{
		Accept: func(kind EdgeKind) bool { return kind == EdgeCalls },
		Limit:  maxBoundaries - len(out), ScanLimit: remaining,
	})
	for _, id := range ids {
		for _, key := range SQLFunctionPlaceholders(seeds[id]) {
			if len(batch.Rows[key]) == 0 {
				continue
			}
			if len(out) == maxBoundaries {
				return sortBoundaries(out), true
			}
			out = append(out, EpistemicBoundary{
				SeedID: id, SeedName: seeds[id].Name, Target: UnresolvedName(key),
				EdgeKind: string(EdgeCalls), Direction: "callers", Reason: BoundaryDynamicDispatch,
			})
			break
		}
	}
	return sortBoundaries(out), batch.Truncated || err != nil
}
