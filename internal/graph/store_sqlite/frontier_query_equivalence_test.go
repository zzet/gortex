package store_sqlite

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// The queries below are the previous forms of two frontier reads whose plans
// are now pinned. They return the same rows; only the access path differs.

const legacyContractFileEvictionClosureSQL = `SELECT DISTINCT to_id FROM edges_text
WHERE from_id IN (SELECT CAST(value AS TEXT) FROM json_each(?))
  AND view_gen = ? AND kind IN (?, ?, ?)`

func legacyCrossRepoRepoQuery(viewGen int64, baseKinds []graph.EdgeKind, repos []string) (string, []any) {
	kinds := anaDedupeEdgeKinds(baseKinds)
	scopeJSON, _ := projectionJSON(repos)
	q := `WITH candidate_edges(id) AS (
  SELECT e.id
  FROM nodes n
  JOIN edges_text e ON e.from_id = n.id AND e.view_gen = n.view_gen
  WHERE n.repo_prefix IN (SELECT CAST(value AS TEXT) FROM json_each(?))
    AND e.kind IN (` + inPlaceholders(len(kinds)) + `)
  UNION
  SELECT e.id
  FROM nodes n
  JOIN edges_text e ON e.to_id = n.id AND e.view_gen = n.view_gen
  WHERE n.repo_prefix IN (SELECT CAST(value AS TEXT) FROM json_each(?))
    AND e.kind IN (` + inPlaceholders(len(kinds)) + `)
)
SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line,
       e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo,
       nf.repo_prefix, nt.repo_prefix
FROM candidate_edges ce JOIN edges_text e ON e.id = ce.id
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
				// The rest-driven form serves one repository that outnumbers
				// the others; whichever side is larger, it returns the same rows.
				if len(repos) == 1 {
					rest, restArgs, ok := g.crossRepoRestCandidatesQuery(kinds, repos[0])
					if !ok {
						t.Fatal("no rest-driven query")
					}
					if got := equivalenceRows(t, s.db, rest, restArgs...); !slices.Equal(got, want) {
						t.Fatalf("rest-driven rows differ from the previous query\ngot  %d %v\nwant %d %v", len(got), got, len(want), want)
					}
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

// candidateArmIDs runs only the frontier CTE of a candidate query and returns
// the edge ids its arms produce, before the projection filters them.
func candidateArmIDs(t *testing.T, db *sql.DB, query string, args []any) []int64 {
	t.Helper()
	cut := strings.Index(query, "\nSELECT (SELECT text FROM symbol_ids WHERE key = e.from_key)")
	if cut < 0 || !strings.HasPrefix(query, "WITH ") {
		t.Fatalf("unexpected candidate query shape:\n%s", query)
	}
	// The projection binds the generation last.
	rows, err := db.Query(query[:cut]+"\nSELECT id FROM candidate_edges", args[:len(args)-1]...)
	if err != nil {
		t.Fatalf("arms query: %v", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// The rest-driven arms return only edges of this generation between the
// repository and another non-empty repository: the repository's internal
// edges are never read, so none reach the UNION or the projection, and every
// id they keep survives the projection.
func TestCrossRepoRestArmsReturnOnlyCrossRepoEdges(t *testing.T) {
	s := newFrontierEquivalenceStore(t)
	kinds := graph.BaseKindsForCrossRepo()
	for _, generation := range []int64{1, 2, 3} {
		g := s.AtGeneration(generation)
		for _, repo := range []string{"a", "b", "c"} {
			t.Run(fmt.Sprintf("gen%d/%s", generation, repo), func(t *testing.T) {
				query, args, ok := g.crossRepoRestCandidatesQuery(kinds, repo)
				if !ok {
					t.Fatal("no rest-driven query")
				}
				ids := candidateArmIDs(t, s.db, query, args)
				if len(ids) == 0 {
					t.Fatal("a vacuous fixture cannot verify the arms")
				}
				for _, id := range ids {
					var gen int64
					var from, to string
					if err := s.db.QueryRow(`SELECT e.view_gen, nf.repo_prefix, nt.repo_prefix FROM edges_text e
JOIN nodes nf ON nf.id = e.from_id AND nf.view_gen = e.view_gen
JOIN nodes nt ON nt.id = e.to_id AND nt.view_gen = e.view_gen
WHERE e.id = ?`, id).Scan(&gen, &from, &to); err != nil {
						t.Fatalf("edge %d: %v", id, err)
					}
					if gen != generation || from == "" || to == "" || from == to || (from != repo && to != repo) {
						t.Errorf("arm returned edge %d of generation %d between %q and %q", id, gen, from, to)
					}
				}
				if rows := equivalenceRows(t, s.db, query, args...); len(rows) != len(ids) {
					t.Errorf("the arms returned %d ids but the projection kept %d rows", len(ids), len(rows))
				}
			})
		}
	}
}

// A candidate joins two different non-empty repositories, so a generation
// holding fewer than two returns nothing without running the candidate query.
// The check is per generation: another generation's repositories do not count.
func TestCrossRepoCandidatesNeedTwoRepositoriesInTheGeneration(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "two_repositories.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	node := func(id, repo string) *graph.Node {
		return &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: id + ".go", RepoPrefix: repo}
	}
	call := func(from, to string) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: from + ".go", Line: 1}
	}
	write := func(generation int64, nodes []*graph.Node, edges []*graph.Edge) {
		t.Helper()
		if err := s.AtGeneration(generation).AddBatchChecked(nodes, edges); err != nil {
			t.Fatal(err)
		}
	}
	// Generation 1: one repository plus prefix-less nodes, many internal calls.
	write(1, []*graph.Node{node("a1", "a"), node("a2", "a"), node("x1", ""), node("x2", "")},
		[]*graph.Edge{call("a1", "a2"), call("a2", "a1"), call("a1", "x1"), call("x1", "x2")})
	// Generation 2: a second repository and one real cross-repository call.
	write(2, []*graph.Node{node("a1", "a"), node("a2", "a"), node("b1", "b")},
		[]*graph.Edge{call("a1", "a2"), call("b1", "a1")})
	// Generation 3: prefix-less nodes only. Generation 4 is empty.
	write(3, []*graph.Node{node("x1", ""), node("x2", "")}, []*graph.Edge{call("x1", "x2")})

	kinds := graph.BaseKindsForCrossRepo()
	for _, tc := range []struct {
		generation int64
		two        bool
		rows       int
	}{{1, false, 0}, {2, true, 1}, {3, false, 0}, {4, false, 0}} {
		g := s.AtGeneration(tc.generation)
		if tc.generation == 2 && (!g.repoOutnumbersTheRest("a") || g.repoOutnumbersTheRest("b")) {
			t.Error("generation 2: a (two nodes) must outnumber the rest and b (one node) must not")
		}
		if got := g.viewHasTwoRepoPrefixes(); got != tc.two {
			t.Errorf("generation %d: viewHasTwoRepoPrefixes = %v, want %v", tc.generation, got, tc.two)
		}
		for name, rows := range map[string][]graph.CrossRepoCandidateRow{
			"all": g.CrossRepoCandidates(kinds),
			// a outnumbers the rest in generation 2 (rest-driven), b does not.
			"repos=a": g.CrossRepoCandidatesForRepos(kinds, []string{"a"}),
			"repos=b": g.CrossRepoCandidatesForRepos(kinds, []string{"b"}),
			"files":   g.CrossRepoCandidatesForFiles(kinds, []string{"a1.go", "b1.go"}),
		} {
			if len(rows) != tc.rows {
				t.Errorf("generation %d %s: %d rows, want %d", tc.generation, name, len(rows), tc.rows)
			}
		}
	}
}
