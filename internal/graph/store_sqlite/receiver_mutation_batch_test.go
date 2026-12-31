package store_sqlite

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestReceiverMutationBatchProjection(t *testing.T) {
	t.Parallel()
	s, err := Open(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	caller := &graph.Node{
		ID: "repo/pkg/a.go::S.A", Name: "A", Kind: graph.KindMethod, FilePath: "repo/pkg/a.go",
		Meta: map[string]any{"receiver": "S", "docstring": "large doc", "extra": "drop"},
	}
	plain := &graph.Node{
		ID: "repo/pkg/a.go::Helper", Name: "Helper", Kind: graph.KindFunction, FilePath: "repo/pkg/a.go",
		Meta: map[string]any{"docstring": "drop"},
	}
	field := &graph.Node{
		ID: "repo/pkg/a.go::S.count", Name: "count", Kind: graph.KindField, FilePath: "repo/pkg/a.go",
		Meta: map[string]any{"receiver": "S", "type": "int"},
	}
	badNode := &graph.Node{ID: "repo/pkg/a.go::Bad", Name: "Bad", Kind: graph.KindMethod, FilePath: "repo/pkg/a.go"}

	s.AddBatch(
		[]*graph.Node{caller, plain, field, badNode},
		[]*graph.Edge{
			{From: caller.ID, To: caller.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/a.go", Line: 10, Meta: map[string]any{"recv_self": true, "extra": "drop"}},
			{From: caller.ID, To: field.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/a.go", Line: 11, Meta: map[string]any{"recv_field": "count", "extra": "drop"}},
			{From: caller.ID, To: plain.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/a.go", Line: 12, Meta: map[string]any{"extra": "drop"}},
			{From: caller.ID, To: field.ID, Kind: graph.EdgeWrites, FilePath: "repo/pkg/a.go", Line: 13, Meta: map[string]any{"extra": "drop"}},
			{From: caller.ID, To: plain.ID, Kind: graph.EdgeReferences, FilePath: "repo/pkg/a.go", Line: 14},
			{From: caller.ID, To: plain.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/a.go", Line: 15},
			{From: caller.ID, To: field.ID, Kind: graph.EdgeWrites, FilePath: "repo/pkg/a.go", Line: 16},
			{From: caller.ID, To: field.ID, Kind: graph.EdgeWrites, FilePath: "repo/pkg/lost.go", Line: 17},
		},
	)
	if _, err := s.writerDB.Exec(`UPDATE nodes SET meta = ? WHERE id = ?`, []byte{0xff, 0x01}, badNode.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writerDB.Exec(`UPDATE edges SET meta = x'0001' WHERE line IN (15, 16)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writerDB.Exec(`DELETE FROM edge_paths WHERE text = ?`, "repo/pkg/lost.go"); err != nil {
		t.Fatal(err)
	}

	if got := s.GetReceiverMutationNodesByIDs(nil); got != nil {
		t.Fatalf("nil node ids = %#v, want nil", got)
	}
	if got := s.GetReceiverMutationNodesByIDs([]string{""}); got != nil {
		t.Fatalf("blank node ids = %#v, want nil", got)
	}
	if got := s.GetReceiverMutationOutEdgesByNodeIDs(nil); got != nil {
		t.Fatalf("nil edge ids = %#v, want nil", got)
	}
	if got := s.GetReceiverMutationOutEdgesByNodeIDs([]string{""}); got != nil {
		t.Fatalf("blank edge ids = %#v, want nil", got)
	}

	nodes := s.GetReceiverMutationNodesByIDs([]string{caller.ID, plain.ID, badNode.ID, caller.ID, ""})
	if len(nodes) != 2 {
		t.Fatalf("got %d nodes, want 2: %v", len(nodes), nodes)
	}
	if !reflect.DeepEqual(nodes[caller.ID].Meta, map[string]any{"receiver": "S"}) {
		t.Fatalf("caller meta = %#v, want only receiver", nodes[caller.ID].Meta)
	}
	if nodes[plain.ID].Meta != nil {
		t.Fatalf("plain meta = %#v, want nil", nodes[plain.ID].Meta)
	}

	edges := s.GetReceiverMutationOutEdgesByNodeIDs([]string{caller.ID, caller.ID, ""})
	got := edges[caller.ID]
	if len(got) != 3 {
		t.Fatalf("got %d edges, want 3 (recv_self, recv_field, valid write): %#v", len(got), got)
	}
	seenLines := map[int]map[string]any{}
	for _, e := range got {
		seenLines[e.Line] = e.Meta
	}
	if !reflect.DeepEqual(seenLines[10], map[string]any{"recv_self": true}) {
		t.Fatalf("line 10 meta = %#v", seenLines[10])
	}
	if !reflect.DeepEqual(seenLines[11], map[string]any{"recv_field": "count"}) {
		t.Fatalf("line 11 meta = %#v", seenLines[11])
	}
	if meta, ok := seenLines[13]; !ok || meta != nil {
		t.Fatalf("line 13 write present=%v meta=%#v, want true/nil", ok, meta)
	}

	// Stacked views must forward through ReceiverMutationReader while applying overlay masks.
	overlay := graph.NewOverlayLayer()
	overlay.MarkFile("repo/pkg/a.go", false)
	overlay.AddNode("repo/pkg/a.go", &graph.Node{ID: caller.ID, Name: "A", Kind: graph.KindMethod, FilePath: "repo/pkg/a.go", Meta: map[string]any{"receiver": "S2"}})
	overlay.AddEdge(&graph.Edge{From: caller.ID, To: field.ID, Kind: graph.EdgeWrites, FilePath: "repo/pkg/a.go", Line: 20})
	overlay.AddEdge(&graph.Edge{From: caller.ID, To: plain.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/a.go", Line: 21})
	view := graph.NewOverlaidViewWithLayer(s, overlay)
	viewNodes := view.GetReceiverMutationNodesByIDs([]string{caller.ID, plain.ID})
	if gotRecv, _ := viewNodes[caller.ID].Meta["receiver"].(string); gotRecv != "S2" {
		t.Fatalf("overlaid caller receiver = %q, want S2", gotRecv)
	}
	if viewNodes[plain.ID] != nil {
		t.Fatalf("overlaid deleted node leaked: %#v", viewNodes[plain.ID])
	}
	viewEdges := view.GetReceiverMutationOutEdgesByNodeIDs([]string{caller.ID})[caller.ID]
	if len(viewEdges) != 1 || viewEdges[0].Line != 20 {
		t.Fatalf("overlaid edges = %#v, want only write at line 20", viewEdges)
	}
}
