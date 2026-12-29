//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A deleted file declares a field on the way to a receiver, and the method and its file stay. The
// line of the call must not put its old link back, also if the caller's file keeps other links. A
// call on a field that the caller's own type declares keeps its link.
func TestRustCallsThroughAFieldOfADeletedFile(t *testing.T) {
	const cell = "pub struct Cell { pub fg: crate::color::Color }\n"
	files := map[string]string{
		"app/src/lib.rs":   "pub mod cell;\npub mod color;\npub mod user;\n",
		"app/src/cell.rs":  cell,
		"app/src/color.rs": "pub struct Color(pub u8);\nimpl Color {\n    pub fn turn(&self) {}\n}\n",
		"app/src/user.rs": "use crate::cell::Cell;\nuse crate::color::Color;\npub struct App { pub cell: Cell, pub own: Color }\nimpl App {\n    pub fn go(&self, cell: Cell) {\n" +
			"        cell.fg.turn();\n        self.cell.fg.turn();\n        self.own.turn();\n        plain();\n    }\n}\npub fn plain() {}\npub struct Change;\nimpl Change {\n    pub fn turn(&self) {}\n}\n",
	}
	const turn, plain = "app/src/color.rs::Color.turn", "app/src/user.rs::plain"
	calls := func(store graph.Store) map[int]string {
		byLine := make(map[int]string)
		for _, e := range store.GetOutEdges("app/src/user.rs::App.go") {
			if e.Kind == graph.EdgeCalls && (strings.HasSuffix(e.To, "turn") || strings.HasSuffix(e.To, "plain")) {
				byLine[e.Line] = e.To
			}
		}
		return byLine
	}
	w := newStartWorkspace(t, files, languages.NewRustExtractor())
	before := calls(w.store)
	require.Equal(t, map[int]string{6: turn, 7: turn, 8: turn, 9: plain}, before)
	gone := filepath.Join(w.repos[0].Path, "src/cell.rs")
	require.NoError(t, os.Remove(gone))
	_, err := w.mi.IncrementalReindexRepo("app", []string{gone})
	require.NoError(t, err)
	delete(files, "app/src/cell.rs")
	fresh := calls(newStartWorkspace(t, files, languages.NewRustExtractor()).store)
	require.True(t, graph.IsUnresolvedTarget(fresh[6]), "cell.fg: %v", fresh)
	require.True(t, graph.IsUnresolvedTarget(fresh[7]), "self.cell.fg: %v", fresh)
	require.Equal(t, turn, fresh[8])
	require.Equal(t, plain, fresh[9])
	require.Equal(t, fresh, calls(w.store))

	bumpMtime(t, gone, cell)
	_, err = w.mi.IncrementalReindexRepo("app", []string{gone})
	require.NoError(t, err)
	require.Equal(t, before, calls(w.store))
}
