//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// A save that shifts every later line of the file keeps the file's unchanged
// references bound without re-resolving them, and the file's rows equal a
// whole index of the edited tree. The case the shape-keyed reuse
// (incremental_resolve.go) refuses is the one exercised: one declaration
// calling two different functions of the same name (q.Helper, r.Helper) is an
// ambiguous shape there, and the carry tells them apart by their place in the
// declaration. A rename of a called function in the same save is not
// carried: its callers re-resolve.
func TestPriorBindingsCarryUnchangedReferencesAcrossAReparse(t *testing.T) {
	builderIsolateGit(t)
	root := builderTempDir(t, "prior-bindings")
	builderGit(t, root, "init", "--initial-branch=main")
	builderWriteTree(t, root, map[string]string{
		"go.mod": "module example.test/m\n\ngo 1.23\n",
		"p/a.go": "package p\n\nimport (\n\t\"strings\"\n\n\t\"example.test/m/q\"\n\t\"example.test/m/r\"\n)\n\nfunc First() int {\n\ta := q.Helper()\n\tb := r.Helper()\n\t_ = strings.ToUpper(\"x\")\n\treturn a + b + Local() + Unknown()\n}\n\nfunc Local() int { return 1 }\n\nfunc Second() int {\n\treturn q.Helper() + Local() + Gone() + Later()\n}\n\nfunc Gone() int { return 2 }\n",
		"q/q.go": "package q\n\nfunc Helper() int { return 3 }\n",
		"r/r.go": "package r\n\nfunc Helper() int { return 4 }\n",
	})
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-m", "fixture")
	index := func(logger *zap.Logger) (*graph.Graph, *Indexer) {
		g := graph.New()
		cfg := config.Default().Index
		cfg.Workers = 1
		idx := New(g, builderRegistry(), cfg, zap.NewNop())
		idx.SetRepoPrefix(builderRepoPrefix)
		if logger != nil {
			idx.resolver.SetLogger(logger)
		}
		_, err := idx.Index(root)
		require.NoError(t, err)
		return g, idx
	}
	rows := func(g *graph.Graph) []string {
		var out []string
		for _, e := range g.AllEdges() {
			if e.FilePath == builderRepoPrefix+"/p/a.go" {
				out = append(out, fmt.Sprintf("%s -%s-> %s @%d o=%s c=%.2f l=%s", e.From, e.Kind, e.To, e.Line, e.Origin, e.Confidence, e.ConfidenceLabel))
			}
		}
		sort.Strings(out)
		return out
	}
	// A semantic pass confirmed First's call to q.Helper (origin, confidence
	// and label together); the carry must keep all three.
	confirm := func(g *graph.Graph) {
		for _, e := range g.AllEdges() {
			if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.From, "/p/a.go::First") && strings.HasSuffix(e.To, "/q/q.go::Helper") {
				semantic.ConfirmEdge(e, "go-types")
				return
			}
		}
		t.Fatal("no call from First to q.Helper")
	}
	core, logs := observer.New(zap.InfoLevel)
	g, idx := index(zap.New(core))
	confirm(g)
	logs.TakeAll()

	// A declaration inserted above First shifts every later line; Gone is
	// renamed, so Second's call to it must not carry.
	aPath := filepath.Join(root, "p", "a.go")
	bumpMtime(t, aPath, "package p\n\nimport (\n\t\"strings\"\n\n\t\"example.test/m/q\"\n\t\"example.test/m/r\"\n)\n\nfunc Zero() int { return 0 }\n\nfunc First() int {\n\ta := q.Helper()\n\tb := r.Helper()\n\t_ = strings.ToUpper(\"x\")\n\treturn a + b + Local() + Unknown()\n}\n\nfunc Local() int { return 1 }\n\nfunc Second() int {\n\treturn q.Helper() + Local() + Gone2() + Later()\n}\n\nfunc Gone2() int { return 2 }\n\nfunc Later() int { return 5 }\n")
	_, err := idx.IncrementalReindexPaths(root, []string{aPath})
	require.NoError(t, err)

	carried := 0
	for _, entry := range logs.FilterMessage("resolver: incremental phase complete").All() {
		if entry.ContextMap()["phase"] == "carry_prior_bindings" {
			carried += int(entry.ContextMap()["carried"].(int64))
		}
	}
	require.Positive(t, carried, "no reference carried its prior binding across the reparse")
	// Later, unresolved before, is declared by the edit and must bind.
	fresh, _ := index(nil)
	confirm(fresh)
	require.Equal(t, rows(fresh), rows(g), "the carried rows must equal a whole index of the edited tree")
	require.Contains(t, strings.Join(rows(g), "\n"), "-calls-> "+builderRepoPrefix+"/p/a.go::Later", "the reference the edit made resolvable is bound")
}

// A file whose argument `Handle` becomes the assertion `v.(Handle)` on the same
// line had a read there and now has an extracted reference. The carry gives the
// new edge the old binding, but not the old edge's claim to be a promoted read:
// when the guard later rejects a bind, the edge must stay a reference, as in a
// whole index of the same tree.
func TestPriorBindingOfAReadLeavesAnExtractedReferenceAReference(t *testing.T) {
	root := builderTempDir(t, "carried-read")
	callerSource := func(argument string) string {
		// The second use gives Caller two references named Handle with different
		// targets, which only their lines tell apart.
		return "package p\n\nfunc Caller(v any) {\n\tuse(" + argument + ")\n\tuse(conn.Handle)\n}\n"
	}
	builderWriteTree(t, root, map[string]string{
		"go.mod":      "module example.test/m\n\ngo 1.23\n",
		"p/caller.go": callerSource("Handle"),
		"p/decl.go":   "package p\n\ntype T struct{}\n\nvar conn T\n\nfunc use(any) {}\n\nfunc (T) Handle() {}\n\nfunc Handle() {}\n",
		"r/r.go":      "package r\n\nfunc Handle() {}\n",
	})
	core, logs := observer.New(zap.InfoLevel)
	index := func(logger *zap.Logger) (*graph.Graph, *Indexer) {
		g := graph.New()
		cfg := config.Default().Index
		cfg.Workers = 1
		idx := New(g, builderGoRegistry(), cfg, zap.NewNop())
		idx.SetRepoPrefix(builderRepoPrefix)
		idx.resolver.SetLogger(logger)
		_, err := idx.Index(root)
		require.NoError(t, err)
		return g, idx
	}
	site := func(g *graph.Graph) *graph.Edge {
		t.Helper()
		var rows []*graph.Edge
		for _, e := range g.GetOutEdges(builderRepoPrefix + "/p/caller.go::Caller") {
			if e.Line == 4 && (e.Kind == graph.EdgeReads || e.Kind == graph.EdgeReferences) {
				rows = append(rows, e)
			}
		}
		require.Len(t, rows, 1, "the site holds one row")
		return rows[0]
	}
	edit := func(idx *Indexer, name, source string) {
		t.Helper()
		path := filepath.Join(root, "p", name)
		bumpMtime(t, path, source)
		_, err := idx.IncrementalReindexPaths(root, []string{path})
		require.NoError(t, err)
	}

	g, idx := index(zap.New(core))
	bound := builderRepoPrefix + "/p/decl.go::Handle"
	require.Equal(t, bound, site(g).To)
	logs.TakeAll()

	edit(idx, "caller.go", callerSource("v.(Handle)"))
	require.Equal(t, bound, site(g).To)
	carried := int64(0)
	for _, entry := range logs.FilterMessage("resolver: incremental phase complete").All() {
		if entry.ContextMap()["phase"] == "carry_prior_bindings" {
			carried += entry.ContextMap()["carried"].(int64)
		}
	}
	require.Positive(t, carried, "the edited reference must take its prior binding")

	// Only package r, which the caller does not import, still declares Handle.
	edit(idx, "decl.go", "package p\n\ntype T struct{}\n\nvar conn T\n\nfunc use(any) {}\n")
	whole, _ := index(zap.NewNop())
	want, got := site(whole), site(g)
	for _, e := range []*graph.Edge{want, got} {
		require.Equal(t, true, e.Meta["guard_reverted"], "the guard must have reverted the bind, got %s -> %s", e.Kind, e.To)
	}
	require.Equal(t, graph.EdgeReferences, want.Kind)
	require.Equal(t, want.Kind, got.Kind, "the edited tree's edge must have the kind a whole index gives it")
	require.Equal(t, want.To, got.To)
}
