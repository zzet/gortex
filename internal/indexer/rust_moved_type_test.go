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
	"github.com/zzet/gortex/internal/testenv"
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
	files["app/Cargo.toml"] = "[package]\nname = 'app'\nedition = '2021'\n"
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
		{"first the old file", []files{old, moved}, saved, false},
		{"first the old file, another one in between", []files{old, between, moved}, saved, false},
		{"a caller of the new type in between", []files{moved, early, old}, saved, false},
		{"there and back", []files{at, back}, all, true},
		{"another signature", []files{{"app/src/arg.rs": strings.ReplaceAll(rustArg, "l: &str", "l: &str, short: bool")}}, all, false},
	} {
		for _, how := range tc.how {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				w, now := saveRustSteps(t, rustArgFiles(), tc.steps, how)
				requireRustCallsFollowed(t, w, now, !tc.reread)
			})
		}
	}
}

// The same while more calls wait than a save looks at.
func TestSaveMovesRustCallsWhileTooManyWait(t *testing.T) {
	type files = map[string]string
	const reexport = "mod moved;\npub use moved::Arg;\n"
	how := []string{"together"}
	if testenv.Deep(t) {
		how = append(how, "while off")
	}
	for _, tc := range []struct {
		name, many string
		linked     bool
		steps      []files
		how        []string
	}{
		// The large linked group has a known receiver. A nearby method with
		// the same name is not evidence that an untyped call goes to it.
		{"linked until the type goes", "app/src/many.rs", true, []files{{"app/src/arg.rs": reexport, "app/src/arg/moved.rs": rustArg}}, how},
		{"open all the time", "app/src/deep/many.rs", false, []files{{"app/src/arg.rs": reexport}, {"app/src/arg/moved.rs": rustArg}}, how[:1]},
	} {
		for _, how := range tc.how {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				files := rustArgFiles()
				files[tc.many] = "pub fn many(q: &Queue) {\n    q.help();\n}\n"
				if tc.linked {
					files[tc.many] = "use crate::arg::Arg;\npub fn many(q: &Arg) { q.help(); }\n"
				}
				w := newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
				markTestSymbolsAndEmitEdges(w.store)
				require.Equal(t, tc.linked, !graph.IsUnresolvedTarget(repeatRustCall(t, w.store, tc.many)))
				now := w.saveRustSteps(t, files, tc.steps, how)
				requireRustCallsFollowed(t, w, now, true)
			})
		}
	}
}

// repeatRustCall repeats the one call of file until there are more of them than a pass
// over the waiting references looks at, and returns their target. They go straight into
// the store: to index that many takes most of a minute under the race detector.
func repeatRustCall(t *testing.T, g graph.Store, file string) string {
	t.Helper()
	calls := slices.DeleteFunc(slices.Collect(g.EdgesByKind(graph.EdgeCalls)), func(e *graph.Edge) bool { return e.FilePath != file })
	require.Len(t, calls, 1)
	more := make([]*graph.Edge, graph.MaxIncomingSourceCandidateRows)
	for i := range more {
		e := *calls[0]
		e.Line += i + 1
		more[i] = &e
	}
	g.AddBatch(nil, more)
	to := calls[0].To
	require.Greater(t, len(g.GetInEdgesByNodeIDs([]string{to})[to]), len(more))
	return to
}

// requireRustCallsFollowed compares the calls of Arg with those of a new index of
// the files, and checks the links of its tests.
func requireRustCallsFollowed(t *testing.T, w *startWorkspace, files map[string]string, tests bool) {
	t.Helper()
	fresh := newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
	calls := rustLinkRows(t, fresh.store, graph.EdgeCalls)
	var longCallers []string
	for edge := range fresh.store.EdgesByKind(graph.EdgeCalls) {
		if strings.HasSuffix(edge.To, "::Arg.long") && edge.FilePath != "app/src/other.rs" {
			longCallers = append(longCallers, edge.From)
		}
	}
	require.ElementsMatch(t, []string{
		"app/src/calls.rs::typed", "app/src/calls.rs::chained", "app/src/calls.rs::path",
		"app/src/calls.rs::inline", "app/tests/arg.rs::chained",
	}, longCallers, "only the five calls with a proven receiver: %v", calls)
	require.Contains(t, strings.Join(calls, "\n"), "::guessed -> open long ")
	require.Equal(t, calls, rustLinkRows(t, w.store, graph.EdgeCalls), "a new index of the same files")
	if !tests {
		return
	}
	links := strings.Join(rustLinkRows(t, w.store, graph.EdgeTests), "\n")
	for _, test := range []string{"app/tests/arg.rs::chained", "app/src/calls.rs::inline"} {
		require.Regexp(t, regexp.QuoteMeta(test)+" -> [^ ]*::Arg.long ", links)
	}
	require.NotContains(t, links, "open")
}

// Neither a method on a temporarily absent type nor an untyped closure
// receiver can invoke a free function that happens to have the same name.
func TestRustMissingReceiverDoesNotBindFreeFunction(t *testing.T) {
	const reexport, test = "mod moved;\npub use moved::Arg;\n", "#[cfg(test)]\nmod tests {\n    #[test]\n    fn long() {}\n}\n"
	away := []map[string]string{{"app/src/arg/moved.rs": rustArg}, {"app/src/arg.rs": reexport + test}, {"app/src/arg/moved.rs": ""}}
	for _, tc := range []struct {
		steps []map[string]string
		to    string
	}{{away, "open long"}, {append(away, map[string]string{"app/src/arg.rs": rustArg + test}), "app/src/arg.rs::Arg.long"}} {
		w, _ := saveRustSteps(t, rustArgFiles(), tc.steps, "together")
		links := strings.Join(rustLinkRows(t, w.store, graph.EdgeCalls), "\n")
		require.Contains(t, links, "::typed -> "+tc.to+" ")
		require.Contains(t, links, "::guessed -> open long ")
		require.NotContains(t, links, " -> app/src/arg.rs::long ")
	}
}

// While the type of a call is in no file, the call does not go to another type that has
// a method of the name.
func TestRustCallsWaitForTheirTypeBesideAnother(t *testing.T) {
	files := rustArgFiles()
	files["app/src/other.rs"] = "pub struct Flag;\nimpl Flag {\n    pub fn long(self, l: &str) -> Self { self }\n    pub fn help(self) -> Self { self }\n}\n"
	w := newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
	calls := func() string {
		rows := rustLinkRows(t, w.store, graph.EdgeCalls)
		return strings.Join(slices.DeleteFunc(rows, func(row string) bool {
			return strings.Contains(row, "::guessed ") // open in an index of both types
		}), "\n")
	}
	before := calls()
	require.NotContains(t, before, "app/src/other.rs")
	for _, step := range [][2]string{{"src/arg.rs", "mod moved;\npub use moved::Arg;\n"}, {"src/arg/moved.rs", rustArg}} {
		path := filepath.Join(w.repos[0].Path, step[0])
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		bumpMtime(t, path, step[1])
		_, err := w.mi.IncrementalReindexRepo("app", []string{path})
		require.NoError(t, err)
		require.NotContains(t, calls(), "app/src/other.rs", step[0])
	}
	require.Equal(t, strings.ReplaceAll(before, "app/src/arg.rs::Arg", "app/src/arg/moved.rs::Arg"), calls())
}

// A Rust type that goes for a while, by another name or with its file, leaves no
// call behind on the other type of its name in the crate. If its file re-exports that
// one instead, the two have become one.
func TestRustCallsDoNotGoToAnotherTypeOfTheName(t *testing.T) {
	const (
		options  = "pub struct Options { read: bool }\nimpl Options {\n    pub fn read(self, on: bool) -> Self { self }\n    pub fn receiver(self) {}\n}\n"
		opener   = "pub struct Options { write: bool }\nimpl Options {\n    pub fn read(self, on: bool) -> Self { self }\n    pub fn open(self) {}\n}\n"
		receiver = "pub struct Options { tcp: u8 }\nimpl Options {\n    pub fn read(self, on: bool) -> Self { self }\n    pub fn receiver(self) {}\n}\n"
		calls    = "use crate::pipe::Options;\npub fn typed(o: Options) { o.read(true); }\npub fn also(o: Options) { o.receiver(); }\n"
	)
	for name, tc := range map[string]struct{ other, away string }{
		"another name":                        {opener, strings.ReplaceAll(options, "Options", "Pipe")},
		"another name, with the same methods": {receiver, strings.ReplaceAll(options, "Options", "Pipe")},
		"another name, beside a copy":         {options, strings.ReplaceAll(options, "Options", "Pipe")},
		"no file":                             {opener, ""},
		"no file, with the same methods":      {receiver, ""},
		"re-exported":                         {receiver, "pub use crate::stream::Options;\n"},
	} {
		t.Run(name, func(t *testing.T) {
			files := unrelatedRustFiles()
			maps.Copy(files, map[string]string{
				"app/src/lib.rs": "pub mod pipe;\npub mod stream;\npub mod calls;\npub mod user;\n", "app/src/pipe.rs": options, "app/src/stream.rs": tc.other,
				"app/src/calls.rs": calls, "app/src/user.rs": "use crate::stream::Options;\npub fn user(o: Options) { o.read(true); }\n",
			})
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			before := rustLinkRows(t, w.store, graph.EdgeCalls)
			pipe := filepath.Join(w.repos[0].Path, "src/pipe.rs")
			for _, body := range []string{tc.away, options} {
				if body == "" {
					require.NoError(t, os.Remove(pipe))
					_, _, err := w.mi.incrementalEvictRepoRaw("app", "src/pipe.rs")
					require.NoError(t, err)
				} else {
					bumpMtime(t, pipe, body)
					_, err := w.mi.IncrementalReindexRepo("app", []string{pipe})
					require.NoError(t, err)
				}
				rows := strings.Join(rustLinkRows(t, w.store, graph.EdgeCalls), "\n")
				if name == "re-exported" {
					require.Equal(t, 2, strings.Count(rows, "-> app/src/stream.rs::Options."), rows)
					return
				}
				require.NotContains(t, rows, "app/src/stream.rs")
			}
			require.Equal(t, before, rustLinkRows(t, w.store, graph.EdgeCalls))
		})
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
