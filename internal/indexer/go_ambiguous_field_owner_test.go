//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// The fixture's uses of a field named Lane. b ranges over p.Budgets, so the
// extractor cannot name its type; c is a laneConfig parameter. Three types in
// the directory have a Lane field.
const ambiguousFieldLane = `package p

import "slices"

type budgetEvidence struct { Lane string }
type laneConfig struct { Lane string }

func makeLanePlan(p policy, c laneConfig) bool {
	for _, b := range p.Budgets {
		if !slices.Contains(b.Lane, c.Lane) { // collision
			return false
		}
	}
	return true
}

func neutral(c laneConfig) bool {
	return slices.Contains([]string{"smoke"}, c.Lane) // neutral
}

func loneRead(p policy) int {
	n := 0
	for _, b := range p.Budgets {
		n += len(b.Lane) // lone read
	}
	return n
}

func loneWrite(p policy) {
	for _, b := range p.Budgets {
		b.Lane = nil // lone write
	}
}
`

const ambiguousFieldPolicy = `package p

type policy struct { Budgets []budget }
type budget struct { Lane []string }
`

// fieldUseSite is one line that uses Lane, from one caller.
type fieldUseSite struct {
	from string
	line int
}

func lineOf(t *testing.T, src, marker string) int {
	t.Helper()
	for i, l := range strings.Split(src, "\n") {
		if strings.Contains(l, marker) {
			return i + 1
		}
	}
	t.Fatalf("no line holds %q", marker)
	return 0
}

// laneUses returns the targets of the field reads, writes and accesses at
// each site, by kind.
func laneUses(g graph.Store, file string, sites []fieldUseSite) map[fieldUseSite]map[graph.EdgeKind][]string {
	out := make(map[fieldUseSite]map[graph.EdgeKind][]string)
	for _, kind := range []graph.EdgeKind{graph.EdgeReads, graph.EdgeWrites, graph.EdgeAccessesField} {
		for e := range g.EdgesByKind(kind) {
			if e.FilePath != file || !strings.HasSuffix(e.To, ".Lane") {
				continue
			}
			site := fieldUseSite{from: e.From, line: e.Line}
			if !slices.Contains(sites, site) {
				continue
			}
			if out[site] == nil {
				out[site] = make(map[graph.EdgeKind][]string)
			}
			out[site][kind] = append(out[site][kind], e.To)
		}
	}
	return out
}

// indexAmbiguousFieldRoute indexes dir cold on one route: the in-memory
// graph, SQLite through the in-memory shadow, or SQLite written directly
// (the route a large repository or a refused shadow budget takes). Two uses
// on one line share an edge key; the shadow keeps the last payload and the
// direct write keeps the first, so the routes reach different tiers.
func indexAmbiguousFieldRoute(t *testing.T, route, dir string) graph.Store {
	t.Helper()
	var g graph.Store = graph.New()
	switch route {
	case "sqlite-shadow":
		g = newFTSStore(t)
	case "sqlite-direct":
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
		g = newFTSStore(t)
	}
	idx := newTestIndexer(g)
	t.Cleanup(idx.Close)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return g
}

var ambiguousFieldRoutes = []string{"memory", "sqlite-shadow", "sqlite-direct"}

// checkFieldUses holds every Lane read, write and access at the sites to the
// compiler's targets there; an unresolved edge is allowed, a wrong field is
// not. The neutral site must keep its read and its access.
func checkFieldUses(t *testing.T, got map[fieldUseSite]map[graph.EdgeKind][]string, compiler map[fieldUseSite][]string, neutral fieldUseSite) {
	t.Helper()
	for site, byKind := range got {
		for kind, targets := range byKind {
			for _, to := range targets {
				if to != "unresolved::*.Lane" && !slices.Contains(compiler[site], to) {
					t.Errorf("%s at %s:%d targets %s; the compiler binds %v there", kind, site.from, site.line, to, compiler[site])
				}
			}
		}
	}
	want := compiler[neutral]
	require.Len(t, want, 1)
	for _, kind := range []graph.EdgeKind{graph.EdgeReads, graph.EdgeAccessesField} {
		if !slices.Equal(got[neutral][kind], want) {
			t.Errorf("neutral control %s at line %d: %v, want %v", kind, neutral.line, got[neutral][kind], want)
		}
	}
}

// Given a directory where three types have a field Lane, and selector uses
// whose receiver type the extractor cannot name (a range variable), when the
// directory is indexed on any route, then no read, write or field access lands
// on a field the compiler does not bind at that use: an ambiguous use stays
// unresolved, and a typed use (c.Lane) still binds. The compiler's targets come
// from the go/types pass over the same files.
func TestAmbiguousGoFieldOwnerIsNeverElectedByDirectory(t *testing.T) {
	files := map[string]string{"go.mod": "module example.test/lane\n\ngo 1.22\n",
		"lane.go": ambiguousFieldLane, "policy.go": ambiguousFieldPolicy}
	sites := []fieldUseSite{
		{"lane.go::makeLanePlan", lineOf(t, ambiguousFieldLane, "// collision")},
		{"lane.go::neutral", lineOf(t, ambiguousFieldLane, "// neutral")},
		{"lane.go::loneRead", lineOf(t, ambiguousFieldLane, "// lone read")},
		{"lane.go::loneWrite", lineOf(t, ambiguousFieldLane, "// lone write")},
	}
	write := func(t *testing.T) string {
		dir := t.TempDir()
		for rel, body := range files {
			writeFile(t, filepath.Join(dir, rel), body)
		}
		return dir
	}

	// The compiler's own targets: the go/types pass's edges at each site.
	compiler := make(map[fieldUseSite][]string)
	{
		g := newFTSStore(t)
		idx := New(g, builderRegistry(), config.Default().Index, zap.NewNop())
		idx.SetSemanticManager(goTypesManager(t))
		_, err := idx.Index(write(t))
		require.NoError(t, err)
		idx.Close()
		// A read is confirmed where the extractor recorded one.
		for _, kind := range []graph.EdgeKind{graph.EdgeReferences, graph.EdgeReads} {
			for e := range g.EdgesByKind(kind) {
				site := fieldUseSite{from: e.From, line: e.Line}
				if e.Meta["semantic_source"] == "go-types" && strings.HasSuffix(e.To, ".Lane") && slices.Contains(sites, site) {
					compiler[site] = append(compiler[site], e.To)
				}
			}
		}
	}
	for _, site := range sites {
		require.NotEmpty(t, compiler[site], "go/types gave no target at line %d", site.line)
		require.NotContains(t, compiler[site], "lane.go::budgetEvidence.Lane")
	}

	for _, route := range ambiguousFieldRoutes {
		t.Run(route, func(t *testing.T) {
			got := laneUses(indexAmbiguousFieldRoute(t, route, write(t)), "lane.go", sites)
			checkFieldUses(t, got, compiler, sites[1])
		})
	}
}
