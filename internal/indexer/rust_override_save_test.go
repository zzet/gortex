//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

const rustOverrideTraits = `pub mod shapes;

pub trait Named {
    fn name(&self) -> i32;
}

pub struct Dot;

impl std::fmt::Display for Dot {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        Ok(())
    }
}

pub trait Curve: Named {
    fn domain(&self) -> i32;
}
`

func rustOverrideFiles(traits string) map[string]string {
	files := unrelatedRustFiles()
	files["app/src/lib.rs"] = traits
	files["app/src/shapes/mod.rs"] = "pub mod imp;\npub mod types;\n"
	files["app/src/shapes/types.rs"] = "pub struct Segment;\n"
	files["app/src/shapes/imp.rs"] = `use super::types::Segment;
use crate::{Curve, Named};

impl Named for Segment {
    fn name(&self) -> i32 {
        1
    }
}

// Its trait is not in the workspace, so the link stays open.
impl std::fmt::Display for Segment {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        Ok(())
    }
}

impl Curve for Segment {
    fn domain(&self) -> i32 {
        2
    }
}

impl crate::Curve for Vec<i32> {
    fn domain(&self) -> i32 {
        3
    }
}
`
	return files
}

// rustOverrideLinks lists the overrides links, open ones too, with all they carry
// except the marks of a resolve that found nothing: a bound link can still have
// them after a new index, and loses them when its own file is saved.
func rustOverrideLinks(g graph.Store) []string {
	var out []string
	for e := range g.EdgesByKind(graph.EdgeOverrides) {
		meta := maps.Clone(e.Meta)
		delete(meta, graph.EdgeMetaResolveTerminal)
		delete(meta, graph.EdgeMetaResolveTerminalReason)
		out = append(out, fmt.Sprintf("%s:%d %s origin=%q confidence=%v %s %v", e.From, e.Line, e.To, e.Origin, e.Confidence, e.ConfidenceLabel, meta))
	}
	slices.Sort(out)
	return out
}

// The impl blocks are in another file than the types and the traits. After each
// save of the traits' file the links are those of a new index.
func TestRustTraitSaveKeepsOverridesOfOtherFiles(t *testing.T) {
	for _, tc := range []struct{ name, old, new string }{
		{"method of the open links added", "fn name(&self) -> i32;", "fn name(&self) -> i32;\n    fn fmt(&self) {}"},
		{"comment", "pub mod shapes;", "// note\npub mod shapes;"},
		{"method added", "fn name(&self) -> i32;", "fn name(&self) -> i32;\n    fn more(&self) {}"},
		{"signature changed", "fn domain(&self) -> i32;", "fn domain(&self) -> i64;"},
		{"method renamed", "fn domain(&self)", "fn range(&self)"},
		{"method removed", "    fn domain(&self) -> i32;\n", ""},
		{"method moved to another trait", "    fn domain(&self) -> i32;\n}\n", "}\n\npub trait Other {\n    fn domain(&self) -> i32;\n}\n"},
		{"supertrait removed", "Curve: Named", "Curve"},
		{"trait renamed", "trait Curve", "trait Line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStartWorkspace(t, rustOverrideFiles(rustOverrideTraits), languages.NewRustExtractor())
			before := rustOverrideLinks(w.store)
			require.Len(t, before, 5)
			require.Equal(t, 2, strings.Count(strings.Join(before, "\n"), graph.UnresolvedMarker+"Display.fmt "))
			require.Equal(t, 2, strings.Count(strings.Join(before, "\n"), graph.UnresolvedMarker))
			source := strings.Replace(rustOverrideTraits, tc.old, tc.new, 1)
			require.NotEqual(t, rustOverrideTraits, source)
			path := filepath.Join(w.repos[0].Path, "src", "lib.rs")
			bumpMtime(t, path, source)
			_, err := w.mi.IncrementalReindexRepo("app", []string{path})
			require.NoError(t, err)
			require.Equal(t, rustOverrideLinks(newStartWorkspace(t, rustOverrideFiles(source), languages.NewRustExtractor()).store),
				rustOverrideLinks(w.store), "a new index of the same files")

			bumpMtime(t, path, rustOverrideTraits)
			_, err = w.mi.IncrementalReindexRepo("app", []string{path})
			require.NoError(t, err)
			require.Equal(t, before, rustOverrideLinks(w.store), "the first text again")
		})
	}
}

func TestRustOverridesFollowOtherSaves(t *testing.T) {
	for _, tc := range []struct {
		name string
		save func(t *testing.T, w *startWorkspace, traits, impls string)
	}{
		{"impl file saved with the traits", func(t *testing.T, w *startWorkspace, traits, impls string) {
			files := rustOverrideFiles(rustOverrideTraits)
			bumpMtime(t, traits, strings.Replace(rustOverrideTraits, "fn name", "fn more(&self) {}\n    fn name", 1))
			bumpMtime(t, impls, "// note\n"+files["app/src/shapes/imp.rs"])
			_, err := w.mi.IncrementalReindexRepo("app", []string{traits, impls})
			require.NoError(t, err)
			bumpMtime(t, traits, rustOverrideTraits)
			bumpMtime(t, impls, files["app/src/shapes/imp.rs"])
			_, err = w.mi.IncrementalReindexRepo("app", []string{traits, impls})
			require.NoError(t, err)
		}},
		{"traits' file deleted and restored", func(t *testing.T, w *startWorkspace, traits, _ string) {
			require.NoError(t, os.Remove(traits))
			_, err := w.mi.IncrementalReindexRepo("app", []string{traits})
			require.NoError(t, err)
			gone := rustOverrideLinks(w.store)
			require.Len(t, gone, 4)
			for _, link := range gone {
				require.Contains(t, link, graph.UnresolvedMarker)
			}
			bumpMtime(t, traits, rustOverrideTraits)
			_, err = w.mi.IncrementalReindexRepo("app", []string{traits})
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStartWorkspace(t, rustOverrideFiles(rustOverrideTraits), languages.NewRustExtractor())
			before := rustOverrideLinks(w.store)
			src := filepath.Join(w.repos[0].Path, "src")
			tc.save(t, w, filepath.Join(src, "lib.rs"), filepath.Join(src, "shapes", "imp.rs"))
			require.Equal(t, before, rustOverrideLinks(w.store))
		})
	}
}
