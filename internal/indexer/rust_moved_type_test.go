//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// rustLinkRows lists the edges of kind from the files that call Arg.
func rustLinkRows(t *testing.T, g graph.Store, kind graph.EdgeKind) []string {
	t.Helper()
	var out []string
	for e := range g.EdgesByKind(kind) {
		if e.FilePath != "app/src/calls.rs" && e.FilePath != "app/tests/arg.rs" {
			continue
		}
		to := e.To
		if graph.IsUnresolvedTarget(to) {
			to = "open " + strings.TrimPrefix(graph.UnresolvedName(to), "*.") // a parked one has lost its form
		}
		out = append(out, fmt.Sprintf("%s:%d %s -> %s %s", e.FilePath, e.Line, e.From, to, e.Origin))
	}
	slices.Sort(out)
	return out
}

const (
	rustArg = "pub struct Arg { id: u8 }\nimpl Arg {\n    pub fn new(id: u8) -> Self { Arg { id } }\n    pub fn long(self, l: &str) -> Self { self }\n    pub fn help(self) -> Self { self }\n}\n"
	// The calls in the four forms: on an expression, on a value whose type is
	// known, with a path, and on one whose type is not.
	rustArgCalls = "use crate::arg::Arg;\n" +
		"pub fn chained() { Arg::new(1).long(\"a\").help(); }\n" +
		"pub fn typed(arg: Arg) { arg.long(\"b\"); }\n" +
		"pub fn path(arg: Arg) { Arg::long(arg, \"c\"); }\n" +
		"pub fn guessed() { build(|arg| arg.long(\"d\")); }\n" +
		"#[cfg(test)]\nmod tests {\n    use super::*;\n    #[test]\n    fn inline() { Arg::new(2).long(\"e\"); }\n}\n"
	rustArgTest = "use app::arg::Arg;\n#[test]\nfn chained() { Arg::new(2).long(\"e\"); }\n"
	rustArgLib  = "pub mod arg;\npub mod calls;\npub mod other;\n"
)

func rustArgFiles() map[string]string {
	files := unrelatedRustFiles()
	maps.Copy(files, map[string]string{"app/src/lib.rs": rustArgLib, "app/src/calls.rs": rustArgCalls, "app/src/arg.rs": rustArg, "app/tests/arg.rs": rustArgTest, "app/src/other.rs": "// nothing yet\n"})
	return files
}

// The calls of an unchanged file follow a Rust type into another file, whatever
// their form and the order of the saves, and so do the links of its tests.
func TestSaveMovesRustCallsWithTheirType(t *testing.T) {
	type files = map[string]string
	const reexport = "mod moved;\npub use moved::Arg;\n"
	old, moved := files{"app/src/arg.rs": reexport}, files{"app/src/arg/moved.rs": rustArg}
	back := files{"app/src/arg.rs": rustArg, "app/src/arg/moved.rs": ""}
	between := files{"app/src/other.rs": "pub struct Other;\nimpl Other {\n    pub fn run(self) -> u8 { 1 }\n}\n"}
	at := files{"app/src/arg.rs": reexport, "app/src/arg/moved.rs": rustArg}
	early := files{"app/src/other.rs": "use crate::arg::moved::Arg;\npub fn early(arg: Arg) { arg.long(\"x\"); }\n"}
	saved, all := []string{"together"}, []string{"together", "while off"}
	for _, tc := range []struct {
		name  string
		steps []files
		how   []string // a start does not know the names that a file no longer declares
		// The removal of a file reads its callers again. Their test links are made
		// before the Rust pass links the calls, as in a new index.
		reread bool
	}{
		{"at once", []files{at}, all, false},
		{"first the new file", []files{moved, old}, saved, false},
		{"another file in between", []files{moved, between, old}, saved, false},
		{"a caller of the new type in between", []files{moved, early, old}, saved, false},
		{"there and back", []files{at, back}, all, true},
		{"another signature", []files{{"app/src/arg.rs": strings.ReplaceAll(rustArg, "l: &str", "l: &str, short: bool")}}, all, false},
		{"more calls wait than a save looks at", []files{{"app/src/many.rs": rustManyCalls()}, at}, all, false},
	} {
		for _, how := range tc.how {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				w, now := saveRustSteps(t, rustArgFiles(), tc.steps, how)
				fresh := newStartWorkspace(t, now, languages.NewRustExtractor())
				calls := rustLinkRows(t, fresh.store, graph.EdgeCalls)
				require.Equal(t, 6, strings.Count(strings.Join(calls, "\n"), "::Arg.long "), "calls in a new index: %v", calls)
				require.Equal(t, calls, rustLinkRows(t, w.store, graph.EdgeCalls), "a new index of the same files")
				if tc.reread {
					return
				}
				links := strings.Join(rustLinkRows(t, w.store, graph.EdgeTests), "\n")
				for _, test := range []string{"app/tests/arg.rs::chained", "app/src/calls.rs::inline"} {
					require.Regexp(t, regexp.QuoteMeta(test)+" -> [^ ]*::Arg.long ", links)
				}
				require.NotContains(t, links, "open")
			})
		}
	}
}

// The two files that a Rust module can have are the same module. Calls of what it
// declares follow from one to the other when the watcher reports the removal, in
// whatever order.
func TestRemovalMovesRustCallsWithTheirModule(t *testing.T) {
	const pool = "pub struct Pool;\nimpl Pool {\n    pub fn start() -> Self { Pool }\n    pub fn run(&self) {}\n}\npub fn helper() {}\n"
	files := unrelatedRustFiles()
	maps.Copy(files, map[string]string{
		"app/src/lib.rs": "pub mod pool;\npub mod calls;\n", "app/src/pool.rs": pool,
		"app/src/calls.rs": "use crate::pool::{helper, Pool};\npub fn bare() { helper(); }\npub fn path() { crate::pool::helper(); }\n" +
			"pub fn typed(p: &Pool) { p.run(); }\npub fn chained() { Pool::start().run(); }\n",
	})
	for _, removed := range []string{"first", "last"} {
		t.Run(removed, func(t *testing.T) {
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			old, moved := filepath.Join(w.repos[0].Path, "src/pool.rs"), filepath.Join(w.repos[0].Path, "src/pool/mod.rs")
			steps := []func(){
				func() {
					require.NoError(t, os.Remove(old))
					_, _, err := w.mi.incrementalEvictRepoRaw("app", "src/pool.rs")
					require.NoError(t, err)
				},
				func() {
					require.NoError(t, os.MkdirAll(filepath.Dir(moved), 0o755))
					require.NoError(t, os.WriteFile(moved, []byte(pool), 0o600))
					_, err := w.mi.IncrementalReindexRepo("app", []string{moved})
					require.NoError(t, err)
				},
			}
			if removed == "last" {
				slices.Reverse(steps)
			}
			for _, step := range steps {
				step()
			}
			rows := rustLinkRows(t, w.store, graph.EdgeCalls)
			require.Len(t, rows, 5)
			for _, row := range rows {
				require.Contains(t, row, " -> app/src/pool/mod.rs::")
			}
		})
	}
}

// rustManyCalls is a file with more open calls of one name than a pass over the
// waiting references may look at.
func rustManyCalls() string {
	var b strings.Builder
	for i := range graph.MaxIncomingSourceCandidateRows/100 + 1 {
		fmt.Fprintf(&b, "pub fn many%d(q: &Queue) {\n", i)
		for range 100 {
			b.WriteString("    q.help();\n")
		}
		b.WriteString("}\n")
	}
	return b.String()
}
