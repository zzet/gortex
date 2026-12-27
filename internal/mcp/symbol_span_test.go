//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

func TestRustProjectedDeclarationSpans(t *testing.T) {
	selectedProjectionRegistry(t)
	const declaration = `#[doc = "before"]
#[inline]
pub fn
combine<T, U>(left: T, right: U) -> Pair<T, U> { Pair { left, right } }`
	const src = `#[derive(Clone, Debug)]
pub struct Pair<T, U> { pub left: T, pub(crate) right: U }
` + declaration + `
pub enum
Choice { #[doc = "First"] First(u8), Second(u16) }
pub trait Render {}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "pair.rs")
	require.NoError(t, os.WriteFile(path, []byte(src), 0o644))
	g := graph.New()
	registry := parser.NewRegistry()
	registry.Register(languages.NewRustExtractor())
	idx := indexer.New(g, registry, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	ctx := t.Context()
	for id, want := range map[string]string{
		"Pair":          "pub struct Pair<T, U>",
		"Pair.left":     "pub left: T",
		"Pair.right":    "pub(crate) right: U",
		"Choice":        "pub enum Choice",
		"Choice.First":  "First(u8)",
		"Choice.Second": "Second(u16)",
		"Render":        "pub trait Render",
	} {
		stored := g.GetNode("pair.rs::" + id)
		require.NotNil(t, stored, id)
		require.Equal(t, want, stored.RetrievalMetadata().Signature, id)
	}
	require.Empty(t, g.GetNode("pair.rs::Choice").RetrievalMetadata().Doc, "combine's #[doc] belongs only to combine")
	node := g.GetNode("pair.rs::combine")
	require.NotNil(t, node)
	require.Equal(t, 6, node.StartLine)
	source, err := srv.readNodeSource(ctx, node, path)
	require.NoError(t, err)
	fragment := "#[doc = \"before\"]\n#[inline]\npub fn\ncombine"
	edit, err := locateSymbolEdit(source.content, source.startLine, source.endLine, fragment)
	require.NoError(t, err)
	require.Equal(t, strings.Index(src, fragment), edit.start)

	before, err := idx.ProjectSource(ctx, path, []byte(src))
	require.NoError(t, err)
	changed := strings.Replace(src, "before", "after!", 1)
	after, err := idx.ProjectSource(ctx, path, []byte(changed))
	require.NoError(t, err)
	delta := buildFileSymbolDelta([]byte(src), []byte(changed), fileViewSymbols(before.Nodes), fileViewSymbols(after.Nodes), true)
	require.Equal(t, "available", delta.State, delta.Reason)
	require.Len(t, delta.Symbols, 1)
	require.Equal(t, node.ID, delta.Symbols[0].ID)

	read, err := srv.handleGetSymbolSource(ctx, makeReq("get_symbol_source", map[string]any{
		"id": node.ID, "context_lines": 0, "format": "json",
	}))
	require.NoError(t, err)
	whole := extractTextResult(t, read)["source"]
	require.Equal(t, declaration, whole)

	// A replacement of the returned source owns the attributes too.
	const replacement = "pub fn combine() {}"
	srv.SetWatcher(mutationTestWatcher{})
	result, err := srv.handleEditSymbol(ctx, makeReq("edit_symbol", map[string]any{
		"id": node.ID, "old_source": whole, "new_source": replacement, "format": "json",
	}))
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, strings.Replace(src, declaration, replacement, 1), string(written))
}

func TestRustProjectedClosureOwnership(t *testing.T) {
	owner := &graph.Node{ID: "lib.rs::run", Kind: graph.KindFunction, Language: "rust", StartLine: 1, EndLine: 4, EndColumn: 1}
	closure := &graph.Node{ID: "lib.rs::run.callback", Kind: graph.KindClosure, Language: "rust", StartLine: 2, EndLine: 2, EndColumn: 25}
	index := &fileSymbolIndex{syms: []*graph.Node{owner, closure}}
	index.finalise()
	require.Same(t, closure, index.smallestEnclosing(2))
	require.Equal(t, []*graph.Node{owner}, exploreSourceRangeDefinitions(index, 2, 2))

	// A closure sharing the declaration line must not make its owner ambiguous.
	closure.StartLine = 1
	index.finalise()
	require.Equal(t, []*graph.Node{owner}, exploreSourceRangeDefinitions(index, 1, 1))
}

func TestRustProjectedIteratorNameOwnership(t *testing.T) {
	const path = "iter.rs"
	const src = `#[derive(Debug, Clone)]
struct West; struct East;
impl Iterator for West { type Item = u8; #[inline] fn next(&mut self) -> Option<u8> { None } } impl Iterator for East { type Item = u8; #[inline] fn next(&mut self) -> Option<u8> { None } } fn unrelated() {}
fn previous() {
} #[inline] fn selected() {
}
`
	extracted, err := languages.NewRustExtractor().Extract(path, []byte(src))
	require.NoError(t, err)
	defer extracted.ReleaseTree()
	base := graph.New()
	layer := graph.NewOverlayLayer()
	layer.MarkFile(path, false)
	for _, n := range extracted.Nodes {
		layer.AddNode(path, n)
	}
	ctx := WithOverlayView(t.Context(), graph.NewOverlaidView(base, layer))
	srv := &Server{graph: base}
	index := srv.buildFileSymbolIndexForPathsContext(ctx, map[string]struct{}{path: {}})[path]
	require.NotNil(t, index)
	require.Empty(t, exploreSourceRangeDefinitions(index, 1, 1), "derive targets are not declarations")
	require.Empty(t, exploreSourceRangeDefinitions(index, 3, 3), "a line alone cannot choose between the impls")
	hits := exploreSourceRangeDefinitions(index, 5, 5)
	require.Len(t, hits, 1)
	require.Equal(t, "iter.rs::selected", hits[0].ID)
	index.strictAttribution = true
	line := strings.Split(src, "\n")[2]
	id, _ := index.findText(3, line, "unrelated")
	require.Equal(t, "iter.rs::unrelated", id)
	id, _ = index.findText(3, line, "next")
	require.Empty(t, id)

	matches, err := astquery.RunOnSource(ctx, astquery.Options{Pattern: "(function_item name: (identifier) @match)"}, path, "rust", []byte(src))
	require.NoError(t, err)
	srv.enrichASTMatchesContext(ctx, matches.Matches)
	var ids []string
	for _, match := range matches.Matches {
		if match.Text == "next" {
			ids = append(ids, match.SymbolID)
		}
	}
	require.Equal(t, []string{"iter.rs::West.next", "iter.rs::East.next"}, ids)
}

func TestLocateSymbolEdit(t *testing.T) {
	src := repeatedFragmentSource
	secondAt := strings.Index(src, "func second")
	crlf := strings.ReplaceAll(src, "\n", "\r\n")

	cases := []struct {
		name       string
		content    string
		start, end int
		fragment   string
		want       string // the bytes the span covers
		after      int    // the span starts at or after this offset
		normalized bool
		err        error
	}{
		{name: "first", content: src, start: 3, end: 5, fragment: "return nil", want: "return nil"},
		{name: "second", content: src, start: 8, end: 10, fragment: "return nil", want: "return nil", after: secondAt},
		{name: "doc comment above", content: src, start: 8, end: 10, fragment: "// second documents itself.\nfunc second", want: "// second documents itself.\nfunc second"},
		{name: "crlf region", content: crlf, start: 8, end: 10, fragment: "error {\n\treturn nil", want: "error {\r\n\treturn nil", normalized: true},
		{name: "repeated inside the symbol", content: "package p\n\nfunc both() {\n\tx++\n\tx++\n}\n", start: 3, end: 6, fragment: "x++", err: errEditFragmentRepeated},
		{name: "outside the symbol", content: src, start: 3, end: 5, fragment: "func second", err: errEditFragmentNotFound},
		{name: "range past the end", content: src, start: 8, end: 20, fragment: "return nil", err: errSymbolRangeOutsideFile},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := locateSymbolEdit(tc.content, tc.start, tc.end, tc.fragment)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, tc.content[got.start:got.end])
			require.GreaterOrEqual(t, got.start, tc.after)
			require.Equal(t, tc.normalized, got.normalized)
		})
	}
}

// TestSymbolEditFollowsLineShiftPastRepeatedFragment covers the edit that
// lands in the wrong function: another session's edit shifted the file, so
// the stored range of second now covers first's body, where the fragment
// also occurs exactly once. Resolving the range against the bytes read under
// the lock keeps the edit in second.
func TestSymbolEditFollowsLineShiftPastRepeatedFragment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.go")
	src := strings.Replace(repeatedFragmentSource, "// second documents itself.\n", "", 1)
	require.NoError(t, os.WriteFile(path, []byte(src), 0o644))
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	ctx := context.Background()

	node := srv.engineFor(ctx).GetSymbol("sample.go::second")
	require.NotNil(t, node)
	require.Equal(t, [2]int{7, 9}, [2]int{node.StartLine, node.EndLine})

	shifted := strings.Replace(src, "func first", "// a\n// b\n// c\nfunc first", 1)
	secondAt := strings.Index(shifted, "func second")
	stale, err := locateSymbolEdit(shifted, node.StartLine, node.EndLine, "\treturn nil")
	require.NoError(t, err)
	require.Less(t, stale.start, secondAt, "the stored range alone lands the edit in first")

	start, end, err := srv.nodeLinesIn(ctx, node, []byte(shifted))
	require.NoError(t, err)
	require.Equal(t, [2]int{10, 12}, [2]int{start, end})
	edit, err := locateSymbolEdit(shifted, start, end, "\treturn nil")
	require.NoError(t, err)
	require.Greater(t, edit.start, secondAt)
}
