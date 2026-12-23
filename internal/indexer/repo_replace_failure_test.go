//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
)

// edgeReadsFailingAt refuses the candidate read that asks for the edges of
// from, once.
type edgeReadsFailingAt struct {
	*store_sqlite.Store
	from   string
	onFail func()
}

func (s *edgeReadsFailingAt) GetEdgeCandidatesErr(ctx context.Context, endpoints []graph.EdgeEndpoint, sites []graph.EdgeSite) (graph.EdgeCandidateSet, error) {
	for _, site := range sites {
		if s.from != "" && site.From == s.from {
			s.from = ""
			s.onFail()
			return graph.EdgeCandidateSet{}, errors.New("disk I/O error")
		}
	}
	return s.Store.GetEdgeCandidatesErr(ctx, endpoints, sites)
}

// A replacement that fails leaves other repositories' links bound to the rows
// that are still there. A link whose target is already gone waits for the next
// rebuild: it must not move to a symbol of the same name elsewhere.
func TestFailedReplacementPutsIncomingLinksBack(t *testing.T) {
	const funcs = 600 // more than one batch of links is parked
	for _, mode := range []string{"before anything is removed", "halfway", "while links are parked"} {
		t.Run(mode, func(t *testing.T) {
			lib, app := t.TempDir(), t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(lib, "store"), 0o755))
			var many strings.Builder
			many.WriteString("package store\n\n")
			for i := range funcs {
				fmt.Fprintf(&many, "func F%d() {}\n", i)
			}
			writeFile(t, filepath.Join(lib, "go.mod"), "module example.com/lib\n\ngo 1.22\n")
			writeFile(t, filepath.Join(lib, "store/many.go"), many.String())
			writeFile(t, filepath.Join(lib, "store/store.go"), "package store\n\ntype Store struct{}\n\nfunc New() *Store { return &Store{} }\n")
			writeFile(t, filepath.Join(app, "go.mod"), "module example.com/app\n\ngo 1.22\n\nrequire example.com/lib v0.0.0\n")
			writeFile(t, filepath.Join(app, "use.go"), "package app\n\nimport \"example.com/lib/store\"\n\nfunc Run() *store.Store {\n\tstore.F1()\n\treturn store.New()\n}\n")
			entry := config.RepoEntry{Path: lib, Name: "lib", Workspace: "w"}
			cm := newTestConfigManager(t)
			cm.Global().ReplaceRepos([]config.RepoEntry{entry, {Path: app, Name: "app", Workspace: "w"}})

			path := filepath.Join(t.TempDir(), "store.sqlite")
			db, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			var store graph.Store = db
			newMulti := func() *MultiIndexer {
				mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
				t.Cleanup(func() { _ = mi.Close(context.Background()) })
				return mi
			}
			seed := newMulti()
			_, err = seed.IndexAll()
			require.NoError(t, err)
			prior := seed.GetIndexer("lib").FileMtimes()

			var nodes []*graph.Node
			var links []*graph.Edge
			for i := range funcs {
				from := &graph.Node{ID: fmt.Sprintf("app/J.java::J%d", i), Name: fmt.Sprintf("J%d", i), Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/J.java", Language: "java"}
				twin := &graph.Node{ID: fmt.Sprintf("other/T.java::F%d", i), Name: fmt.Sprintf("F%d", i), Kind: graph.KindFunction, RepoPrefix: "other", FilePath: "other/T.java", Language: "java"}
				nodes = append(nodes, from, twin)
				links = append(links, &graph.Edge{From: from.ID, To: fmt.Sprintf("lib/store/many.go::F%d", i), Kind: graph.EdgeCalls, FilePath: from.FilePath, Line: i + 1,
					CrossRepo: true, Origin: graph.OriginASTInferred, Confidence: 0.7, ConfidenceLabel: "INFERRED"})
			}
			db.AddBatch(nodes, links)
			resolver.DetectCrossRepoEdgesForFiles(db, []string{"app/J.java"})
			// The links that start in app, by source, kind, line and target.
			read := func() map[string]string {
				out := map[string]string{}
				for _, e := range db.AllEdges() {
					if strings.HasPrefix(e.From, "app/") {
						site := fmt.Sprintf("%s %s :%d", e.From, e.Kind, e.Line)
						out[site+" "+e.To] = fmt.Sprint(e.Origin, e.Tier, e.Confidence, e.ConfidenceLabel, e.CrossRepo, e.Meta)
					}
				}
				return out
			}
			callOf := func(link *graph.Edge) *graph.Edge {
				for _, e := range db.GetOutEdges(link.From) {
					if e.Kind == graph.EdgeCalls {
						return e
					}
				}
				t.Fatalf("the call of %s is gone", link.From)
				return nil
			}
			same := func(want, got map[string]string) {
				t.Helper()
				for link, attributes := range want {
					if have, ok := got[link]; !ok || have != attributes {
						t.Errorf("%s was %s, is %s (there: %t)", link, attributes, have, ok)
					}
				}
				for link := range got {
					if _, ok := want[link]; !ok {
						t.Errorf("new: %s", link)
					}
				}
			}
			before := read()
			require.Contains(t, before, "app/use.go::Run calls :7 lib/store/store.go::New")

			failing := &edgeReadsFailingAt{Store: db}
			if mode == "while links are parked" {
				store = failing
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			mi := newMulti()
			rebuild := func(ctx context.Context) error {
				_, err := mi.ReconcileRepoCtx(ctx, entry, prior)
				return err
			}
			repair := func() {}
			switch mode {
			case "before anything is removed":
				t.Setenv("GORTEX_WARMUP_FULL_RETRACK", "1")
				shadowEvictionBranchHook = func(bool) { cancel() }
				t.Cleanup(func() { shadowEvictionBranchHook = nil })
				require.ErrorIs(t, rebuild(ctx), context.Canceled)
				shadowEvictionBranchHook = nil
				same(before, read())
			case "halfway":
				t.Setenv("GORTEX_WARMUP_FULL_RETRACK", "1")
				defer store_sqlite.SetShadowEvictBatchRowsForTest(16)()
				raw, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
				require.NoError(t, err)
				defer raw.Close()
				_, err = raw.Exec(`CREATE TRIGGER stop_eviction BEFORE DELETE ON nodes WHEN old.id = 'lib/store/many.go::F300' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
				require.NoError(t, err)
				repair = func() {
					_, err := raw.Exec(`DROP TRIGGER stop_eviction`)
					require.NoError(t, err)
				}
				require.ErrorContains(t, rebuild(ctx), "disk I/O error")
				bound, parked := 0, 0
				for _, link := range links {
					call := callOf(link)
					if db.GetNode(link.To) != nil {
						bound++
						assert.Equal(t, link.To, call.To)
						continue
					}
					parked++
					target, _ := graph.ReplacedTarget(call)
					assert.Equal(t, link.To, target)
					assert.Equal(t, graph.UnresolvedMarker+link.To, call.To)
				}
				assert.NotZero(t, bound)
				assert.NotZero(t, parked)
				// A later pass over the open links leaves them waiting too.
				mi.runCrossRepoResolve(false)
				for _, link := range links {
					assert.NotContains(t, callOf(link).To, "other/", "bound by name to another repository")
				}
			case "while links are parked":
				require.NoError(t, rebuild(ctx))
				failed := false
				failing.from = "app/J.java::J99"
				failing.onFail = func() {
					failed = true
					assert.True(t, graph.IsUnresolvedTarget(callOf(links[0]).To), "an earlier batch was parked")
				}
				rebuild = func(context.Context) error {
					_, err := mi.IndexRepo("lib")
					return err
				}
				require.ErrorContains(t, rebuild(ctx), "disk I/O error")
				require.True(t, failed)
				same(before, read())
			}
			repair()
			require.NoError(t, rebuild(context.Background()))
			same(before, read())
		})
	}
}
