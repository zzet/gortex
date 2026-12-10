package store_sqlite

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// The queries below are the previous forms of two frontier reads whose plans
// are now pinned. They return the same rows; only the access path differs.

const legacyContractFileEvictionClosureSQL = `SELECT DISTINCT to_id FROM edges
WHERE from_id IN (SELECT CAST(value AS TEXT) FROM json_each(?))
  AND view_gen = ? AND kind IN (?, ?, ?)`

func legacyCrossRepoRepoQuery(viewGen int64, baseKinds []graph.EdgeKind, repos []string) (string, []any) {
	kinds := anaDedupeEdgeKinds(baseKinds)
	scopeJSON, _ := projectionJSON(repos)
	q := `WITH candidate_edges(id) AS (
  SELECT e.id
  FROM nodes n
  JOIN edges e ON e.from_id = n.id AND e.view_gen = n.view_gen
  WHERE n.repo_prefix IN (SELECT CAST(value AS TEXT) FROM json_each(?))
    AND e.kind IN (` + inPlaceholders(len(kinds)) + `)
  UNION
  SELECT e.id
  FROM nodes n
  JOIN edges e ON e.to_id = n.id AND e.view_gen = n.view_gen
  WHERE n.repo_prefix IN (SELECT CAST(value AS TEXT) FROM json_each(?))
    AND e.kind IN (` + inPlaceholders(len(kinds)) + `)
)
SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line,
       e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo,
       nf.repo_prefix, nt.repo_prefix
FROM candidate_edges ce JOIN edges e ON e.id = ce.id
JOIN nodes nf ON nf.id = e.from_id AND nf.view_gen = e.view_gen
JOIN nodes nt ON nt.id = e.to_id AND nt.view_gen = e.view_gen
	WHERE nf.repo_prefix <> '' AND nt.repo_prefix <> ''
  AND nf.repo_prefix <> nt.repo_prefix
  AND e.view_gen = ?`
	var args []any
	for range 2 {
		args = append(args, scopeJSON)
		for _, kind := range kinds {
			args = append(args, string(kind))
		}
	}
	return q, append(args, viewGen)
}

// newFrontierEquivalenceStore writes three generations of one multi-repository
// graph. Generation 2 differs from its neighbours (another repository for one
// node, an extra cross-repository edge, an extra owner edge), so a read that
// leaks across generations changes its rows.
func newFrontierEquivalenceStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "frontier_equivalence.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, generation := range []int64{1, 2, 3} {
		var nodes []*graph.Node
		var edges []*graph.Edge
		repos := []string{"a", "b", "c", ""}
		for r, repo := range repos {
			for i := range 4 {
				id := fmt.Sprintf("%s/f%d.go::fn%d", repo, i, i)
				nodeRepo := repo
				if generation == 2 && repo == "c" && i == 0 {
					nodeRepo = "a" // c/f0 belongs to a in generation 2 only
				}
				nodes = append(nodes, &graph.Node{ID: id, Name: fmt.Sprintf("fn%d", i), Kind: graph.KindFunction,
					FilePath: fmt.Sprintf("%s/f%d.go", repo, i), RepoPrefix: nodeRepo, Language: "go"})
				next := repos[(r+1)%len(repos)]
				for k, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeImplements, graph.EdgeReferences, graph.EdgeCalls} {
					edges = append(edges, &graph.Edge{From: id, To: fmt.Sprintf("%s/f%d.go::fn%d", next, (i+k)%4, (i+k)%4),
						Kind: kind, FilePath: fmt.Sprintf("%s/f%d.go", repo, i), Line: 10*i + k, Confidence: 0.5 + float64(k)/10,
						Origin: graph.OriginASTResolved})
				}
				// Same-repository edge: never a candidate.
				edges = append(edges, &graph.Edge{From: id, To: fmt.Sprintf("%s/f%d.go::fn%d", repo, (i+1)%4, (i+1)%4),
					Kind: graph.EdgeCalls, FilePath: fmt.Sprintf("%s/f%d.go", repo, i), Line: 100 + i})
			}
		}
		// Contract records and their owners.
		for _, id := range []string{"env::ROOT", "env::CHAIN", "env::TAIL", "env::SHARED", "env::GEN2"} {
			nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindContract, FilePath: "records/" + id + ".env", RepoPrefix: "a"})
		}
		for _, kind := range []graph.EdgeKind{graph.EdgeProvides, graph.EdgeConsumes, graph.EdgeHandlesRoute} {
			edges = append(edges,
				&graph.Edge{From: "env::ROOT", To: "env::CHAIN", Kind: kind, FilePath: "records/root.env", Line: 1},
				&graph.Edge{From: "a/f0.go::fn0", To: "env::SHARED", Kind: kind, FilePath: "a/f0.go", Line: 2})
		}
		edges = append(edges,
			&graph.Edge{From: "env::CHAIN", To: "env::TAIL", Kind: graph.EdgeProvides, FilePath: "records/chain.env", Line: 3},
			&graph.Edge{From: "env::ROOT", To: "env::SHARED", Kind: graph.EdgeConsumes, FilePath: "records/root.env", Line: 4},
			&graph.Edge{From: "env::ROOT", To: "env::TAIL", Kind: graph.EdgeReferences, FilePath: "records/root.env", Line: 5})
		if generation == 2 {
			edges = append(edges,
				&graph.Edge{From: "b/f1.go::fn1", To: "a/f2.go::fn2", Kind: graph.EdgeMotivates, FilePath: "b/f1.go", Line: 999},
				&graph.Edge{From: "env::ROOT", To: "env::GEN2", Kind: graph.EdgeHandlesRoute, FilePath: "records/root.env", Line: 6})
		}
		if err := s.AtGeneration(generation).AddBatchChecked(nodes, edges); err != nil {
			t.Fatalf("write generation %d: %v", generation, err)
		}
	}
	return s
}

func equivalenceRows(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%v", values))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func TestCrossRepoRepoFrontierMatchesLegacyQuery(t *testing.T) {
	s := newFrontierEquivalenceStore(t)
	for _, generation := range []int64{1, 2, 3} {
		g := s.AtGeneration(generation)
		for _, repos := range [][]string{{"a"}, {"b"}, {"c"}, {"a", "c"}, {"a", "b", "c"}, {"missing"}} {
			t.Run(fmt.Sprintf("gen%d/%v", generation, repos), func(t *testing.T) {
				kinds := graph.BaseKindsForCrossRepo()
				query, args, ok := g.crossRepoCandidatesQuery(kinds, repos, nil, nil)
				if !ok {
					t.Fatal("no repository frontier query")
				}
				legacy, legacyArgs := legacyCrossRepoRepoQuery(generation, kinds, repos)
				got := equivalenceRows(t, s.db, query, args...)
				want := equivalenceRows(t, s.db, legacy, legacyArgs...)
				if repos[0] != "missing" && len(want) == 0 {
					t.Fatal("a vacuous fixture cannot verify equivalence")
				}
				if !slices.Equal(got, want) {
					t.Fatalf("rows differ from the previous query\ngot  %d %v\nwant %d %v", len(got), got, len(want), want)
				}
				if rows := g.CrossRepoCandidatesForRepos(kinds, repos); len(rows) != len(want) {
					t.Fatalf("CrossRepoCandidatesForRepos returned %d rows, want %d", len(rows), len(want))
				}
			})
		}
	}
}

func TestContractFileEvictionClosureMatchesLegacyQuery(t *testing.T) {
	s := newFrontierEquivalenceStore(t)
	for _, generation := range []int64{1, 2, 3} {
		for _, doomed := range [][]string{
			{"env::ROOT"},
			{"env::ROOT", "env::CHAIN", "a/f0.go::fn0"},
			{"env::ROOT", "env::ROOT", "env::TAIL"},
			{"env::TAIL", "missing"},
		} {
			t.Run(fmt.Sprintf("gen%d/%v", generation, doomed), func(t *testing.T) {
				doomedJSON, _ := projectionJSON(doomed)
				args := []any{doomedJSON, generation,
					string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute)}
				// The closure keeps duplicates for the caller's discovered set
				// to drop; compare the distinct targets.
				got := slices.Compact(equivalenceRows(t, s.db, contractFileEvictionClosureSQL, args...))
				want := equivalenceRows(t, s.db, legacyContractFileEvictionClosureSQL, args...)
				if doomed[0] == "env::ROOT" && len(want) == 0 {
					t.Fatal("a vacuous fixture cannot verify equivalence")
				}
				if !slices.Equal(got, want) {
					t.Fatalf("targets differ from the previous query\ngot  %v\nwant %v", got, want)
				}
			})
		}
	}
}
