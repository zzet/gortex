package rustparams

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTypeTokens(t *testing.T) {
	parse := func(typ string) string {
		t.Helper()
		shape, ok := Parse("fn f(x: "+typ+")", false)
		require.True(t, ok)
		require.Equal(t, []string{typ}, shape.Types)
		return shape.Keys[0]
	}
	want := parse("Box<dyn Fn(T) -> Result<V, E>>")
	require.Equal(t, want, parse("Box<dyn Fn(T)->Result<V,/*reason*/ E>>"))
	require.NotEqual(t, want, parse("Box<dyn Fn(T)->Result<V, F>>"))
	require.NotEqual(t, parse(`Tag<{"a  b"}>`), parse(`Tag<{"a b"}>`))
}

func TestParse(t *testing.T) {
	const mapper = "Box<dyn Fn((T, U)) -> Result<V, E>>"
	for _, tc := range []struct {
		sig   string
		types []string
	}{
		{"fn empty()", nil},
		{"fn empty() {}", nil},
		{"pub(in crate::inner) fn run<'a>(&'a mut self, _: u8, (a, b): (T, U), mut f: " + mapper + ",) -> Result<V, E>", []string{"u8", "(T, U)", mapper}},
		{"fn run(self: Box<Self>, /* next */ input: PipelineData);", []string{"PipelineData"}},
	} {
		t.Run(tc.sig, func(t *testing.T) {
			got, ok := Parse(tc.sig, false)
			require.True(t, ok)
			require.Equal(t, tc.types, got.Types)
		})
	}
	for _, sig := range []string{"", "fn f(", "fn f(x: )", "fn f(x: T) ->", "fn f() {} fn g()", "fn f(); let x = 1;", "fn f(...)", "extern fn bad(..., x: i32)", "extern fn bad(..., ...)"} {
		t.Run(sig, func(t *testing.T) {
			_, ok := Parse(sig, false)
			require.False(t, ok)
		})
	}
}
