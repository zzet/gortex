package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// TestBindingCappedNameIDStepsStayOnNameIndex pins the plan of both ID steps
// of the capped exact-name read: for every scope shape, with and without path
// prefixes, the IDs are chosen on nodes_by_name alone and no table row is
// read for a same-named entry the step skips. Before the index carried
// workspace_id and project_id, a workspace- or project-scoped step read the
// row of every same-named entry. The test starts from a store at the prior
// schema, so it also proves the upgrade rebuilds the index and that the
// answers do not change.
func TestBindingCappedNameIDStepsStayOnNameIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v45.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var nodes []*graph.Node
	for _, owner := range []struct{ repo, ws, project string }{{"a", "w1", "p1"}, {"b", "w1", "p2"}, {"c", "w2", "p3"}} {
		add := func(id string, kind graph.NodeKind, file string) {
			nodes = append(nodes, &graph.Node{ID: file + "::" + id, Kind: kind, Name: "cfg", FilePath: file,
				RepoPrefix: owner.repo, WorkspaceID: owner.ws, ProjectID: owner.project})
		}
		for f := range 4 {
			file := fmt.Sprintf("%s/pkg/f%d.go", owner.repo, f)
			add("F#param:cfg", graph.KindParam, file)
			add("F#local:cfg@+1", graph.KindLocal, file)
		}
		add("cfg", graph.KindVariable, owner.repo+"/z.go")
	}
	nodes = append(nodes,
		// Stamped into w1 from repository c, and an unstamped node whose
		// repository names the workspace: both belong to w1.
		&graph.Node{ID: "c/x.go::G#param:cfg", Kind: graph.KindParam, Name: "cfg", FilePath: "c/x.go", RepoPrefix: "c", WorkspaceID: "w1", ProjectID: "p1"},
		&graph.Node{ID: "w1/y.go::H#local:cfg@+2", Kind: graph.KindLocal, Name: "cfg", FilePath: "w1/y.go", RepoPrefix: "w1"},
		// A global external is in every scope; an unowned source node is not.
		&graph.Node{ID: "ext::go:cfg::cfg", Kind: graph.KindVariable, Name: "cfg", FilePath: "external::go:cfg"},
		&graph.Node{ID: "loose.go::cfg", Kind: graph.KindVariable, Name: "cfg", FilePath: "loose.go"},
	)
	if err := s.AddBatchChecked(nodes, nil); err != nil {
		t.Fatal(err)
	}
	scopes := map[string]graph.NodeScope{
		"none":              {},
		"repos":             {RepoAllow: map[string]bool{"b": true, "c": true}},
		"workspace":         {WorkspaceID: "w1"},
		"workspace+project": {WorkspaceID: "w1", ProjectID: "p1"},
		"workspace+repos":   {WorkspaceID: "w1", RepoAllow: map[string]bool{"b": true, "c": true}},
		"repos+project":     {ProjectID: "p3", RepoAllow: map[string]bool{"c": true}},
	}
	type question struct {
		scope graph.NodeScope
		paths []string
		limit int
	}
	questions := map[string]question{}
	for name, scope := range scopes {
		for _, paths := range [][]string{nil, {"pkg/f1.go", "y.go", "x.go"}} {
			for _, limit := range []int{0, 3, 100} {
				questions[fmt.Sprintf("%s %v limit %d", name, paths, limit)] = question{scope, paths, limit}
			}
		}
	}
	type answer struct {
		IDs       []string
		Truncated bool
	}
	ask := func(reader graph.Reader, q question) answer {
		t.Helper()
		got, truncated, err := graph.FindNodesByNameBindingCappedContext(context.Background(), reader, "cfg", q.scope, graph.NameBindingFilter{PathPrefixes: q.paths}, q.limit)
		if err != nil {
			t.Fatal(err)
		}
		a := answer{Truncated: truncated}
		for _, n := range got {
			a.IDs = append(a.IDs, n.ID)
		}
		return a
	}
	answers := func(reader graph.Reader) map[string]answer {
		out := map[string]answer{}
		for key, q := range questions {
			out[key] = ask(reader, q)
		}
		return out
	}
	// Every answer must match the in-memory graph's scope semantics.
	mem := graph.New()
	for _, n := range nodes {
		mem.AddNode(n)
	}
	before := answers(s)
	if got := before["workspace [] limit 100"].IDs; !reflect.DeepEqual(got, []string{
		"a/z.go::cfg", "b/z.go::cfg", "ext::go:cfg::cfg",
		"a/pkg/f0.go::F#local:cfg@+1", "a/pkg/f0.go::F#param:cfg", "a/pkg/f1.go::F#local:cfg@+1", "a/pkg/f1.go::F#param:cfg",
		"a/pkg/f2.go::F#local:cfg@+1", "a/pkg/f2.go::F#param:cfg", "a/pkg/f3.go::F#local:cfg@+1", "a/pkg/f3.go::F#param:cfg",
		"b/pkg/f0.go::F#local:cfg@+1", "b/pkg/f0.go::F#param:cfg", "b/pkg/f1.go::F#local:cfg@+1", "b/pkg/f1.go::F#param:cfg",
		"b/pkg/f2.go::F#local:cfg@+1", "b/pkg/f2.go::F#param:cfg", "b/pkg/f3.go::F#local:cfg@+1", "b/pkg/f3.go::F#param:cfg",
		"c/x.go::G#param:cfg", "w1/y.go::H#local:cfg@+2",
	}) {
		t.Errorf("workspace w1: got %v", got)
	}
	for key, want := range answers(mem) {
		if got := before[key]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: sqlite %v, memory %v", key, got, want)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Put the store back at the v45 name index and reopen it.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP INDEX nodes_by_name", "CREATE INDEX nodes_by_name ON nodes(name, view_gen, id, repo_prefix, kind, file_path)", "PRAGMA user_version=45"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
		t.Fatalf("user_version=%d err=%v, want %d", version, err, currentSchemaVersion)
	}
	requireGenerationLookupIndexShapes(t, s.db)
	if after := answers(s); !reflect.DeepEqual(after, before) {
		t.Fatalf("answers changed across the upgrade:\nbefore %v\nafter  %v", before, after)
	}

	for name, scope := range scopes {
		for _, paths := range [][]string{nil, {"pkg"}} {
			queries := s.bindingCappedNameQueries("cfg", scope, paths)
			for step, q := range map[string]outlineQuery{"declarations": queries.decls, "bindings": queries.bindingPage("", 4)} {
				plan := queryPlan(t, s, q.sql, q.args...)
				if !strings.Contains(plan, "SEARCH path_node USING COVERING INDEX nodes_by_name") {
					t.Errorf("%s %v %s: ID step reads table rows:\n%s", name, paths, step, plan)
				}
			}
		}
	}
}

// cappedNameBenchStore is a multi-workspace store with a large binding
// fan-out on one name: eight repositories in four workspaces of two, each
// with benchBindingsPerRepo bindings named err, a few declarations of that
// name, and unrelated nodes around them. Repository rN sorts before rN+1, so
// the last workspace's bindings have the highest IDs: a scoped capped read
// for it walks every other workspace's bindings first.
var cappedNameBenchStore = sync.OnceValues(func() (*Store, error) {
	// Shared by every -count round, so it outlives a single b.TempDir.
	dir, err := os.MkdirTemp("", "gortex-capped-name-bench-")
	if err != nil {
		return nil, err
	}
	s, err := Open(filepath.Join(dir, "bench.sqlite"))
	if err != nil {
		return nil, err
	}
	for r := range benchRepos {
		repo := fmt.Sprintf("r%d", r)
		ws := fmt.Sprintf("ws%d", r/2)
		var nodes []*graph.Node
		add := func(n *graph.Node) {
			n.RepoPrefix, n.WorkspaceID, n.ProjectID, n.Language = repo, ws, repo, "go"
			nodes = append(nodes, n)
		}
		for f := range benchBindingsPerRepo / 2 {
			file := fmt.Sprintf("%s/pkg%03d/f%04d.go", repo, f%100, f)
			fn := fmt.Sprintf("Fn%d", f)
			add(&graph.Node{ID: file + "::" + fn, Kind: graph.KindFunction, Name: fn, FilePath: file, StartLine: 10, EndLine: 40})
			add(&graph.Node{ID: file + "::" + fn + "#param:err", Kind: graph.KindParam, Name: "err", FilePath: file, StartLine: 10, EndLine: 10})
			add(&graph.Node{ID: file + "::" + fn + "#local:err@+3", Kind: graph.KindLocal, Name: "err", FilePath: file, StartLine: 13, EndLine: 13})
			add(&graph.Node{ID: file + "::" + fn + "#local:ctx@+1", Kind: graph.KindLocal, Name: "ctx", FilePath: file, StartLine: 11, EndLine: 11})
		}
		for d := range 4 {
			file := fmt.Sprintf("%s/errs/e%d.go", repo, d)
			add(&graph.Node{ID: file + "::err", Kind: graph.KindVariable, Name: "err", FilePath: file, StartLine: 3, EndLine: 3})
		}
		if err := s.AddBatchChecked(nodes, nil); err != nil {
			return nil, err
		}
	}
	return s, nil
})

const (
	benchRepos           = 8
	benchBindingsPerRepo = 6000
)

func benchCappedStore(b *testing.B) *Store {
	b.Helper()
	s, err := cappedNameBenchStore()
	if err != nil {
		b.Fatal(err)
	}
	return s
}

var cappedNameBenchScopes = []struct {
	name  string
	scope graph.NodeScope
}{
	{"unscoped", graph.NodeScope{}},
	{"repos_last", graph.NodeScope{RepoAllow: map[string]bool{"r6": true, "r7": true}}},
	{"workspace_first", graph.NodeScope{WorkspaceID: "ws0"}},
	{"workspace_last", graph.NodeScope{WorkspaceID: "ws3"}},
	{"project_last", graph.NodeScope{WorkspaceID: "ws3", ProjectID: "r7"}},
	{"workspace_absent", graph.NodeScope{WorkspaceID: "ws9"}},
}

// BenchmarkFindNodesByNameBindingCappedScoped measures the capped exact-name
// read of a name with 48,000 bindings at the limit ranked search uses.
func BenchmarkFindNodesByNameBindingCappedScoped(b *testing.B) {
	s := benchCappedStore(b)
	ctx := context.Background()
	for _, tc := range cappedNameBenchScopes {
		for _, paths := range []struct {
			name     string
			prefixes []string
		}{{"all", nil}, {"path", []string{"pkg099"}}} {
			b.Run(tc.name+"/"+paths.name, func(b *testing.B) {
				filter := graph.NameBindingFilter{PathPrefixes: paths.prefixes}
				read := func() {
					nodes, _, err := s.FindNodesByNameBindingCapped(ctx, "err", tc.scope, filter, 60)
					if err != nil {
						b.Fatal(err)
					}
					if len(nodes) == 0 && tc.name != "workspace_absent" {
						b.Fatal("no nodes")
					}
				}
				read()
				cpu := processCPUTime()
				for b.Loop() {
					read()
				}
				if cpu > 0 {
					b.ReportMetric(float64(processCPUTime()-cpu)/float64(b.N), "cpu-ns/op")
				}
			})
		}
	}
}
