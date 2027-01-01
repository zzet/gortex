package resolver

import (
	"fmt"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// setMethodsBelow makes find the lookup. As in a build, a name's list carries no
// language and no receiver.
func setMethodsBelow(r *Resolver, find func(name string) []*graph.Node) (read func() int) {
	full, rows := map[string]*graph.Node{}, 0
	r.SetLowerLayerMethodLookup(func(name string) []*graph.Node {
		var found []*graph.Node
		for _, n := range find(name) {
			full[n.ID] = n
			found = append(found, &graph.Node{ID: n.ID, Name: n.Name, Kind: n.Kind, FilePath: n.FilePath})
		}
		return found
	}, func(ids []string) []*graph.Node {
		rows += len(ids)
		var found []*graph.Node
		for _, id := range ids {
			found = append(found, full[id])
		}
		return found
	})
	return func() int { return rows }
}

// TestMethodsBelowBeyondTheLimit: a name has more methods in the layer below
// than the pass reads in full. Those that can change a call's target still
// count, and only they are read. So a call stays with the method that the pass
// has read, its first one, only if it does with the whole tree in the graph.
func TestMethodsBelowBeyondTheLimit(t *testing.T) {
	method := func(file, receiver string) *graph.Node {
		return &graph.Node{
			ID: file + "::" + receiver + ".Write", Name: "Write", Kind: graph.KindMethod,
			FilePath: file, Language: "go", Meta: map[string]any{"receiver": receiver},
		}
	}
	var crowd []*graph.Node
	for i := range 2 * lowerLayerMethodLimit {
		crowd = append(crowd, method(fmt.Sprintf("aaa/%d.go", i), fmt.Sprintf("Crowd%dWriter", i)))
	}
	read, other := method("old/writer.go", "Writer"), method("new/writer.go", "Writer")
	near, lone := method("near/file.go", "File"), method("lone/pipe.go", "Pipe")
	for _, tc := range []struct {
		name, receiver string
		pass, below    []*graph.Node
		reachable      []string
		rows           int
		stays          bool
	}{
		{name: "a second type of the receiver's name", receiver: "Writer", pass: []*graph.Node{read, near}, below: []*graph.Node{other}, rows: 1},
		{name: "only one type of that name", receiver: "Writer", pass: []*graph.Node{read, near}, stays: true},
		{name: "a second method that the caller can reach", pass: []*graph.Node{near}, below: []*graph.Node{lone}, reachable: []string{"near", "lone"}, rows: 1},
		{name: "a second method that it can't reach", pass: []*graph.Node{near}, below: []*graph.Node{lone}, reachable: []string{"near"}, stays: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := &graph.Node{ID: "app/app.go::Use", Name: "Use", Kind: graph.KindFunction, FilePath: "app/app.go", Language: "go"}
			resolver := func(nodes ...[]*graph.Node) *Resolver {
				g := graph.New()
				g.AddNode(caller)
				for _, n := range slices.Concat(nodes...) {
					g.AddNode(n)
				}
				r := New(g)
				r.reachableDirsByFile = map[string]map[string]struct{}{caller.FilePath: {"app": {}}}
				for _, dir := range tc.reachable {
					r.reachableDirsByFile[caller.FilePath][dir] = struct{}{}
				}
				return r
			}
			target := func(r *Resolver, line int) string {
				e := &graph.Edge{From: caller.ID, To: "unresolved::*.Write", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: line, Meta: map[string]any{}}
				if tc.receiver != "" {
					e.Meta["receiver_type"] = tc.receiver
				}
				r.resolveMethodCall(e, "Write", &ResolveStats{})
				return e.To
			}
			if got := target(resolver(tc.pass, tc.below, crowd), 1); (got == tc.pass[0].ID) != tc.stays {
				t.Errorf("with the whole tree the call leads to %s", got)
			}
			r := resolver(tc.pass)
			rows := setMethodsBelow(r, func(string) []*graph.Node { return slices.Concat(crowd, tc.below) })
			for line := range 3 {
				if got := target(r, line+1); (got == tc.pass[0].ID) != tc.stays {
					t.Errorf("the call leads to %s", got)
				}
			}
			if got := rows(); got != lowerLayerMethodLimit+tc.rows {
				t.Errorf("read %d methods in full, want %d", got, lowerLayerMethodLimit+tc.rows)
			}
			if n := r.methodBelow("unresolved::*.Write", crowd[len(crowd)-1].ID); n == nil || n.Language != "go" {
				t.Errorf("a method beyond the limit isn't found by its ID: %v", n)
			}
		})
	}
}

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
	setMethodsBelow(r, func(name string) []*graph.Node {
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
