package indexer

import "github.com/zzet/gortex/internal/graph"

// EdgeEndpoints serves the endpoint-only projections through the composed
// view the base wraps, when every reader in it can (see graph.EdgeEndpointsOf).
// The live incremental path builds over a commitLayerBase, so without this the
// closure's name accounting, the declared-context seed and the edge-source
// masks would always fall back to full-row reads there.
func (b commitLayerBase) EdgeEndpoints() (graph.EdgeEndpointReader, bool) {
	return graph.EdgeEndpointsOf(b.Reader)
}

var _ graph.EdgeEndpointProvider = commitLayerBase{}

// RecordedEdges serves full edge rows by recording file through the composed
// view the base wraps, when every reader in it can (graph.RecordedEdgesOf).
func (b commitLayerBase) RecordedEdges() (graph.RecordedEdgeReader, bool) {
	return graph.RecordedEdgesOf(b.Reader)
}

var _ graph.RecordedEdgeProvider = commitLayerBase{}

// ExternalTargetTexts reads the shared symbol dictionary for a persisted
// ancestry. The caller reads matching edges through the composed Reader, so
// stale texts and texts from other generations cannot become dependents.
func (b commitLayerBase) ExternalTargetTexts() []string {
	if len(b.facts.handles) > 0 {
		return b.facts.handles[0].ExternalTargetTexts()
	}
	return graph.ExternalImportTargets(b.Reader)
}

var _ graph.ExternalTargetReader = commitLayerBase{}
