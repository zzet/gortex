//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// A Go method takes over the calls that went to the same method of an embedded
// type, at any depth, and gives them back when it is removed again.
func TestGoMethodTakesOverCallsToTheEmbeddedOne(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	tree := map[string]string{
		"go.mod":  "module example.com/p\n\ngo 1.22\n",
		"base.go": "package p\n\ntype Base struct{}\n\nfunc (Base) Start() {}\n",
		"own.go":  "package p\n\ntype Embeds struct{ Base }\n\ntype Deep struct{ Embeds }\n",
		"run.go": `package p

func runBase(b *Base) { b.Start() }

func runEmbeds(e *Embeds) { e.Start() }

func runDeep(d *Deep) { d.Start() }

func runInner(e *Embeds) { e.Base.Start() }
`,
	}
	const base, embeds, deep = "base.go::Base.Start", "own.go::Embeds.Start", "own.go::Deep.Start"
	steps := []struct {
		name, methods      string
		runEmbeds, runDeep string
	}{
		{"method added", "\nfunc (*Embeds) Start() {}\n", embeds, embeds},
		{"then one on the type around it", "\nfunc (*Embeds) Start() {}\n\nfunc (*Deep) Start() {}\n", embeds, deep},
		{"first one removed", "\nfunc (*Deep) Start() {}\n", base, deep},
		{"both removed", "", base, base},
	}

	// Each checkout writes own.go its own way and returns the graph after it.
	mainCheckout := func(save func(*testing.T, *MultiIndexer, string)) func(*testing.T) func(string) graph.Reader {
		return func(t *testing.T) func(string) graph.Reader {
			root := t.TempDir()
			builderWriteTree(t, root, tree)
			cm := newTestConfigManager(t)
			cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: builderRepoPrefix}})
			store := openTestSqlite(t)
			mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
			mi.SetSemanticManager(goTypesManager(t))
			_, err := mi.IndexAll()
			require.NoError(t, err)
			mi.ResetBatch()
			path, saved := filepath.Join(root, "own.go"), time.Now()
			return func(source string) graph.Reader {
				require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
				saved = saved.Add(2 * time.Second)
				require.NoError(t, os.Chtimes(path, saved, saved))
				save(t, mi, path)
				return store
			}
		}
	}
	worktree := func(commit bool) func(*testing.T) func(string) graph.Reader {
		return func(t *testing.T) func(string) graph.Reader {
			f, c, _ := semanticGoChainFixture(t, tree, true)
			coordinatorReconcile(t, c)
			return func(source string) graph.Reader {
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "own.go"), []byte(source), 0o600))
				if commit {
					builderGit(t, f.worktree, "add", "own.go")
					builderGit(t, f.worktree, "commit", "-m", "own")
				}
				coordinatorReconcile(t, c)
				view := chainMaterialize(t, f)
				t.Cleanup(view.Close)
				return view.Reader
			}
		}
	}
	for _, checkout := range []struct {
		name string
		open func(*testing.T) func(string) graph.Reader
	}{
		{"saved", mainCheckout(func(t *testing.T, mi *MultiIndexer, path string) {
			_, err := mi.IncrementalReindexRepo(builderRepoPrefix, []string{path})
			require.NoError(t, err)
		})},
		{"saved alone", mainCheckout(func(t *testing.T, mi *MultiIndexer, path string) {
			require.NoError(t, mi.GetIndexer(builderRepoPrefix).IndexFile(path))
		})},
		{"saved in a worktree", worktree(false)},
		{"committed in a worktree", worktree(true)},
	} {
		t.Run(checkout.name, func(t *testing.T) {
			write := checkout.open(t)
			for _, step := range steps {
				reader := write(tree["own.go"] + step.methods)
				for caller, target := range map[string]string{
					"runBase": base, "runInner": base, "runEmbeds": step.runEmbeds, "runDeep": step.runDeep,
				} {
					require.Equal(t, []string{target}, boundCalls(reader, "run.go::"+caller), "%s: %s", step.name, caller)
				}
			}
		})
	}
}

// Only the files that use the type are read again. Neither the other calls of
// a common name nor a type of the same name in another package count. The module
// is not at the root of the repository.
func TestAddedGoMethodReadsOnlyTheFilesOfItsType(t *testing.T) {
	tree := map[string]string{
		"svc/go.mod":       "module example.com/p\n\ngo 1.22\n",
		"svc/base.go":      "package p\n\ntype Base struct{}\n\nfunc (Base) Close() error { return nil }\n",
		"svc/conn.go":      "package p\n\ntype Conn struct{ Base }\n",
		"svc/file.go":      "package p\n\ntype File struct{ Base }\n",
		"svc/server.go":    "package p\n\nimport \"net/http\"\n\ntype Server struct{ *http.Server }\n",
		"svc/useconn.go":   "package p\n\nfunc useConn(c *Conn) { c.Close() }\n",
		"svc/usebase.go":   "package p\n\nfunc useBase(b Base) { b.Close() }\n",
		"svc/usefile.go":   "package p\n\nfunc useFile(f *File) { f.Close() }\n",
		"svc/useserver.go": "package p\n\nfunc useServer(s *Server) { s.Close() }\n",
		"svc/serve.go":     "package p\n\nimport \"net/http\"\n\nfunc (s *Server) serve(h *http.Server) { s.Close() }\n",
		"svc/usehttp.go":   "package p\n\nimport \"net/http\"\n\nfunc useHTTP(s *http.Server) { s.Close() }\n",
		"svc/q/conn.go":    "package q\n\nimport \"example.com/p\"\n\ntype Conn struct{ p.Base }\n",
		"svc/q/use.go":     "package q\n\nfunc use(c *Conn) { c.Close() }\n",
		"svc/r/use.go":     "package r\n\nimport \"example.com/p\"\n\nfunc use(c *p.Conn) { c.Close() }\n",
	}
	compared := editDeltaCompareDependentsWithTheWalk(t)
	f, c, _ := semanticGoChainFixture(t, tree, true)
	coordinatorReconcile(t, c)
	reader := func() graph.Reader {
		view := chainMaterialize(t, f)
		t.Cleanup(view.Close)
		return view.Reader
	}
	callers := []string{
		"svc/useconn.go::useConn", "svc/usebase.go::useBase", "svc/usefile.go::useFile", "svc/useserver.go::useServer", "svc/serve.go::Server.serve",
		"svc/usehttp.go::useHTTP", "svc/q/use.go::use", "svc/r/use.go::use",
	}
	want := make(map[string][]string)
	for _, caller := range callers {
		want[caller] = boundCalls(reader(), caller)
		require.NotEmpty(t, want[caller], "fixture: %s", caller)
	}
	for _, step := range []struct {
		file, method, target string
		moved, dependents    []string
	}{
		{"svc/conn.go", "\nfunc (*Conn) Close() error { return nil }\n", "svc/conn.go::Conn.Close",
			[]string{"svc/useconn.go::useConn", "svc/r/use.go::use"}, []string{"svc/r/use.go", "svc/useconn.go"}},
		{"svc/server.go", "\nfunc (*Server) Close() error { return nil }\n", "svc/server.go::Server.Close",
			[]string{"svc/useserver.go::useServer", "svc/serve.go::Server.serve"}, []string{"svc/serve.go", "svc/useserver.go"}},
	} {
		require.NoError(t, os.WriteFile(filepath.Join(f.worktree, step.file), []byte(tree[step.file]+step.method), 0o600))
		require.True(t, coordinatorReconcile(t, c).DirtyBuilt)
		require.Equal(t, step.dependents, LastEditDeltaReport().Dependents)
		for _, caller := range callers {
			got := boundCalls(reader(), caller)
			if slices.Contains(step.moved, caller) {
				require.Equal(t, []string{step.target}, got, caller)
			} else {
				require.Equal(t, want[caller], got, caller)
			}
			want[caller] = got
		}
	}
	compared.requireCompared(t)
}

// boundCalls returns the methods that the calls of a function are bound to.
func boundCalls(reader graph.Reader, caller string) []string {
	targets := builderCallTargets(reader, builderRepoPrefix+"/"+caller)
	maps.DeleteFunc(targets, func(id, _ string) bool { return graph.IsUnresolvedTarget(id) })
	bound := slices.Sorted(maps.Keys(targets))
	for i := range bound {
		bound[i] = strings.TrimPrefix(bound[i], builderRepoPrefix+"/")
	}
	return bound
}
