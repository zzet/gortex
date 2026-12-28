package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestResolveMethodCall_GoReceiverHasTheTypeItsConstructorReturns(t *testing.T) {
	// Archive sorts first, so a guess by directory picks it.
	const types = "type Archive struct{}\nfunc (a *Archive) Load() {}\ntype StoreImpl struct{}\nfunc (s *StoreImpl) Load() {}\n"
	tests := []struct {
		name, constructor, call, want string
	}{
		{"pointer", "func NewStore() *StoreImpl { return nil }", "s := NewStore()", "StoreImpl"},
		{"with an error", "func NewStore() (*StoreImpl, error) { return nil, nil }", "s, _ := NewStore()", "StoreImpl"},
		{"named like its type", "func NewStoreImpl() *StoreImpl { return nil }", "s := NewStoreImpl()", "StoreImpl"},
		{"name suggests another type", "func NewArchive() *StoreImpl { return nil }", "s := NewArchive()", "StoreImpl"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := graph.New()
			for path, src := range map[string]string{
				"shop/types.go": "package shop\n" + types + tt.constructor + "\n",
				"shop/run.go":   "package shop\nfunc run() {\n" + tt.call + "\ns.Load()\n}\n",
			} {
				result, err := languages.NewGoExtractor().Extract(path, []byte(src))
				require.NoError(t, err)
				g.AddBatch(result.Nodes, result.Edges)
			}

			New(g).ResolveAll()

			var targets []string
			for _, e := range g.GetOutEdges("shop/run.go::run") {
				if e.Kind == graph.EdgeCalls && e.Line == 4 {
					targets = append(targets, e.To)
					assert.Equal(t, graph.OriginASTResolved, e.Origin)
				}
			}
			assert.Equal(t, []string{"shop/types.go::" + tt.want + ".Load"}, targets)
		})
	}
}

func TestGoConstructedType_NeedsAVisibleConstructor(t *testing.T) {
	tests := []struct {
		name, ctor, want string
		constructors     map[string]string // file → returned type
	}{
		{"same package", "NewStore", "Impl", map[string]string{"app/a.go": "Impl", "lib/a.go": "Other"}},
		{"imported package", "lib.NewStore", "Impl", map[string]string{"lib/a.go": "Impl", "far/a.go": "Other"}},
		{"package that isn't imported", "far.NewStore", "", map[string]string{"far/a.go": "Other"}},
		{"same name in another package only", "NewStore", "", map[string]string{"lib/a.go": "Impl"}},
		{"constructors that disagree", "lib.NewStore", "", map[string]string{"lib/a.go": "Impl", "lib/b.go": "Other"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := graph.New()
			for file, typ := range tt.constructors {
				id := file + "::NewStore"
				g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: "NewStore", FilePath: file, Language: "go"})
				g.AddEdge(&graph.Edge{From: id, To: "unresolved::" + typ, Kind: graph.EdgeReturns, FilePath: file, Meta: map[string]any{"position": 0}})
			}
			r := New(g)
			r.reachableDirsByFile = map[string]map[string]struct{}{"app/main.go": {"lib": {}}}

			got := r.goConstructedType(&graph.Edge{FilePath: "app/main.go", Meta: map[string]any{"receiver_ctor": tt.ctor}})

			assert.Equal(t, tt.want, got)
		})
	}
}
