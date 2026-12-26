package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestGoExtractor_ReceiverConstructor(t *testing.T) {
	tests := []struct {
		name, body string
		want       any
	}{
		{"function of the package", "x := NewStore(); x.Load()", "NewStore"},
		{"function of an imported package", "x := lib.NewStore(); x.Load()", "lib.NewStore"},
		{"first of two results", "x, err := NewStore(); x.Load(); _ = err", "NewStore"},
		{"second of two results", "var x Store; s, x := NewStore(); x.Load(); _ = s", nil},
		{"first of two constructors", "x, y := NewStore(), NewIndex(); x.Load(); _ = y", "NewStore"},
		{"second of two constructors", "y, x := NewIndex(), NewStore(); x.Load(); _ = y", "NewStore"},
		{"method called like a constructor", "x := factory.NewStore(); x.Load()", nil},
		{"composite literal", "x := &Store{}; x.Load()", nil},
		{"declared type", "x := NewStore(); { var x Store; x.Load() }", nil},
		{"parameter", "param.Load(); func() { param := NewStore(); _ = param }()", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "package p\n\nimport \"example.com/shop/lib\"\n\nfunc run(factory *Factory, param *Store) {\n" + tt.body + "\n}\n"
			result, err := NewGoExtractor().Extract("p/file.go", []byte(src))
			require.NoError(t, err)
			var call *graph.Edge
			for _, e := range result.Edges {
				if e.Kind == graph.EdgeCalls && e.To == "unresolved::*.Load" {
					call = e
				}
			}
			require.NotNil(t, call)
			assert.Equal(t, "Store", call.Meta["receiver_type"])
			assert.Equal(t, tt.want, call.Meta["receiver_ctor"])
		})
	}
}
