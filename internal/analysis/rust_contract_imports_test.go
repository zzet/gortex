package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/parser/rustparams"
)

func TestRustContractImportScope(t *testing.T) {
	file, err := languages.NewRustExtractor().Extract("lib.rs", []byte(`
use policy::{self as p, CaseRef as View};
#[cfg(feature = "a")] use first::Choice;
#[cfg(not(feature = "a"))] use second::Choice;
use extra::*;
#[cfg(feature = "a")] use policy::Local;
#[cfg(not(feature = "a"))] type Local = u32;

fn free(x: View, y: p::CaseRef, z: Choice, local: Local, hidden: Hidden) {}
mod nested {
    use another::{Hidden, View};
    fn inner(x: View) {}
}
struct Book<T>(T);
impl<View> Book<View> { fn check(&self, x: View) {} }
`))
	require.NoError(t, err)
	g := graph.New()
	for _, n := range file.Nodes {
		g.AddNode(n)
	}
	for _, edge := range file.Edges {
		g.AddEdge(edge)
	}
	cache := rustImportCache{}
	check := func(id, expected string) {
		t.Helper()
		n := g.GetNode("lib.rs::" + id)
		require.NotNil(t, n)
		got, ok := rustparams.ParseWithImports(n.Meta["signature"].(string), false, rustContractImports(g, n, cache))
		require.True(t, ok)
		want, ok := rustparams.Parse(expected, false)
		require.True(t, ok)
		require.Equal(t, want.Keys, got.Keys)
	}
	check("free", "fn free(x: policy::CaseRef, y: policy::CaseRef, z: Choice, local: Local, hidden: Hidden)")
	check("inner", "fn inner(x: View)")
	check("Book<View>.check", "fn check(x: View)")
	check("free", "fn free(x: policy::CaseRef, y: policy::CaseRef, z: Choice, local: Local, hidden: Hidden)")
}
