package resolver

import (
	"cmp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// A parked call follows its method to where the crate declares it now, whatever its
// form. The rule leaves it alone if another type may be meant.
func TestParkedRustCallFollowsItsMethod(t *testing.T) {
	const old, calls = "app/one/src/arg.rs", "app/one/src/calls.rs"
	method := func(file, owner, name, twin string) *graph.Node {
		return &graph.Node{ID: file + "::" + owner + "." + name + twin, Kind: graph.KindMethod, Name: name, FilePath: file,
			Language: "rust", RepoPrefix: "app", Meta: map[string]any{"receiver": owner}}
	}
	other := func(kind graph.NodeKind, file, name, twin string) *graph.Node {
		return &graph.Node{ID: file + "::" + name + twin, Kind: kind, Name: name, FilePath: file, Language: "rust", RepoPrefix: "app"}
	}
	fn := func(file, twin string) *graph.Node { return other(graph.KindFunction, file, "long", twin) }
	typ := func(file, name, twin string) *graph.Node { return other(graph.KindType, file, name, twin) }
	for _, tc := range []struct {
		name, was string // the remembered target
		origin    string
		nodes     []*graph.Node
		to, now   string // "" for open; the origin, if it is another one
	}{
		{"still there", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ(old, "Arg", ""), method(old, "Arg", "long", "")}, old + "::Arg.long", ""},
		{"in another file", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/new.rs", "Arg", ""), method("app/one/src/new.rs", "Arg", "long", "")}, "app/one/src/new.rs::Arg.long", ""},
		{"of a type that a macro declares", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{method("app/one/src/new.rs", "Arg", "long", "")}, "app/one/src/new.rs::Arg.long", ""},
		{"of a type with parameters", old + "::Arg<T>.long", graph.OriginASTResolved, []*graph.Node{typ("app/one/src/new.rs", "Arg", ""), method("app/one/src/new.rs", "Arg<U>", "long", "")}, "app/one/src/new.rs::Arg<U>.long", ""},
		{"confirmed by a language server", old + "::Arg.long", graph.OriginLSPResolved, []*graph.Node{typ("app/one/src/new.rs", "Arg", ""), method("app/one/src/new.rs", "Arg", "long", "")}, "app/one/src/new.rs::Arg.long", graph.OriginASTResolved},
		{"beside another type with the method", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/new.rs", "Arg", ""), method("app/one/src/new.rs", "Arg", "long", ""), typ(old, "Flag", ""), method(old, "Flag", "long", "")}, "app/one/src/new.rs::Arg.long", ""},
		{"beside an associated type of the name", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/new.rs", "Arg", ""), method("app/one/src/new.rs", "Arg", "long", ""),
			{ID: old + "::Parse.Arg", Kind: graph.KindType, Name: "Arg", FilePath: old, Language: "rust", RepoPrefix: "app", Meta: map[string]any{"receiver": "Parse"}}}, "app/one/src/new.rs::Arg.long", ""},
		{"in the other file of its module", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/arg/mod.rs", "Arg", ""), method("app/one/src/arg/mod.rs", "Arg", "long", "")}, "app/one/src/arg/mod.rs::Arg.long", ""},
		{"a function in the other file of its module", old + "::long", graph.OriginASTInferred, []*graph.Node{fn("app/one/src/arg/mod.rs", "")}, "app/one/src/arg/mod.rs::long", ""},
		{"a function in the short file of its module", "app/one/tests/arg/mod.rs::long", graph.OriginASTInferred, []*graph.Node{fn("app/one/tests/arg.rs", "")}, "app/one/tests/arg.rs::long", ""},
		{"a function twice in that file", old + "::long", graph.OriginASTInferred, []*graph.Node{fn("app/one/src/arg/mod.rs", ""), fn("app/one/src/arg/mod.rs", "_L9")}, "", ""},
		{"a function in another module", old + "::long", graph.OriginASTInferred, []*graph.Node{fn("app/one/src/new.rs", "")}, "", ""},
		{"a second type of the name", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/new.rs", "Arg", ""), method("app/one/src/new.rs", "Arg", "long", ""), typ("app/one/src/other.rs", "Arg", "")}, "", ""},
		{"in two modules of a file", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/new.rs", "Arg", ""), method("app/one/src/new.rs", "Arg", "long", ""), typ("app/one/src/new.rs", "Arg", "_L9"), method("app/one/src/new.rs", "Arg", "long", "_L12")}, "", ""},
		{"twice where it was", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ(old, "Arg", ""), method(old, "Arg", "long", ""), typ(old, "Arg", "_L9"), method(old, "Arg", "long", "_L12")}, "", ""},
		{"one of two that were there", old + "::Arg.long_L12", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/new.rs", "Arg", ""), method("app/one/src/new.rs", "Arg", "long", "")}, "", ""},
		{"one of two, beside a function of the name", "app/one/src/arg.rs::Arg.long_L12", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/arg/mod.rs", "Arg", ""), method("app/one/src/arg/mod.rs", "Arg", "long", ""), fn("app/one/src/arg/mod.rs", "")}, "", ""},
		{"the type has another name", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/new.rs", "Flag", ""), method("app/one/src/new.rs", "Flag", "long", "")}, "", ""},
		{"the type has it no longer", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/one/src/new.rs", "Arg", ""), typ(old, "Flag", ""), method(old, "Flag", "long", "")}, "", ""},
		{"in another crate", old + "::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/two/src/new.rs", "Arg", ""), method("app/two/src/new.rs", "Arg", "long", "")}, "", ""},
		{"where the crate is unknown", "app/one/benches/arg.rs::Arg.long", graph.OriginASTInferred, []*graph.Node{typ("app/one/benches/new.rs", "Arg", ""), method("app/one/benches/new.rs", "Arg", "long", "")}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for form, meta := range map[string]map[string]any{
				"on an expression": {"rust_recv_expr": "Arg::new(1)"}, "on a value of a known type": {"receiver_type": "Arg", "rust_recv": "arg"}, "without a mark": {},
				"with a save in between": {"rust_recv_expr": "Arg::new(1)"},
			} {
				g := graph.New()
				call := &graph.Edge{From: calls + "::run", To: tc.was, Kind: graph.EdgeCalls, FilePath: calls, Line: 3, Origin: tc.origin, Confidence: 0.8, Meta: meta}
				graph.StashRestubProvenance(call)
				call.To = graph.UnresolvedMarker + "long"
				between := form == "with a save in between"
				if between {
					graph.MarkRestub(call, "mark", old)
					graph.RestoreRestubProvenance(call) // as after a pass that has not found it
				}
				g.AddBatch(append(tc.nodes, other(graph.KindFunction, calls, "run", "")), []*graph.Edge{call})
				require.Equal(t, tc.to != "", New(g).followParkedRustCall(call, &ResolveStats{}), "%s: %s", form, call.To)
				require.Equal(t, tc.to == "" && !between, graph.HasRestubProvenance(call), form)
				require.Equal(t, tc.to == "", graph.LastLink(call).ID == tc.was, form)
				if tc.to != "" {
					require.Equal(t, tc.to, call.To, form)
					require.Equal(t, cmp.Or(tc.now, tc.origin), call.Origin, form)
				}
			}
		})
	}
}

// While a second type of its name is in the crate, a Rust type that goes keeps its
// calls to itself, unless the other one is its copy.
func TestRustMovesKeepsCallsFromAnotherType(t *testing.T) {
	const here, there = "app/one/src/arg.rs", "app/one/src/new.rs"
	typ := func(file, twin string) *graph.Node {
		return &graph.Node{ID: file + "::Arg" + twin, Kind: graph.KindType, Name: "Arg", FilePath: file, Language: "rust", RepoPrefix: "app"}
	}
	member := func(file string, kind graph.NodeKind, name, sign string, lines int) *graph.Node {
		return &graph.Node{ID: file + "::Arg." + name, Kind: kind, Name: name, FilePath: file, Language: "rust", RepoPrefix: "app",
			StartLine: 3, EndLine: 3 + lines, Meta: map[string]any{"receiver": "Arg", "signature": sign}}
	}
	long := func(file, sign string, lines int) *graph.Node {
		return member(file, graph.KindMethod, "long", sign, lines)
	}
	short := func(file string) *graph.Node { return member(file, graph.KindMethod, "short", "fn short()", 0) }
	more := func(file string) *graph.Node { return member(file, graph.KindMethod, "more", "fn more()", 1) }
	field := func(file, name string) *graph.Node { return member(file, graph.KindField, name, "", 0) }
	use := func(path, mark string) []*graph.Edge {
		return []*graph.Edge{{From: here, Kind: graph.EdgeImports, Meta: map[string]any{mark: true, "rust_source_use_path": path}}}
	}
	const sign = "fn long(self)"
	for _, tc := range []struct {
		name  string
		nodes []*graph.Node // beside Arg with id, long and short in its file
		free  bool
		fresh []*graph.Edge // of its file from now on
	}{
		{"alone", nil, true, nil},
		{"a copy", []*graph.Node{typ(there, ""), field(there, "id"), long(there, sign, 2), short(there)}, true, nil},
		{"a copy with another signature", []*graph.Node{typ(there, ""), field(there, "id"), long(there, "fn long(self, l: &str)", 5), short(there)}, true, nil},
		{"other fields", []*graph.Node{typ(there, ""), field(there, "raw"), long(there, sign, 2), short(there)}, false, nil},
		{"a copy with another field", []*graph.Node{typ(there, ""), field(there, "id"), field(there, "raw"), long(there, sign, 2), short(there)}, true, nil},
		{"a copy without one of the methods", []*graph.Node{typ(there, ""), field(there, "id"), long(there, sign, 2)}, true, nil},
		{"fewer than half of the members", []*graph.Node{typ(there, ""), field(there, "id"), field(there, "raw"), long(there, sign, 2), more(there)}, false, nil},
		{"a copy with another method", []*graph.Node{typ(there, ""), field(there, "id"), long(there, sign, 2), short(there), more(there)}, true, nil},
		{"a copy with many new members", []*graph.Node{typ(there, ""), field(there, "id"), long(there, sign, 2), short(there), more(there),
			field(there, "a"), field(there, "b"), field(there, "c"), field(there, "d"), field(there, "e"), field(there, "f"), field(there, "g")}, true, nil},
		{"re-exported by its old file", []*graph.Node{typ(there, ""), long(there, sign, 2)}, true, use("crate::new::Arg", "reexport")},
		{"of a library re-exported by its old file", []*graph.Node{typ(there, ""), long(there, sign, 2)}, false, use("library::Arg", "reexport")},
		{"brought in by its old file", []*graph.Node{typ(there, ""), long(there, sign, 2)}, true, use("crate::new::Arg", "")},
		{"brought in by its old file from its own module", []*graph.Node{typ(there, ""), long(there, sign, 2)}, true, use("new::Arg", "")},
		{"brought in by a binary from its library", []*graph.Node{typ(there, ""), long(there, sign, 2), {ID: "app/one/Cargo.toml", Kind: graph.KindFile, FilePath: "app/one/Cargo.toml", RepoPrefix: "app", Meta: map[string]any{"cargo_library_name": "arguments"}}}, true, use("arguments::new::Arg", "")},
		{"of a library that has a module like the new file", []*graph.Node{typ(there, ""), long(there, sign, 2)}, false, use("library::new::Arg", "")},
		{"of such a library by its whole path", []*graph.Node{typ(there, ""), long(there, sign, 2)}, false, use("::library::new::Arg", "")},
		{"all of such a module re-exported by its old file", []*graph.Node{typ(there, ""), long(there, sign, 2)}, false, use("library::new::*", "reexport")},
		{"brought in by a module of its old file", []*graph.Node{typ(there, ""), long(there, sign, 2)}, false, use("crate::new::Arg", "rust_use_non_root")},
		{"in the same file", []*graph.Node{typ(here, "_L9")}, false, nil},
		{"in another crate", []*graph.Node{typ("app/two/src/arg.rs", "")}, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, method := graph.New(), long(here, sign, 2)
			run := &graph.Node{ID: "app/one/src/calls.rs::run", Kind: graph.KindFunction, Name: "run", FilePath: "app/one/src/calls.rs", Language: "rust", RepoPrefix: "app"}
			g.AddBatch(append(tc.nodes, typ(here, ""), field(here, "id"), method, short(here), run), nil)
			call := &graph.Edge{From: run.ID, To: method.ID, Kind: graph.EdgeCalls, FilePath: run.FilePath}
			graph.StashRestubProvenance(call)
			call.To = graph.UnresolvedMarker + "long"
			NewRustMoves(g, &parser.ExtractionResult{Edges: tc.fresh}, RustRenames(nil)).Park(call, method)
			require.Equal(t, tc.free, !graph.RestubConfined(call))
			g.EvictFile(here)
			require.Equal(t, tc.free && len(tc.nodes) > 1, New(g).followParkedRustCall(call, &ResolveStats{}), call.To)
			graph.RestoreRestubProvenance(call)
			require.Empty(t, call.Meta, "the note goes with the memory")
		})
	}
}

func TestRustPathNames(t *testing.T) {
	const a, user = "app/src/a.rs", "app/src/deep/user.rs"
	g := graph.New()
	g.AddNode(&graph.Node{ID: "crates/config/Cargo.toml", Kind: graph.KindFile, FilePath: "crates/config/Cargo.toml", Meta: map[string]any{"cargo_library_name": "settings"}})
	rows := &rustCallRows{Store: g, libraries: make(rustLibraryNames)}
	for _, tc := range []struct {
		path, from string
		target     graph.Node
		want       bool
	}{
		{"crate::a::Config", "deep::user", graph.Node{FilePath: a, Meta: map[string]any{"receiver": "Config"}}, true},
		{"crate::a::Config", "deep::user", graph.Node{FilePath: "app/src/a/mod.rs", Meta: map[string]any{"receiver": "Config"}}, true},
		{"crate::a::Config", "deep::user", graph.Node{FilePath: "app/src/b.rs", Meta: map[string]any{"receiver": "Config"}}, false},
		{"crate::a::Config", "deep::user", graph.Node{FilePath: "app/src/deep/a.rs", Meta: map[string]any{"receiver": "Config"}}, false},
		{"crate::Config", "deep::user", graph.Node{FilePath: a, Meta: map[string]any{"receiver": "Config"}}, false},
		{"crate::Config", "deep::user", graph.Node{FilePath: "app/src/lib.rs", Meta: map[string]any{"receiver": "Config"}}, true},
		{"crate::a", "deep::user", graph.Node{FilePath: a}, true},
		{"crate::a::tests", "deep::user", graph.Node{FilePath: a, Meta: map[string]any{"scope_mod": "tests"}}, true},
		{"crate::a", "deep::user", graph.Node{FilePath: a, Meta: map[string]any{"scope_mod": "tests"}}, false},
		{"super::super::a", "deep::user", graph.Node{FilePath: a}, true},
		{"super::a", "deep::user", graph.Node{FilePath: a}, false},
		{"super::a", "deep::user", graph.Node{FilePath: "app/src/deep/a.rs"}, true},
		{"self", "deep::user", graph.Node{FilePath: user}, true},
		{"Config", "deep::user", graph.Node{FilePath: user, Meta: map[string]any{"receiver": "Config"}}, true},
		{"Config", "deep::user", graph.Node{FilePath: a, Meta: map[string]any{"receiver": "Config"}}, false},
		{"crate::a", "deep::user", graph.Node{FilePath: "crates/core-lib/src/a.rs"}, false},
		{"core_lib::a", "deep::user", graph.Node{FilePath: "crates/core-lib/src/a.rs"}, true},
		{"other::a", "deep::user", graph.Node{FilePath: "crates/core-lib/src/a.rs"}, false},
		{"app_core_lib::a", "deep::user", graph.Node{FilePath: "crates/core-lib/src/a.rs"}, true},
		{"app_core::a", "deep::user", graph.Node{FilePath: "crates/core-lib/src/a.rs"}, false},
		{"inner::a", "deep::user", graph.Node{FilePath: "two/src/a.rs"}, false},
		{"inner::a", "deep::user", graph.Node{FilePath: "crates/er/src/a.rs"}, false},
		// The manifest says how this one is called.
		{"settings::a", "deep::user", graph.Node{FilePath: "crates/config/src/a.rs"}, true},
		{"config::a", "deep::user", graph.Node{FilePath: "crates/config/src/a.rs"}, false},
		{"app_config::a", "deep::user", graph.Node{FilePath: "crates/config/src/a.rs"}, false},
	} {
		require.Equal(t, tc.want, rows.pathNames(strings.Split(tc.path, "::"), tc.from, &graph.Node{FilePath: user}, &tc.target), "%s to %s %v", tc.path, tc.target.FilePath, tc.target.Meta)
	}
}
