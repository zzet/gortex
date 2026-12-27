//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// rustLineSource has a row with each kind of line number that the Rust extractor keeps
// besides the line of the row.
const rustLineSource = `use crate::m::Mode;

#[derive(Debug)]
pub struct Marked;

pub fn matched(m: Mode) -> u8 {
    match m {
        Mode::A => 1,
        Mode::B => 2,
    }
}

pub
fn split() {
    use crate::m::open;
    open();
}
`

func rustLineFiles(source string) map[string]string {
	files := unrelatedRustFiles()
	files["app/src/lib.rs"] = "pub mod a;\npub mod m;\n"
	files["app/src/m.rs"] = "pub enum Mode { A, B }\npub fn open() {}\n"
	files["app/src/a.rs"] = source
	return files
}

// rustLineRows lists the rows of a.rs with their lines and what the Rust extractor keeps,
// without the targets of the edges: whether a save links them again is another matter.
func rustLineRows(g graph.Store) []string {
	var out []string
	row := func(what string, line int, meta map[string]any) {
		var keys []string
		for key, value := range meta {
			if strings.HasPrefix(key, "rust_") {
				keys = append(keys, fmt.Sprintf("%s=%v", key, value))
			}
		}
		slices.Sort(keys)
		out = append(out, fmt.Sprintf("%s:%d %s", what, line, strings.Join(keys, " ")))
	}
	for _, n := range g.GetFileNodes("app/src/a.rs") {
		row(n.ID, n.StartLine, n.Meta)
		for _, e := range g.GetOutEdges(n.ID) {
			row(fmt.Sprintf("%s %s", e.From, e.Kind), e.Line, e.Meta)
		}
	}
	slices.Sort(out)
	return out
}

// A comment above moves the lines and nothing else: the save counts neither as a changed
// declaration nor as a changed import, and the kept line numbers follow.
func TestRustCommentAboveOnlyMovesLines(t *testing.T) {
	w := newStartWorkspace(t, rustLineFiles(rustLineSource), languages.NewRustExtractor())
	path := filepath.Join(w.repos[0].Path, "src", "a.rs")
	has := func(rows []string, line int) {
		t.Helper()
		all := strings.Join(rows, "\n") + "\n"
		for key, at := range map[string]int{"rust_header_line": 4, "rust_match": 7, "rust_source_line": 3, "rust_use_scope_start": 13} {
			require.Regexp(t, fmt.Sprintf(`\b%s=%d\s`, key, at+line), all)
		}
	}
	has(rustLineRows(w.store), 0)

	source := "// note\n" + rustLineSource
	bumpMtime(t, path, source)
	res, err := w.mi.IncrementalReindexRepo("app", []string{path})
	require.NoError(t, err)
	flags := res.DerivedInvalidation.Flags
	require.False(t, flags.Has(DerivedInvalidatesDeclarations), "flags %b", flags)
	require.False(t, flags.Has(DerivedInvalidatesImports), "flags %b", flags)
	got := rustLineRows(w.store)
	has(got, 1)
	require.Equal(t, rustLineRows(newStartWorkspace(t, rustLineFiles(source), languages.NewRustExtractor()).store), got, "a new index of the same files")
}

// Whether a row has such a line number is no matter of lines: a match that gets a wildcard
// loses it, and a declaration on one line has none.
func TestRustSaveDropsALineThatNoLongerApplies(t *testing.T) {
	for _, tc := range []struct{ name, old, new, key string }{
		{"wildcard added to a match", "Mode::B => 2,", "Mode::B => 2, _ => 3,", "rust_match="},
		{"declaration on one line", "pub\nfn split", "pub fn split", "app/src/a.rs::split:13 rust_source_column=0 rust_source_line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStartWorkspace(t, rustLineFiles(rustLineSource), languages.NewRustExtractor())
			source := strings.Replace(rustLineSource, tc.old, tc.new, 1)
			require.NotEqual(t, rustLineSource, source)
			path := filepath.Join(w.repos[0].Path, "src", "a.rs")
			bumpMtime(t, path, source)
			_, err := w.mi.IncrementalReindexRepo("app", []string{path})
			require.NoError(t, err)
			got := rustLineRows(w.store)
			require.NotContains(t, strings.Join(got, "\n"), tc.key)
			require.Equal(t, rustLineRows(newStartWorkspace(t, rustLineFiles(source), languages.NewRustExtractor()).store), got, "a new index of the same files")
		})
	}
}
