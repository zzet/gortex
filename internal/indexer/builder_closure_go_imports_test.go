//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

const goImportFixtureModule = "module example.com/m\n\ngo 1.22\n\nrequire example.org/sdk v1.0.0\n"

// goImportFixtureTree is a module whose package internal/mcp has twelve files,
// plus the given files.
func goImportFixtureTree(extra map[string]string) map[string]string {
	tree := map[string]string{"go.mod": goImportFixtureModule}
	for i := range 12 {
		tree[fmt.Sprintf("internal/mcp/part%02d.go", i)] = fmt.Sprintf(
			"package mcp\n\ntype part%02d struct{ path string }\n\nfunc (p *part%02d) only%02d() string { return p.path }\n", i, i, i)
	}
	maps.Copy(tree, extra)
	return tree
}

// assertLinksAsWholeIndex requires the layer over its base to hold the edges of
// an index of the whole target tree, and names only the ones that differ. Edges
// between nodes without a file, a dependency's symbol and its module, are left
// out: a layer does not store them, whatever it reads.
func assertLinksAsWholeIndex(t *testing.T, got closureCase) {
	t.Helper()
	inFiles := func(edges []*graph.Edge) []string {
		return builderRenderEdges(slices.DeleteFunc(edges, func(edge *graph.Edge) bool { return edge.FilePath == "" }))
	}
	layer, whole := inFiles(got.composed.AllEdges()), inFiles(got.flat.AllEdges())
	for _, edge := range layer {
		if _, found := slices.BinarySearch(whole, edge); !found {
			t.Errorf("only in the layer: %s", edge)
		}
	}
	for _, edge := range whole {
		if _, found := slices.BinarySearch(layer, edge); !found {
			t.Errorf("only in the whole index: %s", edge)
		}
	}
	if len(layer) != len(whole) {
		t.Errorf("the layer has %d edges, the whole index %d", len(layer), len(whole))
	}
}

// TestClosureReadsOnlyTheFilesAGoImportReaches: a changed file's Go imports
// bring in the files the imports and the names used through them bind to, not
// every file of every directory with the same last segment. The layer has to
// link exactly as an index of the whole tree does.
func TestClosureReadsOnlyTheFilesAGoImportReaches(t *testing.T) {
	const (
		first  = "internal/mcp/part00.go"
		second = "internal/mcp/part01.go"
	)
	for _, tc := range []struct {
		name          string
		before, after map[string]string // on top of the fixture; "" in after deletes
		reads         []string
		skips         []string
	}{
		{
			name:  "a package of another module with the same last segment",
			after: map[string]string{"app/new.go": "package app\n\nimport \"example.org/sdk/mcp\"\n\nfunc Serve() { mcp.Listen() }\n"},
			reads: []string{first, second},
			skips: []string{"internal/mcp/part02.go", "internal/mcp/part11.go"},
		},
		{
			name:   "a function called through the import",
			before: map[string]string{"internal/mcp/zlisten.go": "package mcp\n\nfunc Listen() int { return 1 }\n"},
			after:  map[string]string{"app/new.go": "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Serve() int { return mcp.Listen() }\n"},
			reads:  []string{first, second, "internal/mcp/zlisten.go"},
			skips:  []string{"internal/mcp/part02.go", "internal/mcp/part11.go"},
		},
		{
			name: "a method of the type that a constructor returns",
			before: map[string]string{
				"internal/mcp/znew.go":    "package mcp\n\nfunc New() *Server { return nil }\n",
				"internal/mcp/zserver.go": "package mcp\n\ntype Server struct{ Core }\n",
				"internal/mcp/zcore.go":   "package mcp\n\ntype Core struct{}\n\nfunc (c *Core) Run() int { return 1 }\n",
			},
			after: map[string]string{"app/new.go": "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Serve() int {\n\ts := mcp.New()\n\treturn s.Run()\n}\n"},
			reads: []string{first, "internal/mcp/znew.go", "internal/mcp/zserver.go", "internal/mcp/zcore.go"},
			skips: []string{"internal/mcp/part02.go", "internal/mcp/part11.go"},
		},
		{
			name:   "a method of a type that another file of the package declares",
			before: map[string]string{"internal/mcp/zserver.go": "package mcp\n\ntype Server struct{}\n"},
			after:  map[string]string{"internal/mcp/added.go": "package mcp\n\nfunc (s *Server) Depth() int { return 1 }\n"},
			reads:  []string{"internal/mcp/zserver.go"},
			skips:  []string{"internal/mcp/part02.go", "internal/mcp/part11.go"},
		},
		{
			name: "an import that a file already had, next to an added file",
			before: map[string]string{
				"internal/mcp/zlisten.go": "package mcp\n\nfunc Listen() int { return 1 }\n",
				"app/old.go":              "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Old() int { return mcp.Listen() }\n",
			},
			after: map[string]string{
				"app/old.go": "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Old() int { return mcp.Listen() + 1 }\n",
				"app/new.go": "package app\n\nfunc New() int { return Old() }\n",
			},
			reads: []string{first, "internal/mcp/zlisten.go"},
			skips: []string{"internal/mcp/part02.go", "internal/mcp/part11.go"},
		},
		{
			name: "the commit adds a file in front of the one the import binds to",
			before: map[string]string{
				"internal/mcp/zlisten.go": "package mcp\n\nfunc Listen() int { return 1 }\n",
				"app/old.go":              "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Old() int { return mcp.Listen() }\n",
			},
			after: map[string]string{
				"app/old.go":            "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Old() int { return mcp.Listen() + 1 }\n",
				"internal/mcp/aaaaa.go": "package mcp\n\nfunc Early() {}\n",
			},
			reads: []string{first, "internal/mcp/zlisten.go"},
			skips: []string{"internal/mcp/part02.go", "internal/mcp/part11.go"},
		},
		{
			name: "the commit deletes the file the import binds to",
			before: map[string]string{
				"app/old.go": "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Old() { mcp.Listen() }\n",
			},
			after: map[string]string{
				"app/old.go": "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Old() { mcp.Listen(); mcp.Listen() }\n",
				first:        "",
			},
			reads: []string{second, "internal/mcp/part02.go"},
			skips: []string{"internal/mcp/part03.go", "internal/mcp/part11.go"},
		},
		{
			name: "the commit adds a second package with the same last segment",
			before: map[string]string{
				"internal/mcp/zlisten.go": "package mcp\n\nfunc Listen() int { return 1 }\n",
				"app/old.go":              "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Old() int { return mcp.Listen() }\n",
			},
			after: map[string]string{
				"app/old.go":       "package app\n\nimport \"example.com/m/internal/mcp\"\n\nfunc Old() int { return mcp.Listen() + 1 }\n",
				"client/mcp/a.go":  "package mcp\n\nfunc Listen() int { return 2 }\n",
				"client/client.go": "package client\n\nimport \"example.com/m/client/mcp\"\n\nfunc Use() int { return mcp.Listen() }\n",
			},
			reads: []string{first, "internal/mcp/zlisten.go"},
			skips: []string{"internal/mcp/part02.go", "internal/mcp/part11.go"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := goImportFixtureTree(tc.before)
			after := maps.Clone(before)
			maps.Copy(after, tc.after)
			maps.DeleteFunc(after, func(_, content string) bool { return content == "" })
			got := buildClosureCase(t, before, after)
			assertClosureCarries(t, got.report, tc.reads...)
			for _, path := range tc.skips {
				if slices.Contains(got.report.ClosurePaths, path) {
					t.Errorf("the closure carries %q, which nothing in the change reaches; it carries %v", path, got.report.ClosurePaths)
				}
			}
			if got.report.ClosureTruncated {
				t.Error("the closure is truncated")
			}
			assertLinksAsWholeIndex(t, got)
		})
	}
}

// TestClosureKeepsTheWholeDirectoryOfOtherImports: only Go binds an import to
// one file of a directory.
func TestClosureKeepsTheWholeDirectoryOfOtherImports(t *testing.T) {
	before := map[string]string{"app/old.cpp": "int old() { return 1; }\n"}
	var directory []string
	for i := range 6 {
		name := fmt.Sprintf("lib/shapes/part%02d.h", i)
		before[name] = fmt.Sprintf("#pragma once\nint part%02d();\nint more%02d();\n", i, i)
		directory = append(directory, name)
	}
	after := maps.Clone(before)
	after["app/new.cpp"] = "#include <shapes>\n\nint fresh() { return 1; }\n"
	got := buildClosureCase(t, before, after)
	assertClosureCarries(t, got.report, directory...)
}

// TestClosureIgnoresFieldsForAGoBareName: a Go bare name never means a field,
// so a file with only a field of that name is not read. A selector can.
func TestClosureIgnoresFieldsForAGoBareName(t *testing.T) {
	before := map[string]string{
		"go.mod":      goImportFixtureModule,
		"a/fields.go": "package a\n\ntype Row struct{ cursor int }\n",
		"b/fields.go": "package b\n\ntype Row struct{ Offset int }\n",
		"app/old.go":  "package app\n\nfunc Old() {}\n",
	}
	after := maps.Clone(before)
	after["app/new.go"] = "package app\n\nfunc New() int {\n\tuse(cursor)\n\treturn open().Offset\n}\n"
	got := buildClosureCase(t, before, after)
	if slices.Contains(got.report.ClosurePaths, "a/fields.go") {
		t.Errorf("a bare name brought in a file with only a field of that name: %v", got.report.ClosurePaths)
	}
	assertLinksAsWholeIndex(t, got)
}

// TestClosureReadsTheTypeOfADependentsMethod: a file that is linked again
// because it calls the changed function also has a method, whose type another
// file of the package declares.
func TestClosureReadsTheTypeOfADependentsMethod(t *testing.T) {
	before := map[string]string{
		"go.mod":        goImportFixtureModule,
		"lib/lib.go":    "package lib\n\nfunc Shape(a int) int { return a }\n",
		"app/caller.go": "package app\n\nimport \"example.com/m/lib\"\n\nfunc (s *Server) Run() int { return lib.Shape(1) }\n",
		"app/server.go": "package app\n\ntype Server struct{}\n",
	}
	after := maps.Clone(before)
	after["lib/lib.go"] = "package lib\n\nfunc Shape(a int, more ...string) string { return more[a] }\n"
	got := buildClosureCase(t, before, after)
	assertClosureCarries(t, got.report, "app/caller.go", "app/server.go")
	assertLinksAsWholeIndex(t, got)
}

func TestClosureNameUseAdmits(t *testing.T) {
	for _, kind := range []graph.NodeKind{graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindField, graph.KindVariable} {
		if !closureNameAny.admits(kind) || !(closureNameAny | closureNameBare).admits(kind) {
			t.Errorf("a name that is not only a bare one leaves out %s", kind)
		}
		if got, want := closureNameBare.admits(kind), !resolver.GoBareNameIgnores(kind); got != want {
			t.Errorf("a bare name admits %s = %v, want %v", kind, got, want)
		}
	}
	if closureNameBare.admits(graph.KindField) {
		t.Error("a bare name admits a field")
	}
}

func TestGoImportRepresentatives(t *testing.T) {
	walk := &closureWalk{
		req:     BuildRequest{RepoPrefix: "repo"},
		deleted: map[string]struct{}{"x/mcp/a.go": {}},
		fileLanguage: map[string]string{
			"repo/x/mcp/a.go": "go", "repo/x/mcp/b.go": "go", "repo/x/mcp/c.go": "go", "repo/x/mcp/d.go": "go",
			"repo/x/mcp/z.py": "python", "repo/y/mcp/q.go": "go",
		},
	}
	got := walk.goImportRepresentatives([]string{
		"repo/y/mcp/q.go", "repo/x/mcp/z.py", "repo/x/mcp/d.go", "repo/x/mcp/c.go", "repo/x/mcp/b.go", "repo/x/mcp/a.go",
	})
	want := []string{"repo/x/mcp/b.go", "repo/x/mcp/c.go", "repo/x/mcp/z.py", "repo/y/mcp/q.go"}
	if !slices.Equal(got, want) {
		t.Errorf("representatives = %v, want %v", got, want)
	}
}
