package resolver

import (
	"maps"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// ParentTarget identifies a concrete declared parent, independently of line
// positions and of the spelling the extractor uses for an unresolved name.
type ParentTarget struct {
	Kind graph.EdgeKind
	ID   string
}

// PriorParentBinding is observation-only pre-eviction evidence. It never
// participates in resolution or carries a previously selected target forward.
type PriorParentBinding struct {
	File             string
	Targets          map[ParentTarget]struct{}
	CSharp           bool
	CanonicalID      string
	CanonicalTargets map[ParentTarget]struct{}
}

// DeclaredParentEdge excludes inferred method-set rows: those are the derived
// outputs whose reuse the parent comparison is deciding.
func DeclaredParentEdge(edge *graph.Edge) bool {
	return edge != nil && isOverrideParentKind(edge.Kind) && !isMethodSetGuess(edge)
}

// ParentTargets extracts the concrete declaration targets already present in
// a loaded adjacency. Unresolved or non-declaration targets contribute none.
func ParentTargets(edges []*graph.Edge, file string) map[ParentTarget]struct{} {
	var targets map[ParentTarget]struct{}
	for _, e := range edges {
		if e == nil || (file != "" && e.FilePath != file) {
			continue
		}
		if target, ok := concreteParentTarget(e); ok {
			if targets == nil {
				targets = make(map[ParentTarget]struct{})
			}
			targets[target] = struct{}{}
		}
	}
	return targets
}

func concreteParentTarget(e *graph.Edge) (ParentTarget, bool) {
	if !DeclaredParentEdge(e) || graph.IsUnresolvedTarget(e.To) || graph.IsStub(e.To) || strings.HasPrefix(e.To, "dep::") || strings.HasPrefix(e.To, "external::") || !strings.Contains(e.To, "::") {
		return ParentTarget{}, false
	}
	return ParentTarget{Kind: e.Kind, ID: e.To}, true
}

func concreteParentBinding(e *graph.Edge) bool {
	_, ok := concreteParentTarget(e)
	return ok
}

// PartialParentOwner names the canonical source of a C# partial type's
// parent rows. An unmerged partial type owns its own rows.
func PartialParentOwner(n *graph.Node) string {
	if n == nil || n.Language != "csharp" {
		return ""
	}
	if owner, _ := n.Meta[metaPartialMergedInto].(string); owner != "" {
		return owner
	}
	if partial, _ := n.Meta["partial"].(bool); partial {
		return n.ID
	}
	return ""
}

func parentTargetsSubset(a, b map[ParentTarget]struct{}) bool {
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// SetPriorParentBindings installs observation-only evidence for one file pass; nil clears.
func (r *Resolver) SetPriorParentBindings(prior map[string]PriorParentBinding) {
	r.priorParentBindings = prior
}

// recordOutgoingParentBindings compares exact current parent targets using the
// outgoing frontier already loaded by this pass. Successful incoming writes
// from the same source can add a target which was still unresolved in that
// snapshot; their observations are included without reading the store again.
func (r *Resolver) recordOutgoingParentBindings(frontier incrementalFileFrontier, stats *ResolveStats) {
	for id, prior := range r.priorParentBindings {
		if _, own := stats.ownFiles[prior.File]; !own {
			continue
		}
		now := ParentTargets(frontier.outByNode[id], prior.File)
		for target := range stats.boundParentTargets[id] {
			if now == nil {
				now = make(map[ParentTarget]struct{})
			}
			now[target] = struct{}{}
		}
		same := maps.Equal(prior.Targets, now)
		if prior.CanonicalID != "" {
			// A duplicate parent declared in another fragment can be stored
			// only once, with that fragment's provenance. Reusing hierarchy is
			// safe if no known parent of THIS file disappeared, and no parent
			// absent from the old canonical union was introduced.
			same = parentTargetsSubset(prior.Targets, now) && parentTargetsSubset(now, prior.CanonicalTargets)
		}
		if !same {
			stats.ReboundParentTypes = append(stats.ReboundParentTypes, id)
			if prior.CanonicalID != "" && prior.CanonicalID != id {
				stats.ReboundParentTypes = append(stats.ReboundParentTypes, prior.CanonicalID)
			}
			stats.ReboundCSharpParent = stats.ReboundCSharpParent || prior.CSharp
		}
	}
}
