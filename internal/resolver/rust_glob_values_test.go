package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustStructLiteralGlobImports(t *testing.T) {
	const root = "demo/src/lib.rs"
	const child = "demo/src/child.rs"
	const model = "demo/src/model.rs"
	const other = "demo/src/other.rs"
	for _, tc := range []struct {
		name, extra                        string
		inlineFile, inlineScope, childFile string
	}{
		{"single glob", "", root, "", model},
		{"external test helper", "use proptest::prelude::*;", root, "", model},
		{"same declaration twice", "use crate::*;", root, "", ""},
		{"inactive competitor", "#[cfg(any())] use crate::other::*;", root, "", model},
		{"inactive named import", "#[cfg(not(all()))] use crate::other::Config;", root, "", model},
		{"inactive cfg_attr", "#[cfg_attr(all(), cfg(false))] use crate::other::*;", root, "", model},
		{"conditional competitor", `#[cfg(feature = "x")] use crate::other::*;`, "", "", ""},
		{"grouped competitors", "use crate::{other::*, model::*};", "", "", ""},
		{"named over competing globs", "use crate::other::*; use crate::model::Config;", model, "", model},
		{"named import wins", "use crate::other::Config;", other, "", other},
		{"local declaration wins", "struct Config { n: u32 }", root, "tests", child},
		{"unresolved named import", "use external::Config;", "", "", ""},
		{"competing glob", "use crate::other::*;", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{
				root: `mod child;
mod model;
mod other;
struct Config { n: u32 }
#[cfg(test)]
mod tests {
    use super::*;
    ` + tc.extra + `
    #[test] fn build() { let _ = Config { n: 1 }; }
}`,
				child: `use crate::model::*;
` + tc.extra + `
fn build() { let _ = Config { n: 2 }; }`,
				model: `pub struct Config { pub n: u32 }`,
				other: `pub struct Config { pub n: u32 }`,
			})
			New(g).ResolveAll()
			for _, want := range []struct{ caller, file, scope string }{
				{root, tc.inlineFile, tc.inlineScope},
				{child, tc.childFile, ""},
			} {
				e := storedOutEdge(t, g, want.caller+"::build", graph.EdgeInstantiates)
				if want.file == "" {
					require.Equal(t, "Config", graph.UnresolvedName(e.To), "%s credited %s", e.From, e.To)
					continue
				}
				target := g.GetNode(e.To)
				require.NotNil(t, target, "%s did not resolve: %s", e.From, e.To)
				require.Equal(t, "Config", target.Name)
				require.Equal(t, want.file, target.FilePath, e.From)
				scope, _ := target.Meta["scope_mod"].(string)
				require.Equal(t, want.scope, scope, e.From)
			}
		})
	}
}

func TestRustStructLiteralGlobScopes(t *testing.T) {
	const root = "demo/src/lib.rs"
	const model = "demo/src/model.rs"
	const other = "demo/src/other.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		root: `mod model;
mod other;
mod tests {
    use rstest::*;
    #[cfg(feature = "x")] use crate::model::*;
    fn conditional() { let _ = Config { n: 1 }; }
    fn inner() { use crate::other::*; let _ = Config { n: 2 }; }
    fn fallthrough() { use proptest::prelude::*; let _ = Config { n: 3 }; }
    fn ambiguous() { use crate::{model::*, other::*}; let _ = Config { n: 4 }; }
    fn named() { use crate::other::Config; use rstest::*; let _ = Config { n: 5 }; }
    mod nested {
        fn isolated() { let _ = Config { n: 6 }; }
    }
}
mod grouped {
    use crate::model as defs;
    use {defs::*, proptest::prelude::*};
    fn build() { let _ = Config { n: 7 }; }
}
mod disabled {
    #[cfg(false)] use crate::model::*;
    fn no_source() { let _ = Config { n: 8 }; }
}`,
		model: `pub struct Config { pub n: u32 }`,
		other: `pub struct Config { pub n: u32 }`,
	})
	New(g).ResolveAll()
	for _, name := range []string{"conditional", "fallthrough", "build"} {
		requireEdge(t, g, root+"::"+name, model+"::Config", graph.EdgeInstantiates, name)
	}
	for _, name := range []string{"inner", "named"} {
		requireEdge(t, g, root+"::"+name, other+"::Config", graph.EdgeInstantiates, name)
	}
	for _, name := range []string{"ambiguous", "isolated", "no_source"} {
		e := storedOutEdge(t, g, root+"::"+name, graph.EdgeInstantiates)
		require.Equal(t, "Config", graph.UnresolvedName(e.To), "%s credited %s", name, e.To)
	}
}

func TestRustPrimitiveConstantsSkipValueLookup(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		file: `const LIMIT: u32 = 8;
struct MAX;
struct EPSILON;
fn bounds() { let _ = (u32::MAX, usize::MAX, f64::EPSILON, crate::LIMIT); }`,
	})
	New(g).ResolveAll()
	var refs []string
	for _, e := range g.GetOutEdges(file + "::bounds") {
		if e.Kind == graph.EdgeReferences && e.Meta["via"] != fnValueCandidateVia {
			refs = append(refs, e.To)
		}
	}
	require.Equal(t, []string{file + "::LIMIT"}, refs)
}
