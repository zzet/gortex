package resolver

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// TestMethodsBelowAreAskedOncePerName: only a call that comes down to one
// method asks the layer below, and a name is asked once for all its calls.
func TestMethodsBelowAreAskedOncePerName(t *testing.T) {
	method := func(file, receiver, name string) *graph.Node {
		return &graph.Node{
			ID: file + "::" + receiver + "." + name, Name: name, Kind: graph.KindMethod,
			FilePath: file, Language: "go", Meta: map[string]any{"receiver": receiver},
		}
	}
	g := graph.New()
	caller := &graph.Node{ID: "mig/mig.go::Migrate", Name: "Migrate", Kind: graph.KindFunction, FilePath: "mig/mig.go", Language: "go"}
	for _, n := range []*graph.Node{
		caller, method("oauth/sync.go", "Source", "Sync"), method("oauth/sync.go", "Source", "Lone"),
		method("oauth/sync.go", "Source", "Run"), method("ldap/run.go", "Source", "Run"),
	} {
		g.AddNode(n)
	}
	r := New(g)
	asked := map[string]int{}
	r.SetLowerLayerMethodLookup(func(name string) []*graph.Node {
		asked[name]++
		switch name {
		case "Sync":
			return []*graph.Node{method("ldap/sync.go", "Source", "Sync"), method("oauth/sync.go", "Source", "Sync")}
		case "Lone": // the pass has read this one too, as context
			return []*graph.Node{method("oauth/sync.go", "Source", "Lone")}
		}
		return nil
	})
	want := map[string]string{
		"Sync": "unresolved::*.Sync", "Lone": "oauth/sync.go::Source.Lone", "Run": "unresolved::*.Run", "Gone": "unresolved::*.Gone",
	}
	for name, target := range want {
		for line := range 3 {
			e := &graph.Edge{From: caller.ID, To: "unresolved::*." + name, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: line + 1}
			r.resolveMethodCall(e, name, &ResolveStats{})
			if e.To != target {
				t.Errorf("%s leads to %s, want %s", name, e.To, target)
			}
		}
	}
	if len(asked) != 2 || asked["Sync"] != 1 || asked["Lone"] != 1 {
		t.Errorf("asked the layer below %v, want Sync and Lone once each", asked)
	}
}
