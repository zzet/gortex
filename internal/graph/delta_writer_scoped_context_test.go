package graph

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"
)

// cancelScopeBase serves its scoped nodes one by one, as the paged store
// cursor does, and counts the rows its consumer took.
type cancelScopeBase struct {
	kindInventoryBase
	taken int
	onRow func(taken int)
}

func (s *cancelScopeBase) NodesInScopeSeq(repos, paths []string, kinds ...NodeKind) iter.Seq[*Node] {
	return func(yield func(*Node) bool) {
		for n := range NodesInScopeSeq(s.Graph, repos, paths, kinds...) {
			s.taken++
			if s.onRow != nil {
				s.onRow(s.taken)
			}
			if !yield(n) {
				return
			}
		}
	}
}

// Background work reads through NodesInScopeContext so that a save it must
// give way to does not wait for the rest of the scope. The cancel ends the
// read at the row it arrives on, and the rows read so far are not passed off
// as the whole scope.
func TestDeltaWriterScopedReadEndsWithItsContext(t *testing.T) {
	const functions = 40
	base := &cancelScopeBase{kindInventoryBase: kindInventoryBase{Graph: New()}}
	for i := range functions {
		base.AddNode(&Node{ID: fmt.Sprintf("repo/a.go::F%02d", i), Kind: KindFunction, FilePath: "repo/a.go", RepoPrefix: "repo"})
	}
	dw := NewDeltaWriter(base, nil)
	nodes, err := dw.NodesInScopeContext(t.Context(), []string{"repo"}, nil, KindFunction)
	if err != nil || len(nodes) != functions {
		t.Fatalf("uninterrupted read = %d nodes, %v; want %d", len(nodes), err, functions)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	base.taken, base.onRow = 0, func(taken int) {
		if taken == 3 {
			cancel()
		}
	}
	nodes, err = dw.NodesInScopeContext(ctx, []string{"repo"}, nil, KindFunction)
	if !errors.Is(err, context.Canceled) || nodes != nil {
		t.Fatalf("cancelled read = %d nodes, %v; want none and context.Canceled", len(nodes), err)
	}
	if base.taken != 3 {
		t.Fatalf("the read took %d rows after a cancel on row 3", base.taken)
	}
}
