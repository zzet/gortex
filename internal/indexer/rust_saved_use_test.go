//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// rustUseRows lists what the Rust files of a store call, name and create.
func rustUseRows(g graph.Store) []string {
	var out []string
	for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences, graph.EdgeInstantiates} {
		for e := range g.EdgesByKind(kind) {
			if strings.HasSuffix(e.FilePath, ".rs") {
				out = append(out, fmt.Sprintf("%s:%d %s %s -> %s", e.FilePath, e.Line, kind, e.From, e.To))
			}
		}
	}
	slices.Sort(out)
	return out
}

// What a name in a file means can depend on another line of the file, or on files
// that are not saved with it. The links of a saved file are those of a new index.
func TestSavedRustFileLinksLikeANewIndex(t *testing.T) {
	const (
		config = "pub const LIMIT: u8 = 1;\n\npub struct Config {\n    pub size: u8,\n}\n"
		uses   = "use crate::low::{Config, LIMIT};\n\npub fn run() -> u8 {\n    let config = Config { size: LIMIT };\n    config.size\n}\n"
	)
	for _, tc := range []struct {
		name        string
		files, save map[string]string
		want        []string
	}{
		{"only the use line of a constant and a type changes", map[string]string{
			"app/src/lib.rs":  "pub mod low;\npub mod high;\npub mod call;\n",
			"app/src/low.rs":  config,
			"app/src/high.rs": config,
			"app/src/call.rs": uses,
		}, map[string]string{"app/src/call.rs": strings.Replace(uses, "crate::low", "crate::high", 1)},
			[]string{"app/src/high.rs::LIMIT", "app/src/high.rs::Config"}},
	} {
		for _, how := range []string{"together", "while off"} {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				files := unrelatedRustFiles()
				maps.Copy(files, tc.files)
				start := func(files map[string]string) *startWorkspace {
					return newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
				}
				w := start(files)
				now := w.saveRustSteps(t, files, []map[string]string{tc.save}, how)
				got := rustUseRows(w.store)
				require.Equal(t, rustUseRows(start(now).store), got, "a new index of the same files")
				for _, want := range tc.want {
					require.True(t, slices.ContainsFunc(got, func(row string) bool { return strings.HasSuffix(row, "-> "+want) }), "nothing leads to %s in\n%s", want, strings.Join(got, "\n"))
				}
			})
		}
	}
}
