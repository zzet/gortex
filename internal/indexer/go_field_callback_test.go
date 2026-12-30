//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/goanalysis"
)

const shopSource = `package shop

import "example.com/app/store"

type Item struct {
	Weight int
	label string
	Rank int
	hidden int
}

func label(i Item) string { return "x" }
func apply(...any) {}
func heavier(a, b int) int { return max(a, b) }

func compare(a, b Item) int {
	store.New()
	return heavier(a.Weight, b.Weight)
}
func show(i Item) { print(i.label) }
func rank(i Item) { apply(i.Rank) }
func price(b *store.Box) { apply(b.Price) }
func private(i Item) { apply(i.hidden) }
func real(box *store.Box) { apply(label, box.Weight) }
func both(i Item, box *store.Box) {
	apply(i.Weight, i.label)
	apply(box.Weight, label)
}
func together(i Item, box *store.Box) { apply(i.Weight, box.Weight, i.label, label) }
type H struct{ label func() }
func handler(h H) { apply(h.label) }
type W struct{ *store.Box }
func promoted(w W) { apply(w.Weight) }
`

func shopTree() map[string]string {
	return map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.22\n",
		"store/store.go": `package store
type Box struct{ Price int }
func (b *Box) Weight() int { return 1 }
func New() *Box { return &Box{} }
func hidden() {}
`,
		"shop/other.go": `package shop
type Tag struct{}
func (Tag) Price() int { return 1 }
func Rank() {}
`,
		"shop/shop.go": shopSource,
		// The extractor still sees this file, but it is outside the default build.
		"shop/excluded.go": `//go:build excluded

package shop
func fallback(i Item) { apply(i.Rank) }
`,
	}
}

// Check references, not calls. go/types also records a use of a function
// value as a call, which alone would hide the loss of its registration.
func checkShopCallbacks(t *testing.T, g graph.Reader, prefix, body string, checked, first bool) {
	t.Helper()
	shop, store := prefix+"/shop/shop.go::", prefix+"/store/store.go::Box."
	other := prefix + "/shop/other.go::"
	check := func(from, to, at string, want bool) {
		t.Helper()
		var lines []int
		for _, e := range g.GetOutEdges(shop + from) {
			if e.Kind == graph.EdgeReferences && e.To == to {
				lines = append(lines, e.Line)
			}
		}
		if !want {
			if len(lines) != 0 {
				t.Errorf("%s -> %s at %v, want no reference", from, to, lines)
			}
			return
		}
		before, _, found := strings.Cut(body, at)
		require.True(t, found, "missing fixture site %q", at)
		line := 1 + strings.Count(before, "\n")
		if len(lines) != 1 || lines[0] != line {
			t.Errorf("%s -> %s at %v, want line %d", from, to, lines, line)
		}
	}
	check("compare", store+"Weight", "return heavier", !checked)
	check("show", shop+"label", "func show", !checked)
	check("rank", other+"Rank", "func rank", !checked)
	check("price", other+"Tag.Price", "func price", !checked)
	check("private", prefix+"/store/store.go::hidden", "func private", false)
	check("handler", shop+"label", "apply(h.label)", !checked)
	check("promoted", store+"Weight", "apply(w.Weight)", true)
	for _, target := range []string{shop + "label", store + "Weight"} {
		check("real", target, "func real", true)
		check("together", target, "func together", true)
	}
	if checked {
		if strings.Contains(body, "apply(label)") {
			check("both", store+"Weight", "", false)
			check("both", shop+"label", "apply(label)", true)
		} else {
			check("both", store+"Weight", "apply(box.Weight", true)
			check("both", shop+"label", "apply(box.Weight", true)
		}
	}
	if checked && first {
		for from, target := range map[string]string{
			"compare": shop + "Item.Weight", "show": shop + "Item.label",
			"rank": shop + "Item.Rank", "price": store + "Price",
		} {
			var found bool
			for _, e := range g.GetOutEdges(shop + from) {
				if e.Kind == graph.EdgeReferences && e.To == target && e.Origin == graph.OriginLSPResolved {
					found = true
				}
			}
			if !found {
				t.Errorf("%s has no compiler reference to %s", from, target)
			}
		}
	}
}

func saveShopFile(t *testing.T, mi *MultiIndexer, root, file, source string, paths bool) {
	t.Helper()
	path := filepath.Join(root, "shop", file)
	writeFile(t, path, source)
	var result *IndexResult
	var err error
	if paths {
		result, err = mi.GetIndexer("repo").IncrementalReindexPaths(root, []string{path})
	} else {
		result, err = mi.IncrementalReindexRepo("repo", []string{path})
	}
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
}

// A comment-only save must preserve the prior's field suppressions even
// before the compiler has marked the freshly extracted candidates again.
func checkShopFieldsBeforeEnrichment(t *testing.T, g graph.Reader) {
	t.Helper()
	for _, from := range []string{"compare", "show", "rank", "price", "handler"} {
		for _, e := range g.GetOutEdges("repo/shop/shop.go::" + from) {
			if e.Kind == graph.EdgeReferences && e.Meta["via"] == "callback_registration" {
				t.Errorf("%s -> %s at line %d, want no callback before deferred enrichment", from, e.To, e.Line)
			}
		}
	}
}

func TestGoFieldCallbacksAcrossSaves(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, tc := range []struct {
		name                   string
		sqlite, paths, checked bool
	}{
		{"repo", true, false, true},
		{"paths", true, true, true},
		{"memory", false, false, true},
		{"watch", true, false, true},
		{"ast_only", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for file, source := range shopTree() {
				writeFileMk(t, filepath.Join(root, file), source)
			}
			var types []*semantic.Manager
			if tc.name == "watch" {
				mgr := semantic.NewManager(semantic.Config{Enabled: true, EnrichOnWatch: true}, zap.NewNop())
				mgr.RegisterProvider(goanalysis.NewProvider(goanalysis.ModeTypeCheck, false, zap.NewNop()))
				t.Cleanup(func() { require.NoError(t, mgr.Close()) })
				types = append(types, mgr)
			} else if tc.checked {
				types = append(types, goTypesManager(t))
			}
			var g graph.Store = graph.New()
			if tc.sqlite {
				_, g = newSQLiteIndexer(t)
			}
			mi := fnValueMultiIndexer(t, root, g, types...)
			idx := mi.GetIndexer("repo")
			body := strings.Replace(shopSource, "store.New()", "_ = store.New()", 1)
			moved := "// moved\n" + body
			spaced := strings.Replace(moved, "apply(box.Weight", "// inserted\n\tapply(box.Weight", 1)
			for i, edit := range []struct{ name, source string }{
				{"first", shopSource},
				{"comment", shopSource + "\n// save\n"},
				{"body", body},
				{"moved", moved},
				{"insert_line", spaced},
				{"remove_method", strings.Replace(spaced, "apply(box.Weight, label)", "apply(label)", 1)},
			} {
				if i != 0 {
					saveShopFile(t, mi, root, "shop.go", edit.source, tc.paths)
					if idx.semanticMgr != nil && !idx.semanticMgr.EnrichesOnWatch() {
						if edit.name == "comment" {
							checkShopFieldsBeforeEnrichment(t, g)
						}
						require.NoError(t, idx.runDeferredEnrichErr(t.Context(), false))
					}
				}
				t.Run(edit.name, func(t *testing.T) {
					checkShopCallbacks(t, g, "repo", edit.source, tc.checked, i == 0)
					var fallback bool
					for _, e := range g.GetOutEdges("repo/shop/excluded.go::fallback") {
						if e.Kind == graph.EdgeReferences && e.To == "repo/shop/other.go::Rank" && e.Origin == graph.OriginASTInferred {
							fallback = true
						}
					}
					require.True(t, fallback, "keep the guess outside the compiler's build")
				})
			}
		})
	}
}

func TestGoFieldCallbacksCallableAddedLater(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, tc := range []struct {
		name          string
		sqlite, paths bool
	}{
		{"sqlite/repo", true, false},
		{"sqlite/paths", true, true},
		{"memory/repo", false, false},
		{"memory/paths", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tree := shopTree()
			other := tree["shop/other.go"]
			tree["shop/other.go"] = strings.Replace(other, "func Rank() {}", "", 1)
			for file, source := range tree {
				writeFileMk(t, filepath.Join(root, file), source)
			}
			var g graph.Store = graph.New()
			if tc.sqlite {
				_, g = newSQLiteIndexer(t)
			}
			mi := fnValueMultiIndexer(t, root, g, goTypesManager(t))
			idx := mi.GetIndexer("repo")
			// Leave a freshly checked placeholder in shop.go before a different
			// file introduces a callable with the field's name.
			saveShopFile(t, mi, root, "shop.go", shopSource+"\n// save\n", tc.paths)
			require.NoError(t, idx.runDeferredEnrichErr(t.Context(), false))
			const from = "repo/shop/shop.go::rank"
			const target = "repo/shop/other.go::Rank"
			require.Nil(t, g.GetNode(target))
			marked := slices.ContainsFunc(g.GetOutEdges(from), func(e *graph.Edge) bool {
				return e.To == graph.FnValuePlaceholderMarker+"Rank" && e.Meta["fn_value_field"] == true
			})
			if !marked {
				t.Error("Rank placeholder missing compiler field marker before adding Rank")
			}
			saveShopFile(t, mi, root, "other.go", other, tc.paths)
			require.NoError(t, idx.runDeferredEnrichErr(t.Context(), false))
			require.NotNil(t, g.GetNode(target))
			checkShopCallbacks(t, g, "repo", shopSource, true, false)
			// A scoped save can skip shop.go. A full pass revisits every placeholder.
			resolver.ResolveFnValueCallbacks(g)
			checkShopCallbacks(t, g, "repo", shopSource, true, false)
		})
	}
}

// A sparse checkout runs the framework pass before the compiler gets the
// generation. Its registrations must agree with a clean, enriched index.
func TestGoFieldCallbacksInCheckout(t *testing.T) {
	f, c, _ := semanticGoChainFixture(t, shopTree(), false)
	coordinatorReconcile(t, c)
	body := strings.Replace(shopSource, "store.New()", "_ = store.New()", 1)
	writeFile(t, filepath.Join(f.worktree, "shop", "shop.go"), body)
	out := coordinatorReconcile(t, c)
	require.True(t, goTypesRan(out.DirtyWork))
	view := chainMaterialize(t, f)
	defer view.Close()
	checkShopCallbacks(t, view.Reader, builderRepoPrefix, body, true, true)
}
