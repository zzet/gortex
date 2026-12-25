//go:build !windows

package store_sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// Run with -run '^$' -bench BenchmarkCrossRepoCandidateFrontiers -benchtime=3x.
// GORTEX_BENCH_CROSS_REPO_FILES sizes the large repository (default 5000
// files, 20 symbols each, 4 base-kind and 3 other edges per symbol, two
// generations). The "one_repo" store holds only that repository; the
// "two_repos" store adds a 50-node repository whose symbols call into it.
// Each case runs the previous query text and the store's public candidate
// method (the way the resolver calls it) on the same store, with the
// statistics the open-time repair writes.
func BenchmarkCrossRepoCandidateFrontiers(b *testing.B) {
	fileCount := 5000
	if value := os.Getenv("GORTEX_BENCH_CROSS_REPO_FILES"); value != "" {
		var err error
		fileCount, err = strconv.Atoi(value)
		if err != nil || fileCount < 100 {
			b.Fatal("GORTEX_BENCH_CROSS_REPO_FILES must be an integer >= 100")
		}
	}
	baseKinds := graph.BaseKindsForCrossRepo()
	// A 100-file frontier: about 2,000 nodes and 14,000 incident base-kind
	// edges, the size of one very large source file.
	var frontierFiles []string
	for f := range 100 {
		frontierFiles = append(frontierFiles, fmt.Sprintf("big/f%05d.go", f))
	}
	for _, layout := range []struct {
		name      string
		smallRepo bool
	}{{"one_repo", false}, {"two_repos", true}} {
		s := newCrossRepoBenchStore(b, fileCount, layout.smallRepo)
		g := s.AtGeneration(1)
		want := 0
		if layout.smallRepo {
			want = 50
		}
		countRows := func(q string, args []any) int {
			rows, err := s.db.Query(q, args...)
			if err != nil {
				b.Fatal(err)
			}
			n := 0
			for rows.Next() {
				n++
			}
			if err := rows.Err(); err != nil {
				b.Fatal(err)
			}
			_ = rows.Close()
			return n
		}
		smallWant := 0
		if layout.smallRepo {
			smallWant = 50
		}
		type form struct {
			name string
			run  func() int
		}
		repoForms := func(repo string) []form {
			return []form{
				{"previous", func() int { return countRows(previousCrossRepoRepoQuery(g.viewGen, baseKinds, []string{repo})) }},
				{"current", func() int { return len(g.CrossRepoCandidatesForRepos(baseKinds, []string{repo})) }},
			}
		}
		fileForms := func(files []string) []form {
			return []form{
				{"previous", func() int { return countRows(legacyCrossRepoFileQuery(g.viewGen, baseKinds, files, files)) }},
				{"current", func() int { return len(g.CrossRepoCandidatesForMutation(baseKinds, files, files)) }},
			}
		}
		cases := []struct {
			name  string
			forms []form
			want  int
		}{
			{"repo=big", repoForms("big"), want},
			{"repo=small", repoForms("small"), smallWant},
			{"files=100", fileForms(frontierFiles), want},
			{"file=small", fileForms([]string{"small/f.go"}), smallWant},
		}
		// Previous and current forms alternate on the same store, so drift
		// in host load lands on both.
		for _, c := range cases {
			for round := range 2 {
				for _, f := range c.forms {
					b.Run(fmt.Sprintf("%s/%s/%s/round%d", layout.name, c.name, f.name, round), func(b *testing.B) {
						// Process CPU per call next to wall time: other work
						// on a shared host stretches wall time far more.
						start := processCPU()
						for range b.N {
							if rows := f.run(); rows != c.want {
								b.Fatalf("rows = %d, want %d", rows, c.want)
							}
						}
						b.ReportMetric(float64(processCPU()-start)/float64(b.N)/1e6, "cpu-ms/op")
					})
				}
			}
		}
		_ = s.Close()
	}
}

func newCrossRepoBenchStore(b *testing.B, fileCount int, smallRepo bool) *Store {
	b.Helper()
	s, err := Open(filepath.Join(b.TempDir(), "cross_repo_candidates.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	const perFile = 20
	var nodes []*graph.Node
	var edges []*graph.Edge
	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeCalls, graph.EdgeImplements, graph.EdgeExtends,
		graph.EdgeReferences, graph.EdgeImports, graph.EdgeMemberOf}
	for f := range fileCount {
		file := fmt.Sprintf("big/f%05d.go", f)
		for n := range perFile {
			id := fmt.Sprintf("%s::s%02d", file, n)
			nodes = append(nodes, &graph.Node{ID: id, Name: fmt.Sprintf("s%02d", n), Kind: graph.KindFunction,
				FilePath: file, RepoPrefix: "big", Language: "go"})
			for k, kind := range kinds {
				edges = append(edges, &graph.Edge{From: id, To: fmt.Sprintf("big/f%05d.go::s%02d", (f+k+1)%fileCount, n),
					Kind: kind, FilePath: file, Line: n*10 + k})
			}
		}
	}
	if smallRepo {
		for n := range 50 {
			id := fmt.Sprintf("small/f.go::s%02d", n)
			nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "small/f.go", RepoPrefix: "small"})
			edges = append(edges, &graph.Edge{From: id, To: fmt.Sprintf("big/f%05d.go::s00", n),
				Kind: graph.EdgeCalls, FilePath: "small/f.go", Line: n})
		}
	}
	for _, generation := range []int64{0, 1} {
		if err := s.AtGeneration(generation).AddBatchChecked(nodes, edges); err != nil {
			b.Fatal(err)
		}
	}
	if repaired, reason := healPlannerStats(s.writerDB); !repaired {
		b.Fatalf("repair statistics: %s", reason)
	}
	if _, err := s.writerDB.Exec(`ANALYZE sqlite_schema`); err != nil {
		b.Fatal(err)
	}
	recycleStatsReadPool(s.db, s.writerDB)
	b.Logf("fixture %v: %d nodes, %d edges per generation, 2 generations", smallRepo, len(nodes), len(edges))
	return s
}

func processCPU() time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// legacyCrossRepoFileQuery is the changed-file candidate query without the
// repository-count check in front of it.
func legacyCrossRepoFileQuery(viewGen int64, baseKinds []graph.EdgeKind, edgeFiles, incidentFiles []string) (string, []any) {
	kinds := anaDedupeEdgeKinds(baseKinds)
	var arms []string
	var args []any
	addKinds := func() {
		for _, kind := range kinds {
			args = append(args, string(kind))
		}
	}
	if len(edgeFiles) > 0 {
		scope, _ := projectionJSON(edgeFiles)
		arms = append(arms, `SELECT e.id FROM edges e
  WHERE e.file_key IN (SELECT key FROM edge_paths WHERE text IN (SELECT CAST(value AS TEXT) FROM json_each(?))) AND e.kind IN (`+inPlaceholders(len(kinds))+`)`)
		args = append(args, scope)
		addKinds()
	}
	if len(incidentFiles) > 0 {
		scope, _ := projectionJSON(incidentFiles)
		for _, column := range []string{"from_key", "to_key"} {
			arms = append(arms, `SELECT e.id FROM nodes n
  CROSS JOIN edges e ON e.`+column+` = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
  WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND e.kind IN (`+inPlaceholders(len(kinds))+`)`)
			args = append(args, scope)
			addKinds()
		}
	}
	q := `WITH candidate_edges(id) AS (
` + strings.Join(arms, "\n  UNION\n  ") + `
)
` + fmt.Sprintf(crossRepoCandidatesProjection, `candidate_edges ce CROSS JOIN edges e ON e.id = ce.id`)
	return q, append(args, viewGen)
}

// previousCrossRepoRepoQuery is the repository-frontier query without the
// repository-count check and the rest-driven form.
func previousCrossRepoRepoQuery(viewGen int64, baseKinds []graph.EdgeKind, repos []string) (string, []any) {
	kinds := anaDedupeEdgeKinds(baseKinds)
	scopeJSON, _ := projectionJSON(repos)
	var args []any
	var arms []string
	for _, column := range []string{"from_key", "to_key"} {
		arms = append(arms, `SELECT e.id FROM nodes n
  CROSS JOIN edges e ON e.`+column+` = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
  WHERE n.repo_prefix IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND n.view_gen = ?
    AND e.kind IN (`+inPlaceholders(len(kinds))+`)`)
		args = append(args, scopeJSON, viewGen)
		for _, kind := range kinds {
			args = append(args, string(kind))
		}
	}
	q := `WITH candidate_edges(id) AS (
` + strings.Join(arms, "\n  UNION\n  ") + `
)
` + fmt.Sprintf(crossRepoCandidatesProjection, `candidate_edges ce CROSS JOIN edges e ON e.id = ce.id`)
	return q, append(args, viewGen)
}
