package indexer

import (
	"maps"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// carryIntoParam reports whether a parameter's incoming caller-owned dataflow
// (an argument another file passes into it) survives its file's structural
// reparse: its owning definition survives with an unchanged contract, so the
// dataflow pass re-derives the parameter under the same identity (parameters
// are not extracted; they are derived from the owner's signature) and the row
// the eviction deletes is the one a whole index of the edited tree holds.
//
// It is used by the restub step (restubIncomingRefsFromView). It lives here
// rather than beside it so a concurrent edit of that file cannot drop it.
func carryIntoParam(frontier restubFrontier, stage *incrementalBatchStage, param *graph.Node) bool {
	if frontier.conservative || param == nil {
		return false
	}
	ownerID, _, found := strings.Cut(param.ID, "#param:")
	if !found {
		return false
	}
	for _, node := range stage.priorNodes {
		if node != nil && node.ID == ownerID {
			return !frontier.requiresRestub(node)
		}
	}
	return false
}

// argOfIntoSurvivingOwner is the arg_of edge another file records into a
// parameter whose owning definition survives its file's reparse under the
// same identity but with a changed contract (a renamed, retyped or reordered
// parameter): carryIntoParam refuses it, and the eviction would delete it.
// No pass of the save re-derives it either — the caller is not reparsed —
// while a whole index of the edited tree binds the caller's argument to the
// owner's new parameter at the same position.
//
// It returns a copy of the edge pointed back at the owner, keeping its
// position Meta: the form the resolver leaves an arg_of edge in before
// dataflow materialization maps (callee, position) to a parameter. The
// affected-by pass re-materializes the caller's dataflow (the changed
// contract puts the caller in its frontier), which rewrites it to the new
// parameter, or leaves it on the owner where a whole index would too (no
// parameter at that position). nil when the edge is not an arg_of edge, the
// owner does not survive, or the stage is conservative.
func argOfIntoSurvivingOwner(frontier restubFrontier, param *graph.Node, edge *graph.Edge) *graph.Edge {
	if frontier.conservative || param == nil || edge == nil || edge.Kind != graph.EdgeArgOf {
		return nil
	}
	ownerID, _, found := strings.Cut(param.ID, "#param:")
	if !found || ownerID == "" {
		return nil
	}
	if _, survives := frontier.survivingIDs[ownerID]; !survives {
		return nil
	}
	positions := graph.ArgPositions(edge)
	if len(positions) == 0 {
		return nil
	}
	moved := *edge
	moved.To = ownerID
	moved.Meta = maps.Clone(edge.Meta)
	if len(positions) > 1 {
		// The links to the other parameters go back to the same edge, which
		// stands for all of them.
		moved.Meta[graph.MetaArgPosition] = positions[0]
	}
	return &moved
}

// argOfToOpenCall returns the arg_of edge that another file records into a Go function, or
// a parameter of it, back at the function's name, if the save decides the call again and it
// can go elsewhere: the function is gone, or its file has another build constraint now and
// the call can mean another version of it. nil for any other edge.
func argOfToOpenCall(frontier restubFrontier, target *graph.Node, edge *graph.Edge) *graph.Edge {
	if frontier.conservative || target == nil || edge == nil || edge.Kind != graph.EdgeArgOf || !strings.HasSuffix(target.FilePath, ".go") {
		return nil
	}
	owner, _, _ := strings.Cut(target.ID, "#param:")
	if _, survives := frontier.survivingIDs[owner]; survives && !frontier.rebuilt {
		return nil
	}
	return argOfToName(target, edge)
}

// argOfToName returns a copy of an arg_of edge into a Go function or a parameter of it
// that ends at the function's name, in the form a parse of the call gives it. nil for a
// method: its receiver tells which one is meant.
func argOfToName(target *graph.Node, edge *graph.Edge) *graph.Edge {
	owner, _, _ := strings.Cut(target.ID, "#param:")
	_, name, _ := strings.Cut(owner, "::")
	if name == "" || strings.Contains(name, ".") {
		return nil
	}
	moved := *edge
	moved.Meta = maps.Clone(edge.Meta)
	moved.CrossRepo = false
	moved.To = graph.UnresolvedMarker + name
	for _, key := range reuseCarriedMetaKeys {
		if spec, _ := edge.Meta[key].(string); strings.HasSuffix(spec, "::"+name) {
			moved.To = graph.UnresolvedMarker + "extern::" + spec
		}
	}
	if positions := graph.ArgPositions(edge); len(positions) > 1 {
		// As in argOfIntoSurvivingOwner: one edge stands for all of them.
		moved.Meta[graph.MetaArgPosition] = positions[0]
	}
	return &moved
}

// dataflowOffLostTargets corrects the re-stated dataflow edges whose target the
// batch replaces too: a field and a function of one saved file, joined by an
// argument in a file the save does not re-parse. Such an edge is re-stated for
// its source, which says nothing about its target. A target that comes back is
// kept, a parameter only at the same position. An argument into any other
// parameter goes back to the owner, as in argOfIntoSurvivingOwner, and a value
// assigned to a definition that is gone to its name. Any other edge is dropped,
// since its target is gone.
func dataflowOffLostTargets(carried []*graph.Edge, stages []*incrementalBatchStage, frontiers []restubFrontier, evicted map[string]struct{}) []*graph.Edge {
	type declared struct {
		stage int
		node  *graph.Node
	}
	var targets map[string]declared // built for the first such edge
	var positions map[string]any    // of the fresh parameters
	kept := carried[:0]
	for _, edge := range carried {
		if _, replaced := evicted[edge.To]; !replaced || !graph.IsDataflowKind(edge.Kind) {
			kept = append(kept, edge)
			continue
		}
		if targets == nil {
			targets, positions = make(map[string]declared, len(evicted)), make(map[string]any)
			for i, stage := range stages {
				for _, node := range stage.priorNodes {
					if node != nil {
						targets[node.ID] = declared{i, node}
					}
				}
				for _, node := range extractionNodes(stage.result) {
					if node != nil && node.Kind == graph.KindParam {
						positions[node.ID] = node.Meta["position"]
					}
				}
			}
		}
		target := targets[edge.To]
		frontier := frontiers[target.stage]
		_, survives := frontier.survivingIDs[edge.To]
		if position, isParam := positions[edge.To]; isParam && metaToInt(position) != metaToInt(target.node.Meta["position"]) {
			survives = false
		}
		if survives {
			kept = append(kept, edge)
		} else if moved := argOfIntoSurvivingOwner(frontier, target.node, edge); moved != nil {
			kept = append(kept, moved)
		} else if edge.Kind == graph.EdgeValueFlow {
			kept = append(kept, valueFlowToName(edge, target.node))
		}
	}
	return kept
}

// valueFlowToName returns a copy of edge that ends at the name of target, a
// definition that is gone, in the form a parse of the assignment gives it.
func valueFlowToName(edge *graph.Edge, target *graph.Node) *graph.Edge {
	parked := *edge
	parked.To = graph.UnresolvedMarker + target.Name
	if target.Kind == graph.KindField || target.Kind == graph.KindMethod {
		parked.To = graph.UnresolvedMarker + "*." + target.Name
	}
	return &parked
}

// unchangedLocalArgumentReplay uses the fresh extraction of a re-derived Go
// file to restore a bound same-file argument. Scoped dataflow starts at file
// nodes, so it can miss the fresh arg_of from a node-less source.
type unchangedLocalArgumentReplay struct {
	prepared bool
	local    map[string]string
	raw      map[localArgumentSite]*graph.Edge
}

type localArgumentSite struct {
	from, to       string
	line, position int
}

// bind requires the same extraction and a surviving top-level function in the
// recording file. A short spelling at the same line cannot establish either:
// a changed receiver or import can emit a different argument at that line.
// The caller has already checked the target parameter's owner and contract.
func (r *unchangedLocalArgumentReplay) bind(stage *incrementalBatchStage, param *graph.Node, prior *graph.Edge) *graph.Edge {
	if prior.Kind != graph.EdgeArgOf || prior.FilePath != stage.graphPath ||
		!strings.HasSuffix(stage.graphPath, ".go") || !strings.Contains(prior.From, graph.UnresolvedMarker) {
		return nil
	}
	if !r.prepared {
		r.prepared = true
		// The presentation fingerprint includes every raw edge and its site.
		// The semantic fingerprint also checks the extracted declaration and
		// lexical evidence. Missing or changed stamps cannot authorize replay.
		if stage.result == nil || stage.resolutionStale || stage.legacyPath != "" ||
			stage.storedGraph.metadata == "" || stage.storedGraph.semantic == "" ||
			stage.storedGraph.metadata != stage.probe.fingerprints.metadata ||
			stage.storedGraph.semantic != stage.probe.fingerprints.semantic {
			return nil
		}
		r.local = make(map[string]string)
		for _, n := range stage.result.Nodes {
			if n != nil && n.Kind == graph.KindFunction && n.FilePath == stage.graphPath &&
				n.ID == stage.graphPath+"::"+n.Name {
				r.local[n.ID] = n.Name
			}
		}
		r.raw = make(map[localArgumentSite]*graph.Edge)
		for _, edge := range stage.result.Edges {
			if edge == nil || edge.Kind != graph.EdgeArgOf || edge.FilePath != stage.graphPath {
				continue
			}
			for _, pos := range graph.ArgPositions(edge) {
				r.raw[localArgumentSite{edge.From, edge.To, edge.Line, pos}] = edge
			}
		}
	}
	owner, _, _ := strings.Cut(param.ID, "#param:")
	name := r.local[owner]
	position, ok := intFromMeta(prior.Meta, graph.MetaArgPosition)
	if name == "" || !ok {
		return nil
	}
	edge := r.raw[localArgumentSite{prior.From, graph.UnresolvedMarker + name, prior.Line, position}]
	if edge == nil {
		return nil
	}
	// The unchanged extraction proves the site, but its raw row lacks the
	// resolution provenance. Keep the prior complete bound row.
	bound := *prior
	return &bound
}
