package store_sqlite

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestResolverScopedProjectionMergesAcrossPageBoundaries(t *testing.T) {
	store := openResolverProjectionTestStore(t)
	rowCount := resolverProjectionPageSize*2 + 2
	nodes := make([]*graph.Node, 0, rowCount)
	want := make([]string, 0, rowCount)
	for i := 0; i < rowCount; i++ {
		id := fmt.Sprintf("id-%04d", i)
		prefix := "a"
		if i%2 != 0 {
			prefix = "b"
		}
		nodes = append(nodes, &graph.Node{
			ID: id, Kind: graph.KindFile, FilePath: id, RepoPrefix: prefix,
		})
		want = append(want, id)
	}
	store.AddBatch(nodes, nil)

	var got []string
	for row := range store.FileNodeIdentitiesSeq([]string{"b", "a", "b"}) {
		got = append(got, row.ID)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scoped page IDs = %v, want %v", got, want)
	}
}

func TestResolverScopedProjectionQueriesUseRepoKindIndex(t *testing.T) {
	store := openResolverProjectionTestStore(t)
	tests := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name:  "high water",
			query: resolverScopedProjectionHighWaterQuery,
			args:  []any{"repo", graph.KindFile, int64(0)},
		},
		{
			name:  "first page",
			query: resolverScopedProjectionPageQuery("id, file_path, repo_prefix, workspace_id", false),
			args:  []any{"repo", graph.KindFile, "repo::z", int64(0), resolverProjectionPageSize},
		},
		{
			name:  "next page",
			query: resolverScopedProjectionPageQuery("id, file_path, repo_prefix, workspace_id", true),
			args:  []any{"repo", graph.KindFile, "repo::a", "repo::z", int64(0), resolverProjectionPageSize},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := store.db.Query(`EXPLAIN QUERY PLAN `+tt.query, tt.args...)
			if err != nil {
				t.Fatalf("explain query: %v", err)
			}
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					_ = rows.Close()
					t.Fatalf("scan query plan: %v", err)
				}
				details = append(details, detail)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				t.Fatalf("query plan rows: %v", err)
			}
			if err := rows.Close(); err != nil {
				t.Fatalf("close query plan: %v", err)
			}
			plan := strings.Join(details, "\n")
			if !strings.Contains(plan, "nodes_by_repo_kind") {
				t.Fatalf("query plan does not use nodes_by_repo_kind:\n%s", plan)
			}
			if strings.Contains(plan, "USE TEMP B-TREE") || strings.Contains(plan, "SCAN nodes") {
				t.Fatalf("query plan is not an indexed keyset seek:\n%s", plan)
			}
		})
	}
}

func TestFileNodeIdentitiesInFolders(t *testing.T) {
	store := openResolverProjectionTestStore(t)
	var nodes []*graph.Node
	for _, file := range []string{
		"lib/root.go", "lib/names/a.go", "lib/names/b.go", "lib/names/deep/c.go",
		"lib/names-old/d.go", "lib/names0.go", "other/names/e.go",
	} {
		repo, _, _ := strings.Cut(file, "/")
		nodes = append(nodes,
			&graph.Node{ID: file, Kind: graph.KindFile, FilePath: file, RepoPrefix: repo},
			&graph.Node{ID: file + "::F", Kind: graph.KindFunction, Name: "F", FilePath: file, RepoPrefix: repo})
	}
	store.AddBatch(nodes, nil)

	for _, tt := range []struct {
		folders, want []string
	}{
		{[]string{"lib/names"}, []string{"lib/names/a.go", "lib/names/b.go"}},
		{[]string{"lib"}, []string{"lib/names0.go", "lib/root.go"}},
		{[]string{"lib/names/deep", "other/names"}, []string{"lib/names/deep/c.go", "other/names/e.go"}},
		{[]string{"lib/none", "gone/names"}, nil},
	} {
		var got []string
		for file := range store.FileNodeIdentitiesInFolders(tt.folders) {
			got = append(got, file.ID)
		}
		slices.Sort(got)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("files in %v = %v, want %v", tt.folders, got, tt.want)
		}
	}

	rows, err := store.db.Query(`EXPLAIN QUERY PLAN `+folderFilesSQL, "lib", 0, "lib/names", 10)
	if err != nil {
		t.Fatalf("explain query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		if !strings.Contains(detail, "COVERING INDEX nodes_repo_files (repo_prefix=?") {
			t.Errorf("plan = %s, want the covering file index of one repository", detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read query plan: %v", err)
	}
}
