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

func TestReceiverMutationReaderIsolatesGenerations(t *testing.T) {
	t.Parallel()
	base, err := Open(filepath.Join(t.TempDir(), "gen.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Close() })
	derived := base.AtGeneration(1)
	if derived == nil {
		t.Fatal("AtGeneration(1) returned nil")
	}

	const methodID = "repo/pkg/r.go::Svc.Do"
	seed := func(s *Store, suffix string, writeLine, callLine int) {
		field := &graph.Node{
			ID: "repo/pkg/r.go::Svc." + suffix, Name: suffix, Kind: graph.KindField,
			FilePath: "repo/pkg/r.go", Meta: map[string]any{"receiver": "Svc"},
		}
		method := &graph.Node{
			ID: methodID, Name: "Do_" + suffix, Kind: graph.KindMethod,
			FilePath: "repo/pkg/r.go", Meta: map[string]any{"receiver": "Svc"},
		}
		s.AddBatch(
			[]*graph.Node{method, field},
			[]*graph.Edge{
				{From: methodID, To: field.ID, Kind: graph.EdgeWrites, FilePath: "repo/pkg/r.go", Line: writeLine},
				{From: methodID, To: field.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/r.go", Line: callLine, Meta: map[string]any{"recv_field": suffix}},
			},
		)
	}
	seed(base, "zero", 10, 11)
	seed(derived, "one", 20, 21)

	for _, tc := range []struct {
		name      string
		store     *Store
		wantName  string
		wantTo    string
		wantField string
		wantLines []int
	}{
		{"gen0", base, "Do_zero", "repo/pkg/r.go::Svc.zero", "zero", []int{10, 11}},
		{"gen1", derived, "Do_one", "repo/pkg/r.go::Svc.one", "one", []int{20, 21}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := tc.store.GetReceiverMutationNodesByIDs([]string{methodID})
			if got := nodes[methodID]; got == nil || got.Name != tc.wantName {
				t.Fatalf("node = %#v, want Name=%q", got, tc.wantName)
			}
			edges := tc.store.GetReceiverMutationOutEdgesByNodeIDs([]string{methodID})[methodID]
			if len(edges) != 2 {
				t.Fatalf("got %d edges, want 2: %#v", len(edges), edges)
			}
			seen := map[int]*graph.Edge{}
			for _, e := range edges {
				seen[e.Line] = e
				if e.To != tc.wantTo {
					t.Fatalf("edge line %d leaked target %q, want %q", e.Line, e.To, tc.wantTo)
				}
			}
			writeEdge, callEdge := seen[tc.wantLines[0]], seen[tc.wantLines[1]]
			if writeEdge == nil || writeEdge.Kind != graph.EdgeWrites || writeEdge.Meta != nil {
				t.Fatalf("write edge = %#v, want line %d EdgeWrites with nil Meta", writeEdge, tc.wantLines[0])
			}
			if callEdge == nil || callEdge.Kind != graph.EdgeCalls || !reflect.DeepEqual(callEdge.Meta, map[string]any{"recv_field": tc.wantField}) {
				t.Fatalf("call edge = %#v, want line %d recv_field=%q", callEdge, tc.wantLines[1], tc.wantField)
			}
		})
	}
}
