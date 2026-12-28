package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A const declared in a block is visible inside a nested fn item in the
// same block; the innermost block's declaration wins, a parameter of the
// nested fn shadows it, and a sibling function's const is not visible.
// Reads owned by a block local never fall through to the crate-level
// const of the same name (no file-scope value-ref candidate).
func TestRustBlockLocalConstVisibleInNestedFn(t *testing.T) {
	src := `pub const STEP: u32 = 100;
pub fn outer() -> u32 {
    const STEP: u32 = 3;
    fn inner() -> u32 { STEP }
    inner()
}
pub fn own() -> u32 {
    const STEP: u32 = 5;
    fn inner() -> u32 { const STEP: u32 = 6; STEP }
    inner()
}
pub fn paramshadow() -> u32 {
    const STEP: u32 = 7;
    fn inner(STEP: u32) -> u32 { STEP }
    inner(STEP)
}
pub fn sibling() -> u32 {
    fn inner() -> u32 { STEP }
    inner()
}
`
	lineOf := func(decl string) int {
		idx := strings.Index(src, decl)
		require.Positive(t, idx, decl)
		return strings.Count(src[:idx], "\n") + 1
	}
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(src))
	require.NoError(t, err)

	locals := map[int]string{}
	var crateStep string
	for _, n := range result.Nodes {
		if n.Name != "STEP" || n.Kind != graph.KindConstant {
			continue
		}
		if n.Meta["rust_block_local"] == true {
			locals[n.StartLine] = n.ID
		} else {
			crateStep = n.ID
		}
	}
	require.NotEmpty(t, crateStep)
	outerStep := locals[lineOf("const STEP: u32 = 3;")]
	ownOuter := locals[lineOf("const STEP: u32 = 5;")]
	ownInner := locals[lineOf("const STEP: u32 = 6;")]
	paramStep := locals[lineOf("const STEP: u32 = 7;")]
	for name, id := range map[string]string{"outer(3)": outerStep, "own outer(5)": ownOuter, "own inner(6)": ownInner, "paramshadow(7)": paramStep} {
		require.NotEmpty(t, id, "block-local STEP %s is a declared node", name)
	}

	var crateReads, candidates int
	readsTo := map[string][]string{}
	for _, e := range result.Edges {
		if e.Kind != graph.EdgeReads {
			continue
		}
		switch {
		case e.To == "unresolved::valueref::STEP":
			candidates++
		case e.To == crateStep:
			crateReads++
		default:
			readsTo[e.To] = append(readsTo[e.To], e.From)
		}
	}

	// The nested fn's read belongs to the outer block's const, owned by
	// the nested fn rather than the enclosing function.
	require.NotEmpty(t, readsTo[outerStep], "nested fn read resolves to the enclosing block const")
	for _, from := range readsTo[outerStep] {
		require.NotEqual(t, "src/lib.rs::outer", from, "the read sits in the nested fn, not the outer body")
	}
	// The nested fn's own const shadows the enclosing block's.
	require.Len(t, readsTo[ownInner], 1, "innermost block const owns the nested read")
	require.Empty(t, readsTo[ownOuter], "the shadowed outer const has no reads")
	// A parameter named STEP shadows the block const inside the nested
	// fn; the call-site read in the enclosing body still reads it.
	require.Equal(t, []string{"src/lib.rs::paramshadow"}, readsTo[paramStep])
	// Only the sibling read (no enclosing const) remains a file-scope
	// candidate; the param-shadowed read emits none, so it can never
	// resolve to the crate const.
	require.Equal(t, 1, candidates, "candidate for the sibling read only")
	require.Zero(t, crateReads, "no read binds the crate STEP over a block local")
}
