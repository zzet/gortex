package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

// addTypedMethod adds <file>::<recv>.<name> with its file node.
func addTypedMethod(g *graph.Graph, file, lang, recv, name string) string {
	if g.GetNode(file) == nil {
		g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: file, FilePath: file, Language: lang})
	}
	id := file + "::" + recv + "." + name
	g.AddNode(&graph.Node{
		ID: id, Kind: graph.KindMethod, Name: name, FilePath: file,
		StartLine: 1, EndLine: 3, Language: lang,
		Meta: map[string]any{"receiver": recv},
	})
	g.AddEdge(&graph.Edge{From: file, To: id, Kind: graph.EdgeDefines, FilePath: file})
	return id
}

// TestResolveMethodCall_SameDirectoryTypedReceiver covers a receiver typed by
// class name when sibling files of one directory declare a class of that name.
func TestResolveMethodCall_SameDirectoryTypedReceiver(t *testing.T) {
	cases := []struct {
		name       string
		lang       string
		files      []string // files declaring <recv>.helper, in insertion order
		callerFile string
		callerFunc bool   // caller is a module function, not a State method
		self       bool   // the call's receiver is self/cls (receiver_self)
		want       string // "" = stays unresolved
	}{
		{
			name:       "python self call binds to its own file",
			lang:       "python",
			files:      []string{"svc/alpha.py", "svc/beta.py", "svc/gamma.py"},
			callerFile: "svc/beta.py",
			self:       true,
			want:       "svc/beta.py::State.helper",
		},
		{
			// `def merge(self, other: beta.State): other.helper()` in a
			// zeta.py State method: the receiver is not self, so the
			// caller's own class must not win.
			name:       "python typed non-self call inside a same-named class is ambiguous",
			lang:       "python",
			files:      []string{"svc/beta.py", "svc/zeta.py"},
			callerFile: "svc/zeta.py",
			want:       "",
		},
		{
			name:       "python typed call with several sibling classes is ambiguous",
			lang:       "python",
			files:      []string{"svc/alpha.py", "svc/beta.py"},
			callerFile: "svc/main.py",
			want:       "",
		},
		{
			// `def use(x: beta.State)` in zeta.py, which defines its own
			// State: the annotation reaches the resolver as bare `State`,
			// so the caller's own file must not win.
			name:       "python typed call from a module function is ambiguous with its own class",
			lang:       "python",
			files:      []string{"svc/beta.py", "svc/zeta.py"},
			callerFile: "svc/zeta.py",
			callerFunc: true,
			want:       "",
		},
		{
			// A stub and its implementation are one module, so the
			// call still binds rather than counting two declarations.
			name:       "python stub and implementation count as one module",
			lang:       "python",
			files:      []string{"svc/state.py", "svc/state.pyi"},
			callerFile: "svc/use.py",
			want:       "svc/state.py::State.helper",
		},
		{
			name:       "python stub pair plus a sibling module is ambiguous",
			lang:       "python",
			files:      []string{"svc/state.pyi", "svc/state.py", "svc/other.py"},
			callerFile: "svc/use.py",
			want:       "",
		},
		{
			name:       "typescript keeps the first match",
			lang:       "typescript",
			files:      []string{"src/a.ts", "src/b.ts"},
			callerFile: "src/main.ts",
			want:       "src/a.ts::State.helper",
		},
		{
			name:       "go build-tag variants keep the first match",
			lang:       "go",
			files:      []string{"pkg/state_linux.go", "pkg/state_windows.go"},
			callerFile: "pkg/main.go",
			want:       "pkg/state_linux.go::State.helper",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			for _, f := range tc.files {
				addTypedMethod(g, f, tc.lang, "State", "helper")
			}
			var callerID string
			if tc.callerFunc {
				callerID = tc.callerFile + "::use"
				g.AddNode(&graph.Node{
					ID: callerID, Kind: graph.KindFunction, Name: "use", FilePath: tc.callerFile,
					StartLine: 5, EndLine: 6, Language: tc.lang,
				})
				g.AddEdge(&graph.Edge{From: tc.callerFile, To: callerID, Kind: graph.EdgeDefines, FilePath: tc.callerFile})
			} else {
				callerID = addTypedMethod(g, tc.callerFile, tc.lang, "State", "run")
			}
			const placeholder = "unresolved::*.helper"
			call := &graph.Edge{
				From: callerID, To: placeholder, Kind: graph.EdgeCalls,
				FilePath: tc.callerFile, Line: 2,
				Meta: map[string]any{"receiver_type": "State"},
			}
			if tc.self {
				call.Meta["receiver_self"] = true
			}
			g.AddEdge(call)

			New(g).ResolveAll()

			if tc.want == "" {
				assert.Equal(t, placeholder, call.To)
			} else {
				assert.Equal(t, tc.want, call.To)
			}
		})
	}
}

// TestEdgeShapeSeparatesSelfReceiver: the incremental skip set must not treat
// a self call as a carry-over of an unresolved annotation-typed call of the
// same name from the same caller, since Pass 1 resolves the two differently.
func TestEdgeShapeSeparatesSelfReceiver(t *testing.T) {
	r := New(graph.New())
	self := &graph.Edge{From: "svc/zeta.py::State.merge", To: "unresolved::*.helper", Kind: graph.EdgeCalls,
		Meta: map[string]any{"receiver_type": "State", "receiver_self": true}}
	other := &graph.Edge{From: self.From, To: self.To, Kind: self.Kind,
		Meta: map[string]any{"receiver_type": "State"}}
	assert.NotEqual(t, r.edgeShape(self), r.edgeShape(other))
}
