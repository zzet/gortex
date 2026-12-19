package indexer

import "github.com/zzet/gortex/internal/graph"

// builderCallTargets maps each target from's calls reach to the call's origin.
func builderCallTargets(reader graph.Reader, from string) map[string]string {
	out := map[string]string{}
	for _, e := range reader.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls {
			out[e.To] = e.Origin
		}
	}
	return out
}
