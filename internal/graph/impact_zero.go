package graph

import "context"

// CaveatsForZeroImpactContext diagnoses an exact zero, not the completeness
// of the walk. The bool says whether every seed has a diagnosis. A caller
// must still warn about a zero result when any evidence was unavailable.
func CaveatsForZeroImpactContext(ctx context.Context, g Reader, ids []string) ([]ZeroImpactCaveat, bool) {
	if g == nil || ctx.Err() != nil || len(ids) > maxImpactDiagnosticRows {
		return nil, false
	}
	ids = uniqueNonEmpty(ids)
	nodes, err := GetNodesByIDsContext(ctx, g, ids)
	if err != nil || ctx.Err() != nil {
		return nil, false
	}

	// All seeds and both directions spend one physical allowance, including
	// rows masked by the selected view. Never retry a partial batch.
	remaining, complete := maxImpactDiagnosticRows, true
	read := func(keys []string, outgoing, meta bool) map[string][]*Edge {
		if !complete || len(keys) == 0 {
			return nil
		}
		if remaining <= 0 || ctx.Err() != nil {
			complete = false
			return nil
		}
		batch, err := ReadImpactEdges(ctx, g, keys, ImpactEdgeQuery{
			Outgoing: outgoing, WithMeta: meta, Limit: remaining, ScanLimit: remaining,
		})
		remaining -= batch.Scanned
		complete = err == nil && !batch.Truncated && ctx.Err() == nil
		return batch.Rows
	}
	known := make([]string, 0, len(nodes))
	for _, id := range ids {
		if nodes[id] != nil {
			known = append(known, id)
		}
	}
	in := read(known, false, true) // provenance distinguishes weak usages
	type probe struct {
		class ZeroEdgeClass
		file  string
		names []string
	}
	probes := make([]probe, len(ids))
	var extra, needOut []string
	for i, id := range ids {
		n := nodes[id]
		if n == nil {
			continue
		}
		p := &probes[i]
		p.class = incomingUsageClass(n, in[id])
		if p.class != ZeroEdgeLikelyUnused || !complete {
			continue
		}
		p.file, p.names = importConsumerFile(n), unresolvedUsageKeys(n)
		if p.file != "" {
			extra = append(extra, p.file)
		}
		extra = append(extra, p.names...)
		// Structural edges prove indexing, but an unstamped Rust function
		// can also carry a harness attribute on its outgoing side.
		if len(in[id]) == 0 || rustHarnessCandidate(n) {
			needOut = append(needOut, id)
		}
	}
	consumers := read(uniqueNonEmpty(extra), false, false)
	out := read(needOut, true, false)
	var caveats []ZeroImpactCaveat
	for i, id := range ids {
		if ctx.Err() != nil {
			return caveats, false
		}
		if nodes[id] == nil {
			caveats = append(caveats, ZeroImpactCaveat{ID: id, Class: ZeroEdgePossibleExtractionGap, Message: zeroEdgeNotFoundMessage})
			continue
		}
		p := probes[i]
		if p.class == ZeroEdgeNone {
			continue
		}
		if hasImportEdge(consumers[p.file]) {
			p.class = ZeroEdgeCoverageIncomplete
		}
		for _, name := range p.names {
			if len(consumers[name]) != 0 {
				p.class = ZeroEdgeCoverageIncomplete
				break
			}
		}
		if rustHarnessCandidate(nodes[id]) && HasRustHarnessAttribute(out[id]) {
			p.class = ZeroEdgeTestEntryPoint
		}
		if p.class == ZeroEdgeLikelyUnused {
			// Positive consumer evidence survives a partial scan. Absence of
			// evidence does not, even for an otherwise well-indexed seed.
			if !complete {
				continue
			}
			if len(in[id]) == 0 && len(out[id]) == 0 {
				p.class = ZeroEdgePossibleExtractionGap
			}
		}
		caveats = append(caveats, ZeroImpactCaveat{ID: id, Class: p.class, Message: zeroEdgeMessages[p.class]})
	}
	return caveats, complete && len(caveats) > 0 && len(caveats) == len(ids)
}
