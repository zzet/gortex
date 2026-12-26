package graph

import (
	"context"
	"reflect"
	"testing"
)

// A composed view's substring lookup must choose the smallest IDs across the
// layer and the visible base, like one index of the same tree would. Returning
// the upper layer's matches first changes the bounded page a caller sees.
func TestOverlaidViewNameContainingTakesSmallestIDsAcrossLayers(t *testing.T) {
	base := New()
	for _, n := range []*Node{
		{ID: "base/a.go::Match", Name: "Match", Kind: KindFunction, FilePath: "base/a.go"},
		{ID: "base/z.go::Match", Name: "Match", Kind: KindFunction, FilePath: "base/z.go"},
	} {
		base.AddNode(n)
	}
	layer := NewOverlayLayer()
	layer.AddNode("layer/m.go", &Node{ID: "layer/m.go::Match", Name: "Match", Kind: KindFunction, FilePath: "layer/m.go"})
	view := NewOverlaidView(base, layer)

	for _, limit := range []int{1, 2, 3} {
		want := []string{"base/a.go::Match", "base/z.go::Match", "layer/m.go::Match"}
		if limit < len(want) {
			want = want[:limit]
		}
		var got []string
		for _, n := range view.FindNodesByNameContaining("Match", limit) {
			got = append(got, n.ID)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("FindNodesByNameContaining limit=%d got %v, want %v", limit, got, want)
		}
		got = got[:0]
		nodes, err := view.FindNodesByNameContainingFilteredContext(context.Background(), "Match", limit, NameSearchFilter{})
		if err != nil {
			t.Fatalf("FindNodesByNameContainingFilteredContext limit=%d: %v", limit, err)
		}
		for _, n := range nodes {
			got = append(got, n.ID)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("FindNodesByNameContainingFilteredContext limit=%d got %v, want %v", limit, got, want)
		}
	}
}
