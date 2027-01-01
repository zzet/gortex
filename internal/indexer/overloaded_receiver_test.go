//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/tstypes"
)

// A call on a receiver whose type is written down reaches the method of that type,
// also if the type declares the method more than once. A class next to the caller
// that has a method of the same name does not take the call.
func TestCallReachesOverloadedMethodOfReceiverType(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  map[string]string // caller to target
	}{
		{"java", map[string]string{
			"lib/CharRange.java": "package org.acme;\n\npublic class CharRange {\n    public boolean contains(char c) { return true; }\n    public boolean contains(CharRange r) { return true; }\n}\n",
			"app/Utils.java":     "package org.acme;\n\npublic class Utils {\n    public static boolean contains(int[] a) { return false; }\n}\n",
			"app/Use.java":       "package org.acme;\n\npublic class Use {\n    boolean typed() {\n        CharRange r = new CharRange();\n        return r.contains('x');\n    }\n}\n",
		}, map[string]string{"app/Use.java::Use.typed": "lib/CharRange.java::CharRange.contains"}},
		{"java, two types of the name", map[string]string{
			"org/one/Range.java": "package org.one;\n\npublic class Range {\n    public boolean contains(char c) { return true; }\n    public boolean contains(int c) { return true; }\n}\n",
			"org/two/Range.java": "package org.two;\n\npublic class Range {\n    public boolean contains(char c) { return true; }\n    public boolean contains(int c) { return true; }\n}\n",
			"app/Utils.java":     "package app;\n\npublic class Utils {\n    public static boolean contains(int[] a) { return false; }\n}\n",
			"app/Use.java":       "package app;\n\nimport org.two.Range;\n\npublic class Use {\n    boolean typed() {\n        Range r = new Range();\n        return r.contains('x');\n    }\n}\n",
		}, map[string]string{"app/Use.java::Use.typed": "org/two/Range.java::Range.contains"}},
		{"csharp", map[string]string{
			"lib/CharRange.cs": "namespace Lib;\n\npublic class CharRange {\n    public bool Contains(char c) { return true; }\n    public bool Contains(CharRange r) { return true; }\n    public bool Contains(char a, char b) { return true; }\n}\n",
			"app/Utils.cs":     "namespace App;\n\npublic class Utils {\n    public bool Contains(char c) { return false; }\n    public bool Contains(char a, char b) { return false; }\n}\n",
			"app/Use.cs":       "using Lib;\n\nnamespace App;\n\npublic class Use {\n    bool One() { CharRange r = new CharRange(); return r.Contains('x'); }\n    bool Two() { CharRange r = new CharRange(); return r.Contains('x', 'y'); }\n}\n",
		}, map[string]string{"app/Use.cs::Use.One": "lib/CharRange.cs::CharRange.Contains", "app/Use.cs::Use.Two": "lib/CharRange.cs::CharRange.Contains_L6"}},
		{"kotlin", map[string]string{
			"lib/CharRange.kt": "package lib\n\nclass CharSpan {\n    fun has(c: Char): Boolean = true\n    fun has(r: CharSpan): Boolean = true\n}\n",
			"app/Utils.kt":     "package app\n\nclass Utils {\n    fun has(a: Int): Boolean = false\n}\n",
			"app/Use.kt":       "package app\n\nimport lib.CharSpan\n\nclass Use {\n    fun typed(r: CharSpan): Boolean { return r.has('x') }\n}\n",
		}, map[string]string{"app/Use.kt::Use.typed": "lib/CharRange.kt::CharSpan.has"}},
		{"python", map[string]string{
			"lib/__init__.py": "", "app/__init__.py": "",
			"lib/session.py": "from typing import overload\n\n\nclass Session:\n    @overload\n    def query(self, a: int) -> int: ...\n\n    @overload\n    def query(self, a: str) -> str: ...\n\n    def query(self, a):\n        return a\n",
			"app/scoped.py":  "class ScopedSession:\n    def query(self, a):\n        return a\n",
			"app/use.py":     "from lib.session import Session\n\n\ndef typed(s: Session):\n    return s.query(1)\n",
		}, map[string]string{"app/use.py::typed": "lib/session.py::Session.query"}},
		{"go", map[string]string{
			"go.mod":             "module example.org/m\n\ngo 1.22\n",
			"lib/lib.go":         "package lib\n\ntype Span struct{}\n",
			"lib/has_linux.go":   "package lib\n\nfunc (s *Span) Has(c int) bool { return true }\n",
			"lib/has_windows.go": "package lib\n\nfunc (s *Span) Has(c int) bool { return true }\n",
			"app/utils.go":       "package app\n\ntype Utils struct{}\n\nfunc (u *Utils) Has(c int) bool { return false }\n",
			"app/use.go":         "package app\n\nimport \"example.org/m/lib\"\n\nfunc Typed(s *lib.Span) bool { return s.Has(1) }\n",
		}, map[string]string{"app/use.go::Typed": "lib/has_linux.go::Span.Has"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range tc.files {
				writeFileMk(t, filepath.Join(dir, name), body)
			}
			idx, _ := newSQLiteIndexer(t)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			for from, want := range tc.want {
				var got []string
				for _, e := range idx.Graph().GetOutEdges(from) {
					if e.Kind == graph.EdgeCalls && !strings.HasSuffix(e.To, ".<init>") {
						got = append(got, e.To)
						if !strings.Contains(want, "_L") { // the number of arguments has not decided
							assert.Equal(t, graph.ResolutionFirstOverload, e.Meta["resolution"], from)
						}
					}
				}
				assert.Equal(t, []string{want}, got, from)
			}
		})
	}
}

// A save must retain the hidden override links and distinguish overloads
// even if an argument list changes without moving the call.
func TestJavaCallerSaveKeepsOverloadsAndOverrideDispatch(t *testing.T) {
	const catalog = `package shop;

class Amount {
    static Amount parse(String text) { return null; }
    static Amount parse(int whole, int part) { return null; }
    static Amount parse(int whole, int part, int unit) { return null; }
}

class Shape {
    int area() { return 0; }
}

class Box extends Shape {
    int area() { return 1; }
}

class Bag extends Shape {
    int area() { return 2; }
}
`
	const order = `package shop;

import java.util.List;

class Order {
    void several() {
        Amount.parse(1, 2);
        Amount.parse(5, 6, 7);
    }

    void one() {
        Amount.parse(1, 2);
    }

    int areas(List shapes) {
        var shape = shapes.get(0);
        return shape.area();
    }
}
`
	const caller = "shop/Order.java"
	open := func(t *testing.T, path string) *store_sqlite.Store {
		t.Helper()
		store, err := store_sqlite.Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		return store
	}
	index := func(t *testing.T, store graph.Store, body, declarations string, multiRepo bool) (*MultiIndexer, string) {
		t.Helper()
		dir := t.TempDir()
		writeFileMk(t, filepath.Join(dir, "shop/Catalog.java"), declarations)
		path := filepath.Join(dir, caller)
		writeFileMk(t, path, body)
		cfg := &config.GlobalConfig{}
		cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, cfg.Save())
		cm, err := config.NewConfigManager(cfg.ConfigPath())
		require.NoError(t, err)
		reg := parser.NewRegistry()
		languages.RegisterAll(reg)
		mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
		mgr.RegisterProvider(tstypes.NewProvider(tstypes.JavaSpec(), zap.NewNop()))
		mi.SetSemanticManager(mgr)
		_, err = mi.TrackRepo(config.RepoEntry{Name: "repo", Path: dir})
		require.NoError(t, err)
		if multiRepo {
			sibling := t.TempDir()
			writeFileMk(t, filepath.Join(sibling, "other/Sibling.java"), "package other; class Sibling {}")
			_, err = mi.TrackRepo(config.RepoEntry{Name: "other", Path: sibling})
			require.NoError(t, err)
		}
		return mi, path
	}
	calls := func(g graph.Store, method string) []string {
		var out []string
		for _, e := range g.GetOutEdges("repo/" + caller + "::Order." + method) {
			if e.Kind == graph.EdgeCalls && !strings.HasSuffix(e.To, ".get") {
				out = append(out, fmt.Sprintf("%d %s %s %v %v", e.Line, e.To, e.Origin, e.IsSpeculative(), e.Meta["dispatch"]))
			}
		}
		return out
	}
	shifted := strings.Replace(order, "package shop;", "package shop;\n", 1)
	moved := strings.Replace(catalog, "package shop;", "package shop;\n", 1)
	// several already has a three-argument call to reuse. Changing one
	// instead would leave no matching key in that method, so the workspace
	// pass still picks the first overload (#3527).
	changed := strings.Replace(order, "Amount.parse(1, 2)", "Amount.parse(1, 2, 3)", 1)
	for _, tc := range []struct {
		name, before, after, declarations string
		multiRepo                         bool
	}{
		{"insert blank line", order, shifted, catalog, false},
		{"remove blank line", shifted, order, catalog, false},
		{"same line, different argument count", order, changed, catalog, false},
		{"declaration file trailing blank", order, order, catalog + "\n", false},
		{"move declarations", order, order, moved, false},
		{"insert blank line with another repo", order, shifted, catalog, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := open(t, filepath.Join(t.TempDir(), "fresh.sqlite"))
			index(t, fresh, tc.after, tc.declarations, tc.multiRepo)
			two, three := "Amount.parse_L5", "Amount.parse_L6"
			if tc.declarations == moved {
				two, three = "Amount.parse_L6", "Amount.parse_L7"
			}
			several := calls(fresh, "several")
			require.Len(t, several, 2)
			require.Contains(t, strings.Join(several, " "), three)
			if tc.after == changed {
				for _, row := range several {
					require.Contains(t, row, three)
				}
			} else {
				require.Contains(t, strings.Join(several, " "), two)
			}
			one := calls(fresh, "one")
			require.Len(t, one, 1)
			require.Contains(t, one[0], two)
			areas := calls(fresh, "areas")
			require.Len(t, areas, 3)
			for _, row := range areas {
				require.Contains(t, row, "speculative true override")
			}
			check := func(t *testing.T, g graph.Store) {
				t.Helper()
				assert.ElementsMatch(t, several, calls(g, "several"), "several")
				assert.ElementsMatch(t, one, calls(g, "one"), "one")
				assert.ElementsMatch(t, areas, calls(g, "areas"), "areas")
			}
			dbPath := filepath.Join(t.TempDir(), "index.sqlite")
			t.Run("save", func(t *testing.T) {
				store := open(t, dbPath)
				mi, path := index(t, store, tc.before, catalog, tc.multiRepo)
				if tc.declarations != catalog {
					path = filepath.Join(filepath.Dir(path), "Catalog.java")
					bumpMtime(t, path, tc.declarations)
				} else {
					bumpMtime(t, path, tc.after)
				}
				_, err := mi.IncrementalReindexRepo("repo", []string{path})
				require.NoError(t, err)
				check(t, store)
			})
			// The subtest has closed the indexer and store. Read the same
			// database without letting another index pass repair any links.
			check(t, open(t, dbPath))
		})
	}
}

// A class with overloads, and calls of them.
// javaRange is a class with two methods of one name, javaRangeCalls has a call of each.
const (
	javaRange      = "package lib;\n\npublic class Range {\n    public boolean has(int a) { return true; }\n    public boolean has(int a, int b) { return true; }\n}\n"
	javaRangeCalls = "package app;\n\nimport lib.Range;\n\npublic class Use {\n    boolean one() { Range r = new Range(); return r.has(1); }\n    boolean two() { Range r = new Range(); return r.has(1, 2); }\n}\n"
)

// Saving either file leaves the links to overloads as a new index of the files has them,
// with the note that the overload is open. The import tells which Range is meant.
func TestFirstOverloadAfterASave(t *testing.T) {
	const (
		lib, app  = "lib/Range.java", "app/Use.java"
		both, use = javaRange, javaRangeCalls
		one       = "package lib;\n\npublic class Range {\n    public boolean has(int a) { return true; }\n}\n"
		last      = "package lib;\n\npublic class Range {\n\n    public boolean has(int a, int b) { return true; }\n}\n"
		note      = "// note\n"
	)
	index := func(t *testing.T, files map[string]string) (*Indexer, string) {
		dir := t.TempDir()
		for name, body := range files {
			writeFileMk(t, filepath.Join(dir, name), body)
		}
		writeFileMk(t, filepath.Join(dir, "other/Range.java"), "package other;\n\npublic class Range {\n    public boolean has(int a) { return false; }\n    public boolean has(String a) { return false; }\n}\n")
		writeFileMk(t, filepath.Join(dir, "app/Utils.java"), "package app;\n\npublic class Utils {\n    public static boolean has(int a) { return false; }\n}\n")
		idx, _ := newSQLiteIndexer(t)
		_, err := idx.Index(dir)
		require.NoError(t, err)
		return idx, dir
	}
	calls := func(idx *Indexer) map[string]string {
		links := map[string]string{}
		for _, from := range []string{"one", "two"} {
			for _, e := range idx.Graph().GetOutEdges(app + "::Use." + from) {
				if e.Kind == graph.EdgeCalls && !strings.HasSuffix(e.To, ".<init>") {
					links[from] += fmt.Sprintf("%s:%d %s %s %.2f %v\n", e.To, e.Line, e.Origin, e.Tier, e.Confidence, e.Meta)
				}
			}
		}
		return links
	}
	type save struct{ file, body string }
	for _, tc := range []struct {
		name, before string
		saves        []save
	}{
		{"the caller", both, []save{{app, use + note}}},
		{"the caller, calls on other lines", both, []save{{app, note + use}}},
		{"the class", both, []save{{lib, both + note}}},
		{"the class without its second method", both, []save{{lib, one}}},
		{"the class without its second method, then the caller", both, []save{{lib, one}, {app, note + use}}},
		{"the class without its first method", both, []save{{lib, last}}},
		{"the class with a second method", one, []save{{lib, both}}},
		{"the class with a second method, then the caller", one, []save{{lib, both}, {app, note + use}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{lib: tc.before, app: use}
			idx, dir := index(t, files)
			for _, s := range tc.saves {
				files[s.file] = s.body
				bumpMtime(t, filepath.Join(dir, s.file), s.body)
				require.NoError(t, idx.IndexFile(filepath.Join(dir, s.file)))
			}
			fresh, _ := index(t, files)
			want := calls(fresh)
			require.Contains(t, want["one"], lib+"::Range.has")
			assert.Equal(t, want, calls(idx))
		})
	}

	for _, tc := range []struct{ name, file, body, second string }{
		{"the caller", app, note + use, lib + "::Range.has_L5"},
		{"the class", lib, both + note, lib + "::Range.has_L5"},
		{"the class, methods on other lines", lib, note + both, lib + "::Range.has_L6"},
	} {
		t.Run("a type analysis has named the overload, "+tc.name, func(t *testing.T) {
			idx, dir := index(t, map[string]string{lib: both, app: use})
			for _, e := range idx.Graph().GetOutEdges(app + "::Use.two") {
				if e.To == lib+"::Range.has" {
					e.To, e.Confidence, e.Meta = lib+"::Range.has_L5", 0.95, maps.Clone(e.Meta)
					e.Meta["semantic_source"] = "java-types"
					idx.Graph().ReindexEdges([]graph.EdgeReindex{{Edge: e, OldTo: lib + "::Range.has"}})
				}
			}
			require.Contains(t, calls(idx)["two"], "Range.has_L5")
			bumpMtime(t, filepath.Join(dir, tc.file), tc.body)
			require.NoError(t, idx.IndexFile(filepath.Join(dir, tc.file)))
			assert.Contains(t, calls(idx)["two"], tc.second)
		})
	}
}

// The same in a linked worktree, where a save writes only what differs from the commit.
func TestFirstOverloadAfterASaveInAWorktree(t *testing.T) {
	const lib, app = "lib/Range.java", "app/Use.java"
	registry := func() *parser.Registry {
		reg := parser.NewRegistry()
		reg.Register(languages.NewJavaExtractor())
		return reg
	}
	w := newWorktreeReadBy(t, map[string]string{lib: javaRange, app: javaRangeCalls}, registry)
	for _, s := range []struct{ name, file, body string }{
		{"the caller", app, "// note\n" + javaRangeCalls},
		{"the class", lib, "// note\n" + javaRange},
		{"the class without its second method", lib, "package lib;\n\npublic class Range {\n    public boolean has(int a) { return true; }\n}\n"},
		{"the caller again", app, javaRangeCalls + "// note\n"},
		{"the class with its second method", lib, javaRange},
	} {
		w.save(t, s.file, s.body)
		view := chainMaterialize(t, w.coordinatorFixture)
		clean := builderOpenStore(t, "clean")
		indexWithRegistry(t, clean, w.worktree, registry())
		kindParityCheckAgainst(t, s.name, view.Reader, clean, nil, func() graph.Reader { return nil })
		view.Close()
	}
}
