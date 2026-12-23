package store_sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func openImportProjectionTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "imports.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestImportAdjacencyProjectionUsesCoveringFileIndexes(t *testing.T) {
	store := openImportProjectionTestStore(t)
	rows, err := store.db.Query("EXPLAIN QUERY PLAN "+importAdjacencyProjectionSQL,
		`["pkg/caller.go"]`, string(graph.EdgeImports), baseViewGeneration,
		string(graph.EdgeImports), baseViewGeneration,
		string(graph.EdgeImports), baseViewGeneration)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := plan.String()
	for _, required := range []string{
		"edges_by_file", "nodes_by_file", "edges_by_from",
	} {
		if !strings.Contains(got, required) {
			t.Fatalf("query plan missing %s:\n%s", required, got)
		}
	}
	if strings.Contains(got, "SCAN e") || strings.Contains(got, "SCAN source") {
		t.Fatalf("query plan contains an unbounded table scan:\n%s", got)
	}
}

// The hot branch must be driven by the requested paths: json_each first, each
// path an edges_by_file probe, each import row's source node a point lookup
// keyed on id. A fresh store carries no sqlite_stat1 rows — the state the
// resolver meets right after a cold direct-to-disk load — and there the
// unpinned join read `source.view_gen = ?` as selective and drove the branch
// from nodes_by_generation(view_gen=?): every node of the generation per call
// (#1746). That is a SEARCH, so the "no SCAN" check above never caught it.
func TestImportAdjacencyProjectionHotBranchDrivenByRequestedFiles(t *testing.T) {
	store := openImportProjectionTestStore(t)
	plan := explainQueryPlanArgs(t, store, importAdjacencyProjectionSQL,
		`["pkg/caller.go"]`, string(graph.EdgeImports), baseViewGeneration,
		string(graph.EdgeImports), baseViewGeneration,
		string(graph.EdgeImports), baseViewGeneration)
	joined := strings.Join(plan, "\n")

	// The hot branch is the compound's left-most arm: every plan row before
	// the UNION ALL marker.
	var hot []string
	for _, line := range plan {
		if strings.Contains(line, "UNION ALL") {
			break
		}
		if strings.Contains(line, "COMPOUND") || strings.Contains(line, "LEFT-MOST") {
			continue
		}
		hot = append(hot, line)
	}
	step := func(match func(string) bool) int {
		for i, line := range hot {
			if match(line) {
				return i
			}
		}
		return -1
	}
	requested := step(func(l string) bool {
		return strings.Contains(l, "json_each") || l == "SCAN r" || strings.HasPrefix(l, "SCAN r ")
	})
	edgeProbe := step(func(l string) bool { return strings.HasPrefix(l, "SEARCH e ") })
	sourceLookup := step(func(l string) bool {
		return strings.HasPrefix(l, "SEARCH source ") || strings.HasPrefix(l, "SCAN source")
	})
	if requested < 0 || edgeProbe < 0 || sourceLookup < 0 {
		t.Fatalf("hot branch is missing a step (requested=%d edges=%d source=%d):\n%s", requested, edgeProbe, sourceLookup, joined)
	}
	if requested >= edgeProbe || edgeProbe >= sourceLookup {
		t.Fatalf("hot branch join order is not requested -> edges -> source:\n%s", joined)
	}
	if edge := hot[edgeProbe]; !strings.Contains(edge, "edges_by_file") || !strings.Contains(edge, "file_path=?") {
		t.Fatalf("edges are not probed through edges_by_file on file_path:\n%s", joined)
	}
	// Any index that seeks on id is a point lookup (the primary key, or a
	// covering nodes_by_file / nodes_by_generation probe that carries id);
	// what must never appear is a seek on the generation prefix alone.
	if source := hot[sourceLookup]; !strings.Contains(source, "id=?") {
		t.Fatalf("source node is not a point lookup on id (a generation-wide range):\n%s", joined)
	}
}

// The sentinels must probe the requested file's own node. Ranging over the
// generation prefix of edges_by_from reads every edge of the generation once
// per requested file, and probing each node of the file reads the index entries
// of all the file's edges.
func TestImportAdjacencyProjectionSentinelProbesOnlyTheFileNode(t *testing.T) {
	store := openImportProjectionTestStore(t)
	plan := explainQueryPlanArgs(t, store, importAdjacencyProjectionSQL,
		`["pkg/caller.go"]`, string(graph.EdgeImports), baseViewGeneration,
		string(graph.EdgeImports), baseViewGeneration,
		string(graph.EdgeImports), baseViewGeneration)
	probes := 0
	for _, line := range plan {
		if strings.Contains(line, "edges_by_from") {
			probes++
			if !strings.Contains(line, "from_id=? AND kind=?") {
				t.Fatalf("edges_by_from is not probed for one source and kind:\n%s", strings.Join(plan, "\n"))
			}
		}
		if strings.Contains(line, " source ") && !strings.Contains(line, "id=?") {
			t.Fatalf("the projection lists the nodes of a file:\n%s", strings.Join(plan, "\n"))
		}
	}
	if probes != 1 {
		t.Fatalf("edges_by_from probed in %d places, want 1:\n%s", probes, strings.Join(plan, "\n"))
	}
}

func TestImportAdjacencyProjectionSkipsUnrelatedOutgoingRows(t *testing.T) {
	store := openImportProjectionTestStore(t)
	const callerPath = "pkg/caller.go"
	const callerID = "pkg/caller.go::Caller"
	const targetPath = "dep/target.go"
	nodes := []*graph.Node{
		{ID: callerID, Kind: graph.KindFunction, Name: "Caller", FilePath: callerPath},
		{ID: targetPath, Kind: graph.KindFile, Name: "target.go", FilePath: targetPath},
	}
	edges := []*graph.Edge{{From: callerID, To: targetPath, Kind: graph.EdgeImports, FilePath: callerPath}}
	for i := 0; i < 4096; i++ {
		edges = append(edges, &graph.Edge{
			From: callerID, To: fmt.Sprintf("unresolved::Call%04d", i),
			Kind: graph.EdgeCalls, FilePath: callerPath, Line: i + 1,
			Meta: map[string]any{"payload": strings.Repeat("x", 128)},
		})
	}
	store.AddBatch(nodes, edges)

	got, complete := store.ProjectImportAdjacency([]string{callerPath, callerPath})
	if !complete {
		t.Fatal("valid projection reported incomplete")
	}
	if targets := got[callerPath]; len(targets) != 1 || targets[0] != targetPath {
		t.Fatalf("projected targets = %v, want [%s]", targets, targetPath)
	}
}

func TestImportAdjacencyProjectionAcceptsMixedSeparatorPaths(t *testing.T) {
	// Windows stores index paths with the repo prefix joined by '/' and the
	// rest OS-native ("repo/dir\file.cs"). filepath.Clean normalizes the
	// separators, so a separator-only difference is not a canonicality
	// violation — treating it as one silently disabled the projection (and
	// every consumer above it) on Windows.
	store := openImportProjectionTestStore(t)
	const callerPath = `pkg/sub\caller.go`
	const callerID = callerPath + "::Caller"
	const targetPath = "dep/target.go"
	store.AddBatch([]*graph.Node{
		{ID: callerID, Kind: graph.KindFunction, Name: "Caller", FilePath: callerPath},
		{ID: targetPath, Kind: graph.KindFile, Name: "target.go", FilePath: targetPath},
	}, []*graph.Edge{{
		From: callerID, To: targetPath, Kind: graph.EdgeImports, FilePath: callerPath,
	}})
	got, complete := store.ProjectImportAdjacency([]string{callerPath})
	if !complete {
		t.Fatal("mixed-separator canonical path reported incomplete")
	}
	if targets := got[callerPath]; len(targets) != 1 || targets[0] != targetPath {
		t.Fatalf("projected targets = %v, want [%s]", targets, targetPath)
	}
}

func TestImportAdjacencyProjectionRejectsMalformedProvenance(t *testing.T) {
	t.Run("noncanonical request", func(t *testing.T) {
		store := openImportProjectionTestStore(t)
		if got, complete := store.ProjectImportAdjacency([]string{"pkg/../pkg/caller.go"}); complete || got != nil {
			t.Fatalf("projection = %v, complete=%v; want nil/false", got, complete)
		}
	})

	const callerPath = "pkg/caller.go"
	file := &graph.Node{ID: callerPath, Kind: graph.KindFile, Name: "caller.go", FilePath: callerPath}
	symbol := &graph.Node{ID: callerPath + "::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: callerPath}
	for _, tc := range []struct {
		name     string
		source   *graph.Node
		edgePath string
	}{
		{name: "blank edge path", source: symbol, edgePath: ""},
		{name: "blank edge path of the file node", source: file, edgePath: ""},
		{name: "mismatched edge path", source: file, edgePath: "other/caller.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openImportProjectionTestStore(t)
			store.AddBatch([]*graph.Node{
				tc.source,
				{ID: "dep/target.go", Kind: graph.KindFile, Name: "target.go", FilePath: "dep/target.go"},
			}, []*graph.Edge{{
				From: tc.source.ID, To: "dep/target.go", Kind: graph.EdgeImports, FilePath: tc.edgePath,
			}})
			if got, complete := store.ProjectImportAdjacency([]string{callerPath}); complete || got != nil {
				t.Fatalf("projection = %v, complete=%v; want nil/false", got, complete)
			}
		})
	}
}
