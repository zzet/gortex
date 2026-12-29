//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
)

// startWorkspace is a daemon's view of some repositories in one workspace, from
// one start to the next.
type startWorkspace struct {
	t     *testing.T
	repos []config.RepoEntry
	store graph.Store
	mi    *MultiIndexer
	// languages are what the workspace parses besides Go.
	languages []parser.Extractor
	// repeats counts the resolves repeated because the store refused a write.
	repeats int
}

// newStartWorkspace starts on an empty store, so every file is parsed and the
// whole graph is resolved. files are named <repository>/<path>.
func newStartWorkspace(t *testing.T, files map[string]string, languages ...parser.Extractor) *startWorkspace {
	t.Helper()
	w := &startWorkspace{t: t, store: builderOpenStore(t, "links"), languages: languages}
	roots := make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		repo, rel, _ := strings.Cut(name, "/")
		if roots[repo] == "" {
			roots[repo] = t.TempDir()
			w.repos = append(w.repos, config.RepoEntry{Name: repo, Path: roots[repo], Workspace: "shared"})
		}
		writeFileMk(t, filepath.Join(roots[repo], filepath.FromSlash(rel)), files[name])
	}
	w.open()
	w.mi.BeginParallelBatch()
	require.NoError(t, w.mi.RunRepositoryTopologyBatch(t.Context(), func(ctx context.Context) error {
		for _, repo := range w.repos {
			if _, err := w.mi.TrackRepoCtx(ctx, repo); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, w.mi.RunPreEnrichResolve(t.Context(), nil, nil))
	require.True(t, w.mi.RunDeferredPassesAllResult(t.Context()).CrossRepoComplete)
	w.mi.EndBatch()
	return w
}

func (w *startWorkspace) open() {
	w.t.Helper()
	cfg := &config.GlobalConfig{Repos: w.repos}
	cfg.SetConfigPath(filepath.Join(w.t.TempDir(), "config.yaml"))
	require.NoError(w.t, cfg.Save())
	manager, err := config.NewConfigManager(cfg.ConfigPath())
	require.NoError(w.t, err)
	registry := newTestRegistry()
	for _, language := range w.languages {
		registry.Register(language)
	}
	mi := NewMultiIndexer(w.store, registry, search.NewNull(), manager, zap.NewNop())
	w.t.Cleanup(func() { require.NoError(w.t, mi.Close(context.Background())) })
	w.mi = mi
}

// restart stops, writes one file and starts again, which parses and resolves
// that file only. ready runs when the first answers are possible.
func (w *startWorkspace) restart(name, content string, ready func()) {
	w.t.Helper()
	changed, rel, _ := strings.Cut(name, "/")
	at := slices.IndexFunc(w.repos, func(repo config.RepoEntry) bool { return repo.Name == changed })
	plans := w.startAgain(func() {
		bumpMtime(w.t, filepath.Join(w.repos[at].Path, filepath.FromSlash(rel)), content)
	}, ready)
	require.Equal(w.t, []string{changed}, slices.Collect(maps.Keys(plans)))
	require.Equal(w.t, []string{name}, plans[changed].Files)
}

// upgrade stops and starts again as if an older version had parsed the Go files,
// so the start parses all of them.
func (w *startWorkspace) upgrade() {
	w.t.Helper()
	plans := w.startAgain(func() {
		store := w.store.(*store_sqlite.Store)
		for _, repo := range w.repos {
			state, found, err := store.GetRepoIndexState(repo.Name)
			require.NoError(w.t, err)
			require.True(w.t, found)
			state.ExtractorVersions = snapshotJSON(w.t, map[string]int{"go": 1})
			require.NoError(w.t, store.SetRepoIndexState(state))
		}
	}, nil)
	require.Len(w.t, plans, len(w.repos))
}

// startAgain stops, calls between and starts again. It returns what the start
// parsed in each repository.
func (w *startWorkspace) startAgain(between, ready func()) map[string]DerivedInvalidationPlan {
	w.t.Helper()
	mtimes := make(map[string]map[string]int64)
	for _, repo := range w.repos {
		mtimes[repo.Name] = w.mi.FileMtimes(repo.Name)
	}
	require.NoError(w.t, w.mi.Close(context.Background()))
	between()
	w.open()
	w.mi.BeginParallelBatch()
	var files []string
	plans := make(map[string]DerivedInvalidationPlan)
	require.NoError(w.t, w.mi.RunRepositoryTopologyBatch(w.t.Context(), func(ctx context.Context) error {
		for _, repo := range w.repos {
			result, err := w.mi.ReconcileRepoCtx(ctx, repo, mtimes[repo.Name])
			if err != nil {
				return err
			}
			require.False(w.t, result != nil && result.FullRetrack)
			if result != nil && result.StaleFileCount > 0 {
				plans[repo.Name] = result.DerivedInvalidation
				files = append(files, result.DerivedInvalidation.Files...)
			}
		}
		return nil
	}))
	err := w.mi.RunPreEnrichResolveFiles(w.t.Context(), files, ready)
	if errors.Is(err, resolver.ErrReindexWriteRefused) {
		w.repeats++
		err = w.mi.RunPreEnrichResolveFiles(w.t.Context(), files, ready)
	}
	require.NoError(w.t, err)
	require.True(w.t, w.mi.RunDeferredPassesAllResult(w.t.Context()).CrossRepoComplete)
	w.mi.ResetBatch()
	w.mi.RunIncrementalDerivedPasses(w.t.Context(), plans)
	return plans
}

// links are the calls with the ways their arguments and results take.
func (w *startWorkspace) links() []string {
	var out []string
	for _, e := range w.store.AllEdges() {
		switch e.Kind {
		case graph.EdgeCalls, graph.EdgeArgOf, graph.EdgeReturnsTo, graph.EdgeValueFlow:
			out = append(out, fmt.Sprintf("%s -%s-> %s @%s:%d", e.From, e.Kind, e.To, e.FilePath, e.Line))
		}
	}
	slices.Sort(out)
	return out
}

// A start that parses and resolves only the file changed since the last one
// leaves the arguments and results of calls as a new index does: at the
// parameters and at the called function. That holds for the calls in the file
// and for those of other files into it.
func TestStartLinksArgumentsOfChangedFiles(t *testing.T) {
	const (
		mod  = "module example.org/app\n\ngo 1.24\n"
		use  = "package app\n\nfunc Use(n int) int {\n\tm := near(n)\n\treturn m\n}\n"
		near = "package app\n\nfunc near(v int) int { return v }\n"
	)
	one := map[string]string{"app/go.mod": mod, "app/use.go": use, "app/near.go": near}
	two := map[string]string{
		"app/go.mod":  mod,
		"app/near.go": near,
		"app/use.go":  "package app\n\nimport \"example.org/lib/far\"\n\nfunc Use(n int) int {\n\tm := near(n)\n\tk := far.Far(m)\n\treturn k\n}\n",
		"lib/go.mod":  "module example.org/lib\n\ngo 1.24\n", "lib/far/far.go": "package far\n\nfunc Far(w int) int { return w }\n",
		"lib/far/near.go": "package far\n\nfunc near() {}\n",
	}
	// Not just a comment: a file with unchanged definitions keeps its links.
	const again = "\nfunc Again(n int) int { return near(n) }\n"
	const linked = "app/use.go::Use#param:n -arg_of-> app/near.go::near#param:v @app/use.go:"
	// Changed parameters take the results from the callers until their own files
	// are saved, after a save as well (#2776).
	const lost = "app/near.go::near -returns_to-> app/use.go::Use#local:m@+2 @app/use.go:4"
	for name, tc := range map[string]struct {
		files         map[string]string
		file, content string
		want          string
		lost          string // the link of a new index that the start loses
	}{
		"calling file":              {one, "app/use.go", use + again, linked, ""},
		"called file":               {one, "app/near.go", near + "\nfunc more() {}\n", linked, ""},
		"parameter renamed":         {one, "app/near.go", "package app\n\nfunc near(w int) int { return w }\n", strings.Replace(linked, "param:v", "param:w", 1), lost},
		"function written later":    {map[string]string{"app/go.mod": mod, "app/use.go": use, "app/near.go": "package app\n"}, "app/near.go", near, linked, ""},
		"calling file of two":       {two, "app/use.go", two["app/use.go"] + again, linked, ""},
		"called file of the second": {two, "lib/far/far.go", "package far\n\nfunc Far(x int) int { return x }\n", "app/use.go::Use#local:m@+2 -arg_of-> lib/far/far.go::Far#param:x @app/use.go:7", ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newStartWorkspace(t, tc.files)
			started := false
			w.restart(tc.file, tc.content, func() {
				started = true
				if tc.file != "app/use.go" {
					return
				}
				// The first answers do not wait for this step.
				require.False(t, slices.ContainsFunc(w.links(), func(link string) bool {
					return strings.Contains(link, "-arg_of-> app/near.go::near#param:")
				}))
			})
			require.True(t, started)
			files := maps.Clone(tc.files)
			files[tc.file] = tc.content
			fresh := newStartWorkspace(t, files).links()
			for _, want := range []string{tc.want, "app/near.go::near -returns_to-> "} {
				require.True(t, slices.ContainsFunc(fresh, func(link string) bool { return strings.HasPrefix(link, want) }), "a new index has no %s:\n%s", want, strings.Join(fresh, "\n"))
			}
			if tc.lost != "" {
				require.Contains(t, fresh, tc.lost)
				fresh = slices.DeleteFunc(fresh, func(link string) bool { return link == tc.lost })
			}
			require.Equal(t, fresh, w.links())
		})
	}
}

// refusingLinkStore refuses the first writes that lead an argument on to its
// parameter or a result to its function, as a store does whose writer stays busy.
type refusingLinkStore struct {
	*store_sqlite.Store
	refuse, refused int64
	refusing        func()
}

func (s *refusingLinkStore) RefusedRebinds() int64 { return s.refused }

func (s *refusingLinkStore) ReindexEdges(batch []graph.EdgeReindex) {
	if s.refused < s.refuse && slices.ContainsFunc(batch, func(r graph.EdgeReindex) bool {
		return r.Edge.Kind == graph.EdgeReturnsTo || r.Edge.Kind == graph.EdgeArgOf && strings.Contains(r.Edge.To, "#param:")
	}) {
		s.refused++
		s.refusing()
		return
	}
	s.Store.ReindexEdges(batch)
}

// A refused write is not lost: the step repeats it by itself, and if that is
// refused as well, the start resolves its files again. The repeated resolve finds
// the call of the unchanged file bound already and must still link its result. The
// other links are complete by then, so nothing that needs only them waits.
func TestStartLinksArgumentsAfterRefusedWrites(t *testing.T) {
	const near = "package app\n\nfunc near(v int) int { return v }\n"
	files := map[string]string{
		"app/go.mod":  "module example.org/app\n\ngo 1.24\n",
		"app/use.go":  "package app\n\nfunc Use(n int) int {\n\tm := near(n)\n\treturn m\n}\n",
		"app/near.go": "package app\n",
	}
	written := maps.Clone(files)
	written["app/near.go"] = near
	fresh := newStartWorkspace(t, written).links()
	// Each try writes the links of the calls first and then those into the file.
	for name, tc := range map[string]struct {
		refuse  int64
		repeats int
	}{"one": {1, 0}, "both tries": {4, 1}} {
		t.Run(name, func(t *testing.T) {
			w := newStartWorkspace(t, files)
			store := &refusingLinkStore{Store: w.store.(*store_sqlite.Store), refuse: tc.refuse}
			store.refusing = func() { require.False(t, w.mi.StartupLinksPending()) }
			w.store = store
			w.restart("app/near.go", near, func() {
				if w.repeats == 0 {
					require.True(t, w.mi.StartupLinksPending())
				}
			})
			require.Equal(t, tc.refuse, store.refused)
			require.Equal(t, tc.repeats, w.repeats)
			require.Equal(t, fresh, w.links())
		})
	}
}

// cancellingStore cancels a context at the first read of the nodes of files.
type cancellingStore struct {
	graph.Store
	cancel context.CancelFunc
	read   int
}

func (s *cancellingStore) GetFileNodesByPaths(paths []string) map[string][]*graph.Node {
	s.read += len(paths)
	s.cancel()
	return s.Store.GetFileNodesByPaths(paths)
}

// A whole repository can need the step after an upgrade. A save waits for one
// group of files at most, and a stop for no more either.
func TestStartLinksArgumentsInGroupsOfFiles(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := &cancellingStore{Store: graph.New(), cancel: cancel}
	var files []string
	for i := range 3 * dataflowFilesPerHold {
		files = append(files, fmt.Sprintf("app/f%03d.go", i))
	}
	require.ErrorIs(t, materializeArgumentsIntoFilesInGraph(ctx, store, files), context.Canceled)
	require.Equal(t, dataflowFilesPerHold, store.read)
	require.True(t, store.ResolveMutex().TryLock())
	store.ResolveMutex().Unlock()
}
