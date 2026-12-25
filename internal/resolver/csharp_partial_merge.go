package resolver

import (
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// mergeCSharpPartialTypes folds the per-file fragments of a C# `partial`
// type into one canonical node. The C# extractor gives every fragment a
// file-scoped ID (filePath + "::" + name), so a `partial class Foo` split
// across Foo.cs / Foo.Designer.cs becomes N type nodes, each carrying a
// fraction of the members with the base list (implements / extends)
// attached only to the fragment that declared it. Left unmerged, interface
// satisfaction is under-detected and find_implementations / get_callers
// return partial results — worst on WebForms designer partials and
// EF / source-generated partials.
//
// The merge key is (repo, Meta[graph.MetaPartialIdentity], name) — never bare
// name, or two same-named types in different namespaces, enclosing types (or
// different workspace repositories) would wrongly fuse. The extractor stamps
// the identity only on types declared `partial`; any other type is complete
// in its file and never merges. (rebindGoMethodReceivers gets away with
// (dir, name) because a Go package == its directory, but a C# namespace ≠ its
// directory.)
//
// Per group with >1 fragment the lowest ID is canonical (deterministic,
// order-independent); the rest fold their in-edges and out-edges onto it
// (mechanics at the rewrite sites below). The emptied fragment stays —
// the store has no node removal — stamped Meta[metaPartialMergedInto],
// persisted so the DI synthesizer's husk skip holds across restarts.
//
// Scope: csharp class / struct / record only (KindType), mirroring the Go-only
// gate on rebindGoMethodReceivers. Partial INTERFACES are intentionally out of
// scope: InferImplements derives an interface's method set from Meta["methods"]
// (per-fragment, not unioned here), so merging interface fragments would
// under-report interface satisfaction — a separate follow-up.
// Idempotent: a second run re-picks the same canonical and finds the
// fragments' edges already moved, so every rewrite is a no-op.
func (r *Resolver) mergeCSharpPartialTypes() {
	// Same gate as the Go/Python attribution passes: skip the KindType scan
	// outright when the graph indexes no C# at all (the common case in a
	// polyglot workspace with none).
	if !r.graphHasLanguage("csharp") {
		return
	}
	groups := make(map[csharpTypeKey][]*graph.Node)
	for n := range r.nodesByKindLang(graph.KindType, "csharp") {
		if n.Name == "" || n.FilePath == "" {
			continue
		}
		if k, ok := csharpTypeKeyOf(n); ok {
			groups[k] = append(groups[k], n)
		}
	}
	r.mergeCSharpPartialGroups(groups)
}

// mergeCSharpPartialTypesForFiles is the changed-file scope of
// mergeCSharpPartialTypes. Only groups keyed by a type an edited file
// (re-)defines can have gained a fresh unmerged fragment, so the sweep
// collects just those keys' fragments instead of grouping every C# type
// in the graph on each save. Files with no partial C# types (the common
// case) exit before touching the type index at all.
func (r *Resolver) mergeCSharpPartialTypesForFiles(nodesByFile map[string][]*graph.Node) {
	keys := make(map[csharpTypeKey]bool)
	for _, nodes := range nodesByFile {
		for _, n := range nodes {
			if n == nil || n.Kind != graph.KindType || n.Language != "csharp" ||
				n.Name == "" || n.FilePath == "" {
				continue
			}
			if k, ok := csharpTypeKeyOf(n); ok {
				keys[k] = true
			}
		}
	}
	if len(keys) == 0 {
		return
	}
	groups := make(map[csharpTypeKey][]*graph.Node)
	for n := range r.nodesByKindLang(graph.KindType, "csharp") {
		if n.Name == "" || n.FilePath == "" {
			continue
		}
		if k, _ := csharpTypeKeyOf(n); keys[k] {
			groups[k] = append(groups[k], n)
		}
	}
	r.mergeCSharpPartialGroups(groups)
}

// metaPartialMergedInto marks a merged-away fragment husk with its
// canonical node's ID. The DI synthesizer's husk skip reads it, so the
// marker is persisted, not an in-memory hint.
const metaPartialMergedInto = "partial_merged_into"

// csharpTypeKey identifies one C# type across its partial fragments:
// same workspace repository, same partial identity, same name.
type csharpTypeKey struct{ repo, identity, name string }

// csharpTypeKeyOf reports false for a type that has no parts in other files.
func csharpTypeKeyOf(n *graph.Node) (csharpTypeKey, bool) {
	identity, _ := n.Meta[graph.MetaPartialIdentity].(string)
	return csharpTypeKey{n.RepoPrefix, identity, n.Name}, identity != ""
}

func (r *Resolver) mergeCSharpPartialGroups(groups map[csharpTypeKey][]*graph.Node) {
	t0 := time.Now()
	merged := 0
	var batch []graph.EdgeReindex
	var changedNodes []*graph.Node
	for _, frags := range groups {
		if len(frags) < 2 {
			continue
		}
		// Canonical = lowest ID (every group member is KindType by
		// construction of the scan above; class/struct/record are Meta
		// distinctions, not separate kinds).
		canonical := frags[0]
		for _, n := range frags[1:] {
			if n.ID < canonical.ID {
				canonical = n
			}
		}

		fragIDs := make([]string, 0, len(frags)-1)
		for _, n := range frags {
			if n.ID != canonical.ID {
				fragIDs = append(fragIDs, n.ID)
			}
		}
		if len(fragIDs) == 0 {
			continue
		}

		// canonical's existing out-edges — the dedup set for the From-rewrite
		// (and the guard that makes a second run a no-op).
		out := make(map[[2]string]bool)
		for _, e := range r.graph.GetOutEdges(canonical.ID) {
			out[[2]string{string(e.Kind), e.To}] = true
		}

		inByFrag := r.graph.GetInEdgesByNodeIDs(fragIDs)
		outByFrag := r.graph.GetOutEdgesByNodeIDs(fragIDs)

		for _, fid := range fragIDs {
			// To-rewrite: anything pointing AT the fragment now points at
			// canonical (member_of, defines, incoming references).
			for _, e := range inByFrag[fid] {
				if e.To != fid || e.To == canonical.ID {
					continue
				}
				oldTo := e.To
				e.To = canonical.ID
				batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
			}
			// From-rewrite: edges originating AT the fragment move to
			// canonical (implements / extends), deduped.
			for _, e := range outByFrag[fid] {
				if e.From != fid {
					continue
				}
				sig := [2]string{string(e.Kind), e.To}
				if !out[sig] {
					ne := *e // copy provenance (Origin / Tier / Confidence / Meta)
					ne.From = canonical.ID
					r.graph.AddEdge(&ne)
					out[sig] = true
				}
				r.graph.RemoveEdge(e.From, e.To, e.Kind)
			}
			if frag := r.graph.GetNode(fid); frag != nil {
				if frag.Meta == nil {
					frag.Meta = map[string]any{}
				}
				if frag.Meta[metaPartialMergedInto] != canonical.ID {
					frag.Meta[metaPartialMergedInto] = canonical.ID
					changedNodes = append(changedNodes, frag)
				}
			}
		}
		if canonical.Meta == nil {
			canonical.Meta = map[string]any{}
		}
		if canonical.Meta["partial"] != true {
			canonical.Meta["partial"] = true
			changedNodes = append(changedNodes, canonical)
		}
		merged++
	}
	// Fetched nodes are decoded copies on the SQLite backend: the marker
	// writes above only land via an explicit upsert.
	if len(changedNodes) > 0 {
		r.graph.AddBatch(changedNodes, nil)
	}
	// Batched like the sibling attribution passes: buffered while the
	// incremental cache is active, applied directly otherwise.
	r.persistAttributionReindexes(batch)
	if merged > 0 {
		r.logger.Info("resolver: merged csharp partial types",
			zap.Int("types", merged),
			zap.Int("retargeted_in_edges", len(batch)),
			zap.Duration("took", time.Since(t0)))
	}
}
