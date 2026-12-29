//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRustGenericInherentMethodIsNotATraitOverride(t *testing.T) {
	for _, names := range [][2]string{{"a_trait", "z_inherent"}, {"z_trait", "a_inherent"}} {
		t.Run(names[0], func(t *testing.T) {
			const traitImpl = "use crate::Curve;\npub struct ConstantCurve<T>(T);\nimpl<T> Curve for ConstantCurve<T> { fn domain(&self) -> usize { 1 } }\n"
			const inherentImpl = "use crate::ConstantCurve;\nimpl<T> ConstantCurve<Vec<T>> { pub fn domain(&self) -> usize { 2 } }\n"
			lib := "mod " + names[0] + ";\nmod " + names[1] + ";\npub use " + names[0] + "::*;\npub trait Curve { fn domain(&self) -> usize; }\n"
			tr := "app/src/" + names[0] + ".rs"
			inh := "app/src/" + names[1] + ".rs"
			const libPath = "app/src/lib.rs"
			r := newLinkRepo(t, map[string]string{libPath: lib, tr: traitImpl, inh: inherentImpl})
			check := func(t *testing.T, stage string) {
				t.Helper()
				var from []string
				for e := range r.store.EdgesByKind(graph.EdgeOverrides) {
					target := r.store.GetNode(e.To)
					if target == nil || target.Name != "domain" || target.FilePath != "repo/"+libPath {
						continue
					}
					source := r.store.GetNode(e.From)
					if source != nil {
						require.Equal(t, "trait_override", e.Meta["rust_resolution"])
						require.NotContains(t, e.Meta, "rust_override_fallback")
						from = append(from, source.FilePath)
					}
				}
				require.Equal(t, []string{"repo/" + tr}, from, stage)
			}
			check(t, "fresh")
			r.save(map[string]string{libPath: strings.Replace(lib, "::*;", "::ConstantCurve;", 1)})
			check(t, "named re-export save")
			r.save(map[string]string{libPath: lib})
			check(t, "glob re-export save")
			r.save(map[string]string{inh: inherentImpl + "// edited\n"})
			check(t, "inherent save")
			r.save(map[string]string{tr: traitImpl + "// edited\n"})
			check(t, "trait save")
		})
	}
}

func TestRustOverrideInferenceRefusesUnboundTrait(t *testing.T) {
	const libPath = "app/src/lib.rs"
	r := newLinkRepo(t, map[string]string{libPath: `pub trait Curve { fn domain(&self); }
pub struct Worker;
impl external::Curve for Worker { fn domain(&self) {} }
pub trait Sub: Curve { fn domain(&self); }
`})
	// The type-level graph can resolve the same basename without proving which
	// trait was implemented. Neither that relation nor a supertrait relation
	// is evidence that the two same-named method declarations are overrides.
	const prefix = "repo/" + libPath + "::"
	r.requireEdge(prefix + "Worker -implements-> " + prefix + "Curve")
	r.requireEdge(prefix + "Sub -extends-> " + prefix + "Curve")
	var overrides []string
	for e := range r.store.EdgesByKind(graph.EdgeOverrides) {
		overrides = append(overrides, e.From+" -> "+e.To)
	}
	require.Equal(t, []string{prefix + "Worker.domain -> unresolved::Curve.domain"}, overrides)
}

func TestRustOverrideInferenceKeepsCrossCrateDeclaredMethod(t *testing.T) {
	const lib = "provider/src/lib.rs"
	const inner = "provider/src/inner.rs"
	const impl = "app/examples/run.rs"
	for _, tc := range []struct{ name, decl string }{{"direct", lib}, {"reexport", inner}} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"provider/Cargo.toml": "[package]\nname = 'provider'\nedition = '2021'\n",
				"app/Cargo.toml":      "[package]\nname = 'app'\nedition = '2021'\n[dependencies]\nprovider = { path = '../provider' }\n",
				tc.decl:               "pub trait Runner { fn run(&self); }\n",
				impl: `use provider::Runner;
struct Worker;
trait Debug { fn run(&self); }
impl Runner for Worker { fn run(&self) {} }
impl Debug for Worker { fn run(&self) {} }
impl Worker { fn run(&self) {} }
fn main() {}
`,
			}
			if tc.decl == inner {
				files[lib] = "mod inner; pub use inner::Runner;\n"
			}
			r := newLinkRepo(t, files)
			var sources []string
			for e := range r.store.EdgesByKind(graph.EdgeOverrides) {
				if e.To != "repo/"+tc.decl+"::Runner.run" {
					continue
				}
				require.Equal(t, graph.OriginASTInferred, e.Origin)
				require.Equal(t, "unresolved::Runner.run", e.Meta[graph.MetaRustOverrideFallback])
				m := r.store.GetNode(e.From)
				require.NotNil(t, m)
				raw, _ := m.Meta["rust_impl_trait"].(string)
				sources = append(sources, raw)
			}
			require.Equal(t, []string{"Runner"}, sources)
		})
	}
}

func TestRustOverrideInferenceRespectsSameNamedTraitsInDifferentModules(t *testing.T) {
	const lib = "app/src/lib.rs"
	for _, mod := range []string{"a", "b"} {
		t.Run(mod, func(t *testing.T) {
			r := newLinkRepo(t, map[string]string{
				lib:            "mod a; mod b; use " + mod + "::Run; struct X; impl Run for X { fn run(&self) {} }",
				"app/src/a.rs": "pub trait Run { fn run(&self); }",
				"app/src/b.rs": "pub trait Run { fn run(&self); }",
			})
			var targets []string
			for e := range r.store.EdgesByKind(graph.EdgeOverrides) {
				m := r.store.GetNode(e.From)
				if m != nil && m.FilePath == "repo/"+lib {
					targets = append(targets, e.To)
				}
			}
			require.Len(t, targets, 1)
			require.Contains(t, []string{"repo/app/src/" + mod + ".rs::Run.run", "unresolved::Run.run"}, targets[0], "must not guess the other module's trait")
		})
	}
}
