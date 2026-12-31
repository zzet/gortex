package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// sameLineReceivers returns the receiver types of the reads that share e's row
// until they are linked, e's own first: see graph.MetaSameLineReceivers. It
// returns nil for an edge that shares its row with none.
func sameLineReceivers(e *graph.Edge) []string {
	if e == nil || e.Meta == nil {
		return nil
	}
	others, _ := e.Meta[graph.MetaSameLineReceivers].(string)
	if others == "" {
		return nil
	}
	return append([]string{edgeReceiverType(e)}, strings.Split(others, ",")...)
}

// sameLineMeta returns the Meta of the read of types[i], which lists the others.
func sameLineMeta(types []string, i int) map[string]any {
	return map[string]any{
		"receiver_type":             types[i],
		graph.MetaSameLineReceivers: strings.Join(slices.Concat(types[:i], types[i+1:]), ","),
	}
}

// fieldsOf returns the fields among candidates that belong to the type.
func fieldsOf(candidates []*graph.Node, typ string) (fields []*graph.Node) {
	for _, n := range candidates {
		if n.Kind == graph.KindField && nodeReceiverType(n) == typ {
			fields = append(fields, n)
		}
	}
	return fields
}

// pickSameLineReceiver makes e the first of the reads that share its row whose
// type has the field and which has no link yet. The others follow when that one
// is linked (addSameLineReads). It returns false if only reads are left whose
// types have no such field here: e waits for one, and must not become a guess
// at a field that this line links already.
func (r *Resolver) pickSameLineReceiver(e *graph.Edge, fieldName string) bool {
	types := sameLineReceivers(e)
	if types == nil {
		return true
	}
	candidates := r.cachedFindNodesByNameInRepoForEdge(fieldName, r.callerRepoPrefix(e), e)
	var linked []*graph.Edge
	known := false
	for i, typ := range types {
		fields := fieldsOf(candidates, typ)
		if len(fields) == 0 {
			continue
		}
		if !known {
			known, linked = true, r.graph.GetOutEdges(e.From)
		}
		if slices.ContainsFunc(linked, func(l *graph.Edge) bool {
			return l.Kind == graph.EdgeReads && l.Line == e.Line && l.FilePath == e.FilePath &&
				slices.ContainsFunc(fields, func(n *graph.Node) bool { return n.ID == l.To })
		}) {
			continue
		}
		if i > 0 {
			for key, value := range sameLineMeta(types, i) {
				e.Meta[key] = value
			}
			delete(e.Meta, "receiver_ctor") // was the constructor of the other type
		}
		return true
	}
	return !known
}

// addSameLineReads gives the other reads of a line their own rows, now that the
// row they shared is linked: `b.Size < c.Size` reads a field of both types. A
// read whose type has no such field here stays open in the row that is free
// now, and so waits for the field as any other read does. Each row lists the
// other types: a save that opens them again puts them back into one row, and
// whichever is left brings the others back.
func (r *Resolver) addSameLineReads(batch []graph.EdgeReindex) {
	var reads []*graph.Edge
	for _, move := range batch {
		e := move.Edge
		types := sameLineReceivers(e)
		if types == nil || e.Kind != graph.EdgeReads || graph.IsUnresolvedTarget(e.To) || !graph.IsUnresolvedTarget(move.OldTo) {
			continue
		}
		name := strings.TrimPrefix(graph.UnresolvedName(move.OldTo), "*.")
		candidates := r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e)
		if len(fieldsOf(candidates, types[0])) == 0 {
			continue // linked by a guess, which stands for all of them
		}
		waits := false
		for i := 1; i < len(types); i++ {
			read := &graph.Edge{
				From: e.From, To: move.OldTo, Kind: graph.EdgeReads, FilePath: e.FilePath, Line: e.Line,
				Meta: sameLineMeta(types, i),
			}
			if e.Meta[graph.MetaFieldRead] != nil {
				read.Meta[graph.MetaFieldRead] = true
			}
			if len(fieldsOf(candidates, types[i])) > 0 {
				r.resolveFieldRef(read, name, &ResolveStats{})
			} else if waits {
				continue // one open row stands for all that wait
			} else {
				waits = true
			}
			reads = append(reads, read)
		}
	}
	if len(reads) > 0 {
		r.graph.AddBatch(nil, reads)
	}
}
