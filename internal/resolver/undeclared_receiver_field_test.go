package resolver

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// A Go field reference that names its receiver type is not given to another
// type's field or method while its file can't name such a type. With a type of
// that name in reach the fallbacks work as before, because the field can come
// from an embedded struct or through an alias.
func TestFieldReferenceNeedsItsReceiverTypeDeclared(t *testing.T) {
	const (
		open  = "unresolved::*.Size"
		crate = "src/crate.go::Crate.Size"
		moved = "src/moved.go::Box.Size"
	)
	member := func(kind graph.NodeKind, id, file, receiver string) *graph.Node {
		return &graph.Node{ID: id, Name: "Size", Kind: kind, FilePath: file, Language: "go", Meta: map[string]any{"receiver": receiver}}
	}
	box := func(file string) *graph.Node {
		return &graph.Node{ID: file + "::Box", Name: "Box", Kind: graph.KindType, FilePath: file, Language: "go"}
	}
	constructor := func(result string) *graph.Node {
		return &graph.Node{ID: "src/new.go::NewBox", Name: "NewBox", Kind: graph.KindFunction, FilePath: "src/new.go", Language: "go", Meta: map[string]any{"signature": "func NewBox(size func() int) " + result}}
	}
	const inLib = "lib/box.go::Box.Size"
	libField := member(graph.KindField, inLib, "lib/box.go", "Box")
	factory := constructor("*lib.Box")
	factory.ID, factory.FilePath = "factory/new.go::NewBox", "factory/new.go"
	maker := constructor("")
	maker.ID, maker.Kind, maker.FilePath = "etc/maker.go::Maker.NewBox", graph.KindMethod, "etc/maker.go"
	maker.Meta = map[string]any{"signature": "func (m *Maker) NewBox() (*lib.Box, error)", "receiver": "Maker"}
	hoop := member(graph.KindField, "src/hoop.go::Hoop.Size", "src/hoop.go", "Hoop")
	ring := member(graph.KindMethod, "src/ring.go::Ring.Size", "src/ring.go", "Ring")
	for _, tc := range []struct {
		name     string
		from     string // src/use.go::use unless set
		file     string
		receiver string
		reach    []string // the folders that the file imports, with its own
		nodes    []*graph.Node
		want     string
	}{
		{name: "one other field", receiver: "Box", want: open},
		{name: "two other fields and a method", receiver: "Box", nodes: []*graph.Node{hoop, ring}, want: open},
		{name: "in a method of the other type", receiver: "Box", from: "src/use.go::Crate.Holds", want: open},
		{name: "from another package", receiver: "Box", from: "app/app.go::Run", file: "app/app.go", nodes: []*graph.Node{ring}, want: open},
		{name: "constructor of the missing type", receiver: "Box", nodes: []*graph.Node{constructor("(*Box, *zap.Logger)")}, want: open},
		{name: "constructor with named results", receiver: "Box", nodes: []*graph.Node{constructor("(box *Box[int], err error)")}, want: open},
		{name: "constructor of another type", receiver: "Box", nodes: []*graph.Node{constructor("*box")}, want: crate},
		{name: "type in a package that isn't imported", receiver: "Box", reach: []string{"src"}, nodes: []*graph.Node{box("lib/box.go"), ring}, want: open},
		{name: "field of a type that isn't imported", receiver: "Box", reach: []string{"src"}, nodes: []*graph.Node{box("lib/box.go"), libField}, want: open},
		{name: "method of a type that isn't imported", receiver: "Box", reach: []string{"src"},
			nodes: []*graph.Node{box("lib/box.go"), member(graph.KindMethod, inLib, "lib/box.go", "Box")}, want: open},
		{name: "result of an imported function", receiver: "Box", reach: []string{"src", "factory"}, nodes: []*graph.Node{box("lib/box.go"), libField, factory}, want: inLib},
		{name: "result of a method", receiver: "Box", reach: []string{"src"}, nodes: []*graph.Node{box("lib/box.go"), libField, maker}, want: inLib},
		{name: "a function that isn't imported", receiver: "Box", reach: []string{"src"}, nodes: []*graph.Node{box("lib/box.go"), libField, factory}, want: open},
		{name: "result of a method that isn't imported", receiver: "Box", reach: []string{"src"},
			nodes: []*graph.Node{box("lib/box.go"), libField, {ID: "lib/maker.go::Maker.NewBox", Name: "NewBox", Kind: graph.KindMethod, FilePath: "lib/maker.go", Language: "go",
				Meta: map[string]any{"signature": "func (m *Maker) NewBox() *Box", "receiver": "Maker"}}}, want: inLib},
		{name: "result of a method of the package", receiver: "Box", reach: []string{"src"},
			nodes: []*graph.Node{libField, {ID: "src/maker.go::Maker.NewBox", Name: "NewBox", Kind: graph.KindMethod, FilePath: "src/maker.go", Language: "go",
				Meta: map[string]any{"signature": "func (m *Maker) NewBox() *Box", "receiver": "Maker"}}}, want: open},
		{name: "a type of the same name for one that isn't imported", receiver: "Box", reach: []string{"src", "alias"},
			nodes: []*graph.Node{box("alias/box.go"), box("lib/box.go"), libField}, want: inLib},
		{name: "one import isn't clear", receiver: "Box", reach: []string{"src", unclearImport}, nodes: []*graph.Node{box("lib/box.go"), libField}, want: inLib},
		{name: "field of a type elsewhere, imports not known", receiver: "Box", nodes: []*graph.Node{box("lib/box.go"), libField}, want: inLib},
		{name: "type in an imported package", receiver: "Box", reach: []string{"src", "lib"}, nodes: []*graph.Node{box("lib/box.go")}, want: crate},
		{name: "imports not known", receiver: "Box", nodes: []*graph.Node{box("lib/box.go")}, want: crate},
		{name: "type in the package", receiver: "Box", reach: []string{"src"}, nodes: []*graph.Node{box("src/box.go")}, want: crate},
		{name: "field of the type", receiver: "Box", nodes: []*graph.Node{box("src/moved.go"), member(graph.KindField, moved, "src/moved.go", "Box")}, want: moved},
		{name: "receiver type not known", want: crate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddBatch(append([]*graph.Node{
				{ID: "src/use.go::use", Name: "use", Kind: graph.KindFunction, FilePath: "src/use.go", Language: "go"},
				{ID: "src/use.go::Crate.Holds", Name: "Holds", Kind: graph.KindMethod, FilePath: "src/use.go", Language: "go", Meta: map[string]any{"receiver": "Crate"}},
				{ID: "app/app.go::Run", Name: "Run", Kind: graph.KindFunction, FilePath: "app/app.go", Language: "go"},
				member(graph.KindField, crate, "src/crate.go", "Crate"),
			}, tc.nodes...), nil)
			edge := &graph.Edge{From: "src/use.go::use", To: open, Kind: graph.EdgeReads, FilePath: "src/use.go", Line: 3}
			if tc.from != "" {
				edge.From = tc.from
			}
			if tc.file != "" {
				edge.FilePath = tc.file
			}
			if tc.receiver != "" {
				edge.Meta = map[string]any{"receiver_type": tc.receiver}
			}
			g.AddEdge(edge)
			r := New(g)
			if tc.reach != nil {
				dirs := make(map[string]struct{})
				for _, dir := range tc.reach {
					dirs[dir] = struct{}{}
				}
				r.reachableDirsByFile = map[string]map[string]struct{}{edge.FilePath: dirs}
			}
			stats := &ResolveStats{}
			r.resolveEdge(edge, stats)
			if edge.To != tc.want || edge.Kind != graph.EdgeReads {
				t.Fatalf("%s to %q, want reads to %q", edge.Kind, edge.To, tc.want)
			}
			if waits := tc.want == open; waits != (stats.Unresolved == 1) || waits == (stats.Resolved == 1) {
				t.Fatalf("resolved=%d unresolved=%d", stats.Resolved, stats.Unresolved)
			}
		})
	}
}

func TestMarkGoImport(t *testing.T) {
	r := New(graph.New())
	r.SetGoModules(map[string]string{"repo": "example.test/shapes/v2"})
	file := []graph.FileNodeIdentity{{}}
	r.dirIndex = map[string][]graph.FileNodeIdentity{"repo/api/core/v1": file, "repo/config": file, "repo/internal/config": file}
	for _, tc := range []struct{ target, guess, want string }{
		{"unresolved::import::example.test/shapes/v2/api/core/v1", "repo/api/apps/v1", "=repo/api/core/v1"},
		{"unresolved::import::example.test/shapes/v2/internal/config", "repo/config", "=repo/internal/config"},
		{"unresolved::import::example.test/shapes/v2", "", "=repo"},
		{"external::example.test/shapes/v2/later", "", "=repo/later"},
		{"unresolved::import::example.test/shapes/v2/tools/run", "repo/cmd/run", unclearImport},
		{"unresolved::import::k8s.io/api/core/v1", "repo/staging/k8s.io/api/apps/v1", unclearImport},
		{"unresolved::import::example.org/config", "repo/config", ""},
		{"unresolved::import::example.org/other", "", ""},
		{"unresolved::import::log", "repo/internal/log", ""},
		{"external::fmt", "", ""},
		{"repo/api/core/v1/types.go", "repo/api/core/v1", ""},
	} {
		for name, want := range map[string]string{"repo/use.go": tc.want, "repo/use.py": ""} {
			marks := map[string]struct{}{}
			r.markGoImport(marks, name, tc.target, tc.guess)
			if _, ok := marks[want]; ok != (want != "") || len(marks) > 1 || want == "" && len(marks) != 0 {
				t.Errorf("%s imports %s, guessed %q: %v, want %q", name, tc.target, tc.guess, marks, want)
			}
		}
	}
}
