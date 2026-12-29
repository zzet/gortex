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
					if target == nil || target.Name != "domain" {
						continue
					}
					source := r.store.GetNode(e.From)
					if source != nil {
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
