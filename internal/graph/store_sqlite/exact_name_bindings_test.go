package store_sqlite_test

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// TestFindNodesByNameBindingCapped pins the capped exact-name lookup on the
// SQLite store and the in-memory graph: every declaration, the lowest-ID
// bindings up to the limit, truncation reported, and scope, path prefixes
// and the accept predicate applied before the cap. A reader without any
// optional capability gets the same answer.
func TestFindNodesByNameBindingCapped(t *testing.T) {
	var nodes []*graph.Node
	for i := range 6 {
		for _, repo := range []string{"a", "b"} {
			file := fmt.Sprintf("%s/f%d.go", repo, i)
			nodes = append(nodes,
				&graph.Node{ID: file + "::F#param:cfg", Kind: graph.KindParam, Name: "cfg", FilePath: file, RepoPrefix: repo},
				&graph.Node{ID: file + "::F#local:cfg@+1", Kind: graph.KindLocal, Name: "cfg", FilePath: file, RepoPrefix: repo},
			)
		}
	}
	nodes = append(nodes,
		&graph.Node{ID: "b/z.go::cfg", Kind: graph.KindVariable, Name: "cfg", FilePath: "b/z.go", RepoPrefix: "b"},
		&graph.Node{ID: "a/z.go::T.cfg", Kind: graph.KindField, Name: "cfg", FilePath: "a/z.go", RepoPrefix: "a"},
		&graph.Node{ID: "a/z.go::cfgOther", Kind: graph.KindFunction, Name: "cfgOther", FilePath: "a/z.go", RepoPrefix: "a"},
	)
	store := openTestStore(t)
	if err := store.AddBatchChecked(nodes, nil); err != nil {
		t.Fatal(err)
	}
	mem := graph.New()
	for _, n := range nodes {
		mem.AddNode(n)
	}
	repoA := graph.NodeScope{RepoAllow: map[string]bool{"a": true}}
	// Paths are repo-relative: f3.go and f4.go exist in both repositories.
	underF34 := graph.NameBindingFilter{PathPrefixes: []string{"f3.go", "f4.go"}}
	notParam := graph.NameBindingFilter{Accept: func(n *graph.Node) bool { return n.Kind != graph.KindParam }}
	cases := []struct {
		name      string
		scope     graph.NodeScope
		filter    graph.NameBindingFilter
		limit     int
		decls     []string
		bindings  []string
		truncated bool
	}{
		{"capped", graph.NodeScope{}, graph.NameBindingFilter{}, 3, []string{"a/z.go::T.cfg", "b/z.go::cfg"},
			[]string{"a/f0.go::F#local:cfg@+1", "a/f0.go::F#param:cfg", "a/f1.go::F#local:cfg@+1"}, true},
		{"zero limit", graph.NodeScope{}, graph.NameBindingFilter{}, 0, []string{"a/z.go::T.cfg", "b/z.go::cfg"}, nil, true},
		{"scoped before cap", repoA, graph.NameBindingFilter{}, 2, []string{"a/z.go::T.cfg"},
			[]string{"a/f0.go::F#local:cfg@+1", "a/f0.go::F#param:cfg"}, true},
		{"fits", repoA, graph.NameBindingFilter{}, 12, []string{"a/z.go::T.cfg"}, nil, false},
		{"paths before cap", graph.NodeScope{}, underF34, 3, nil,
			[]string{"a/f3.go::F#local:cfg@+1", "a/f3.go::F#param:cfg", "a/f4.go::F#local:cfg@+1"}, true},
		{"paths fit", repoA, underF34, 4, nil,
			[]string{"a/f3.go::F#local:cfg@+1", "a/f3.go::F#param:cfg", "a/f4.go::F#local:cfg@+1", "a/f4.go::F#param:cfg"}, false},
		// Accept rejects every other binding, so SQLite pages past its first read.
		{"accept before cap", graph.NodeScope{}, notParam, 3, []string{"a/z.go::T.cfg", "b/z.go::cfg"},
			[]string{"a/f0.go::F#local:cfg@+1", "a/f1.go::F#local:cfg@+1", "a/f2.go::F#local:cfg@+1"}, true},
	}
	for _, tc := range cases {
		for readerName, reader := range map[string]graph.Reader{"sqlite": store, "memory": mem, "fallback": plainReader{mem}} {
			got, truncated, err := graph.FindNodesByNameBindingCappedContext(context.Background(), reader, "cfg", tc.scope, tc.filter, tc.limit)
			if err != nil {
				t.Fatalf("%s/%s: %v", tc.name, readerName, err)
			}
			var decls, bindings []string
			for _, n := range got {
				if graph.IsBindingKind(n.Kind) {
					bindings = append(bindings, n.ID)
				} else {
					if len(bindings) > 0 {
						t.Errorf("%s/%s: declaration %s after a binding", tc.name, readerName, n.ID)
					}
					decls = append(decls, n.ID)
				}
			}
			if tc.name == "fits" {
				if len(bindings) != 12 {
					t.Errorf("%s/%s: got %d bindings, want all 12", tc.name, readerName, len(bindings))
				}
				bindings = nil
			}
			if !reflect.DeepEqual(decls, tc.decls) || !reflect.DeepEqual(bindings, tc.bindings) || truncated != tc.truncated {
				t.Errorf("%s/%s: got decls %v bindings %v truncated %v; want %v %v %v",
					tc.name, readerName, decls, bindings, truncated, tc.decls, tc.bindings, tc.truncated)
			}
		}
	}
}

// plainReader hides every optional capability of the graph it wraps.
type plainReader struct{ graph.Reader }
