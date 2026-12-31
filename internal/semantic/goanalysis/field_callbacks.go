package goanalysis

import (
	"context"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"

	"github.com/zzet/gortex/internal/graph"
)

// The extractor captures the first non-callee selector per function and
// name. A field can occupy that slot even when a later selector really is
// a method value. Keep the latter's line, including when both share a line.
type goFieldSelector struct {
	file, from, name string
	line, valueLine  int
}

type goFieldSelectors []goFieldSelector

// record runs in the existing syntax walk. Only a proven field can rule out
// a callback. A selector without type information still gets the usual guess.
func (fields *goFieldSelectors) record(seen map[string]int, file string, sel *ast.SelectorExpr, info *types.Info, fset *token.FileSet) {
	name := sel.Sel.Name
	obj := info.Uses[sel.Sel]
	if _, isType := obj.(*types.TypeName); isType {
		return // a qualified type is not a selector value in the extractor
	}
	_, function := obj.(*types.Func)
	if i, known := seen[name]; known {
		if i >= 0 && (function || obj == nil) {
			(*fields)[i].valueLine = fset.Position(sel.Pos()).Line
			seen[name] = -1
		}
		return
	}
	seen[name] = -1
	field, ok := obj.(*types.Var)
	if !function && (!ok || !field.IsField()) {
		return
	}
	line := fset.Position(sel.Pos()).Line
	site := goFieldSelector{file: file, name: name, line: line}
	if function {
		// A new method value may replace a prior field at the same site.
		site.valueLine = line
	} else {
		seen[name] = len(*fields)
	}
	*fields = append(*fields, site)
}

// Keep only callers in the graph snapshot being enriched. In particular,
// siblings loaded for type information need no graph lookups on a save.
func (fields goFieldSelectors) inFunctions(funcs map[string]*fileFuncIndex) goFieldSelectors {
	// go/packages can include a file in both p and p [p.test]. Reconcile
	// each site once, keeping the earliest value either variant found.
	type site struct {
		file, name string
		line       int
	}
	seen := make(map[site]int)
	out := fields[:0]
	for _, field := range fields {
		key := site{field.file, field.name, field.line}
		if i, ok := seen[key]; ok {
			if field.valueLine != 0 && (out[i].valueLine == 0 || field.valueLine < out[i].valueLine) {
				out[i].valueLine = field.valueLine
			}
			continue
		}
		if caller := funcs[field.file].containing(field.line); caller != nil {
			seen[key] = len(out)
			field.from = caller.ID
			out = append(out, field)
		}
	}
	return out
}

// apply reconciles just the captured sites, even on a file-only check where
// the provider does not project reference edges or load field declarations.
func (fields goFieldSelectors) apply(ctx context.Context, g graph.Store, locks *resolveLockSlices) error {
	// Mark fields even without a same-named callable. A later pass can
	// revisit the placeholder after another file declares one.
	for chunk := range slices.Chunk(fields, 512) {
		sites := make([]graph.EdgeSite, len(chunk))
		for i, field := range chunk {
			sites[i] = graph.EdgeSite{From: field.from, Line: field.line, Kind: graph.EdgeReferences}
		}
		if err := locks.with(ctx, func() error {
			candidates := graph.LookupEdgeCandidates(g, nil, sites)
			var changes callbackChanges
			for i, site := range sites {
				changes.reconcile(chunk[i], candidates.Site(site.From, site.Line, site.Kind))
			}
			changes.apply(g)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

type callbackChanges struct {
	updates []*graph.Edge
	moves   []graph.EdgeReindex
}

func (c *callbackChanges) apply(g graph.Store) {
	// Usually only metadata changes. If a registration already landed,
	// reconcile it and its candidate together in one reindex batch.
	if batch, ok := g.(graph.EdgeMetaBatchPersister); ok && len(c.moves) == 0 {
		if len(c.updates) != 0 {
			batch.PersistEdgeAttributesBatch(c.updates)
		}
		return
	}
	for _, edge := range c.updates {
		c.moves = append(c.moves, graph.EdgeReindex{Edge: edge, OldTo: edge.To})
	}
	if len(c.moves) != 0 {
		g.ReindexEdges(c.moves)
	}
}

// Stores can decode the same line offset into different numeric types.
func callbackOffset(value any) int {
	switch n := value.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case string:
		offset, _ := strconv.Atoi(n)
		return offset
	}
	return 0
}

func (c *callbackChanges) reconcile(field goFieldSelector, edges []*graph.Edge) {
	var candidate, registration *graph.Edge
	var bare bool
	for _, edge := range edges {
		if edge.FilePath != field.file || edge.Meta["fn_value_name"] != field.name {
			continue
		}
		if edge.Meta["fn_ref_form"] == "bare" {
			bare = true
			continue
		}
		switch edge.Meta["via"] {
		case "callback_candidate":
			candidate = edge
		case "callback_registration":
			if edge.Origin == graph.OriginASTInferred {
				registration = edge
			}
		}
	}
	if candidate == nil {
		return
	}
	if field.valueLine == 0 {
		if graph.IsFnValuePlaceholder(candidate.To) && candidate.Meta["fn_value_field"] != true {
			delete(candidate.Meta, "fn_value_callable")
			delete(candidate.Meta, "fn_value_offset")
			candidate.Meta["fn_value_field"] = true
			c.updates = append(c.updates, candidate)
		}
		// Checkout builds run the gate first. Fold its guess back onto the
		// candidate's exact identity, leaving references on other lines alone.
		if registration != nil && !bare {
			c.moves = append(c.moves, graph.EdgeReindex{Edge: candidate, OldTo: registration.To})
		}
		return
	}
	// Preserve the candidate at the extractor's site. A save can move the
	// whole function, so keep the method's position relative to that site.
	offset := field.valueLine - field.line
	_, marked := candidate.Meta["fn_value_field"]
	stored, hasOffset := candidate.Meta["fn_value_offset"]
	if offset <= 0 {
		// A same-line value has no offset. Until the gate runs, distinguish
		// it from an unchecked placeholder that may still be a field.
		markCallable := registration == nil && graph.IsFnValuePlaceholder(candidate.To) && candidate.Meta["fn_value_callable"] != true
		if marked || hasOffset || markCallable {
			delete(candidate.Meta, "fn_value_field")
			delete(candidate.Meta, "fn_value_offset")
			if markCallable {
				candidate.Meta["fn_value_callable"] = true
			}
			c.updates = append(c.updates, candidate)
		}
		return
	}
	if marked || callbackOffset(stored) != offset {
		delete(candidate.Meta, "fn_value_callable")
		delete(candidate.Meta, "fn_value_field")
		candidate.Meta["fn_value_offset"] = offset
		c.updates = append(c.updates, candidate)
	}
	if registration != nil && !bare {
		move := graph.EdgeReindex{Edge: registration, OldTo: registration.To, RefreshIdentity: true,
			OldFilePath: registration.FilePath, OldLine: registration.Line}
		registration.Meta["fn_value_offset"] = offset
		registration.Line = field.valueLine
		c.moves = append(c.moves, move)
	}
}
