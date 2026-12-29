package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/semantic"
)

// rootsEnrichProvider is a semantic provider that records which repositories it
// was asked to enrich.
type rootsEnrichProvider struct {
	partial bool
	enrich  func(g graph.Store, root string)
	mu      sync.Mutex
	roots   []string
}

func (*rootsEnrichProvider) Name() string        { return "roots" }
func (*rootsEnrichProvider) Languages() []string { return []string{"go"} }
func (*rootsEnrichProvider) Available() bool     { return true }
func (*rootsEnrichProvider) Close() error        { return nil }
func (p *rootsEnrichProvider) Enrich(g graph.Store, root string) (*semantic.EnrichResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.enrich != nil {
		p.enrich(g, root)
	}
	p.roots = append(p.roots, filepath.Base(root))
	result := &semantic.EnrichResult{Provider: "roots", Language: "go", Partial: p.partial}
	if p.partial {
		result.AbortReason = "deadline"
	}
	return result, nil
}
func (*rootsEnrichProvider) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	return nil, nil
}

func (p *rootsEnrichProvider) passes(repo string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, root := range p.roots {
		if root == filepath.Base(repo) {
			n++
		}
	}
	return n
}

// lateStart is one daemon start in which a test can act at a chosen point.
type lateStart struct {
	store    *store_sqlite.Store
	mi       *indexer.MultiIndexer
	state    *daemonState
	logger   *zap.Logger
	logs     *observer.ObservedLogs
	provider *rootsEnrichProvider
	warmup   *warmupTimings
	close    func()

	mu      sync.Mutex
	actions map[string]func()
}

func lateStartEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
}

func lateStartConfig(t *testing.T, repos ...string) *config.ConfigManager {
	t.Helper()
	cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	for _, repo := range repos {
		require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))
	}
	return cm
}

func newLateStart(t *testing.T, store *store_sqlite.Store, cm *config.ConfigManager) *lateStart {
	t.Helper()
	return newLateStartOn(t, store, store, cm)
}

func newLateStartOn(t *testing.T, store *store_sqlite.Store, backend graph.Store, cm *config.ConfigManager) *lateStart {
	t.Helper()
	s := &lateStart{store: store, provider: &rootsEnrichProvider{}, actions: map[string]func(){}}
	core, logs := observer.New(zap.InfoLevel)
	s.logs = logs
	s.logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		field := map[string]string{
			"daemon: warmup phase start": "phase",
			"daemon: warmup step start":  "step",
			"global pass starting":       "pass",
		}[entry.Message]
		if field == "" {
			return nil
		}
		entries := logs.FilterMessage(entry.Message).All()
		point, _ := entries[len(entries)-1].ContextMap()[field].(string)
		s.mu.Lock()
		action := s.actions[point]
		delete(s.actions, point)
		s.mu.Unlock()
		if action != nil {
			action()
		}
		return nil
	}))
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := indexer.New(backend, reg, config.Default().Index, s.logger)
	s.mi = indexer.NewMultiIndexer(backend, reg, idx.Search(), cm, s.logger)
	manager := semantic.NewManager(semantic.Config{Enabled: true}, s.logger)
	manager.RegisterProvider(s.provider)
	s.mi.SetSemanticManager(manager)
	s.state = &daemonState{graph: backend, indexer: idx, multiIndexer: s.mi, configManager: cm}
	s.close = sync.OnceFunc(func() {
		assert.NoError(t, s.mi.Close(context.Background()))
		idx.Close()
	})
	t.Cleanup(s.close)
	return s
}

// at runs action once, in the startup's own task, when the startup next reports
// that phase, step or derived pass.
func (s *lateStart) at(point string, action func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actions[point] = action
}

func (s *lateStart) add(t *testing.T, repo string) {
	t.Helper()
	result, err := s.mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repo})
	require.NoError(t, err)
	require.NotNil(t, result)
}

func (s *lateStart) run(ctx context.Context, t *testing.T) {
	t.Helper()
	_, s.warmup = warmupDaemonStateContext(ctx, s.state, s.logger, func() {}, func(context.Context, *indexer.MultiWatcher) error { return nil })
	require.NotNil(t, s.warmup)
}

func (s *lateStart) lateRounds() int {
	n := 0
	for _, entry := range s.logs.FilterMessage("daemon: warmup step start").All() {
		if entry.ContextMap()["step"] == "late_repositories" {
			n++
		}
	}
	return n
}

// lines is the whole graph without the notes that say a link was looked for and
// has no definition. They only save later resolves work, and only a resolve of
// the whole graph writes them. The start's own resolve is one, the resolve of an
// added repository is not. The links themselves are all compared, open ones too.
func (s *lateStart) lines() graphLines {
	edges := s.store.AllEdges()
	for i, edge := range edges {
		plain := *edge
		plain.Meta = maps.Clone(edge.Meta)
		delete(plain.Meta, graph.EdgeMetaResolveTerminal)
		delete(plain.Meta, graph.EdgeMetaResolveTerminalReason)
		edges[i] = &plain
	}
	return linesOf(s.store.AllNodes(), edges)
}

func (s *lateStart) assertGraph(t *testing.T, want graphLines) {
	t.Helper()
	missing, extra := want.differences(s.lines())
	assert.Empty(t, missing, "missing compared with a start that knew the repository")
	assert.Empty(t, extra, "not there after a start that knew the repository")
}

// graphOfOneStart is the graph of a start that knew all repositories from the
// beginning, so that its shared passes covered them.
func graphOfOneStart(t *testing.T, repos ...string) graphLines {
	t.Helper()
	s := newLateStart(t, openWarmupWorkStore(t), lateStartConfig(t, repos...))
	s.run(context.Background(), t)
	require.Zero(t, s.lateRounds())
	want := s.lines()
	s.close()
	return want
}

func writeCallRepository(t *testing.T, name string) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.Mkdir(repo, 0o755))
	title := strings.ToUpper(name[:1]) + name[1:]
	for file, body := range map[string]string{
		"go.mod":       "module example.com/NAME\n\ngo 1.22\n",
		"main.go":      "package main\n\ntype runnerTITLE interface{ runTITLE() }\n\ntype jobTITLE struct{}\n\nfunc (jobTITLE) runTITLE() { helperTITLE() }\n\nfunc helperTITLE() {}\n\nfunc main() {\n\tvar r runnerTITLE = jobTITLE{}\n\tr.runTITLE()\n}\n",
		"main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestHelperTITLE(t *testing.T) { helperTITLE() }\n",
	} {
		body = strings.NewReplacer("NAME", name, "TITLE", title).Replace(body)
		require.NoError(t, os.WriteFile(filepath.Join(repo, file), []byte(body), 0o644))
	}
	return repo
}

// A repository that is added while the daemon starts is only parsed then, and
// the startup's shared passes may already have picked their repositories. It
// must end the startup with the links it would have got if the startup had known
// it from the beginning. Until its references are bound, nothing may count them.
func TestRepositoryAddedDuringStartupGetsItsLinks(t *testing.T) {
	lateStartEnv(t)
	first, late := writeCallRepository(t, "first"), writeShelfRepository(t)
	want := graphOfOneStart(t, first, late)
	for _, tc := range []struct {
		point   string
		restart bool // the start finds its own repository unchanged and skips the shared passes
	}{
		{point: "deferred_passes_all"},
		{point: "end_batch"},
		{point: "end_batch", restart: true},
	} {
		t.Run(fmt.Sprintf("%s restart=%v", tc.point, tc.restart), func(t *testing.T) {
			store, cm := openWarmupWorkStore(t), lateStartConfig(t, first)
			if tc.restart {
				before := newLateStart(t, store, cm)
				before.run(context.Background(), t)
				before.close()
			}
			s := newLateStart(t, store, cm)
			added := false
			s.at(tc.point, func() {
				assert.False(t, s.mi.StartupLinksPending(), "the startup's own references are bound by now")
				s.add(t, late)
				added = true
				assert.True(t, s.mi.StartupLinksPending(), "the added repository's references are not bound")
			})
			s.at("late_repositories", func() {
				assert.True(t, s.mi.StartupLinksPending())
				assert.True(t, s.mi.RelationsPending(), "answers must stay labelled incomplete")
			})
			s.run(context.Background(), t)
			require.True(t, added, "the repository was not added during the start")
			require.NoError(t, s.warmup.resolveErr)
			s.assertGraph(t, want)
			assert.Equal(t, 1, s.provider.passes(late), "semantic passes over the added repository")
			assert.Equal(t, 1, s.lateRounds())
			assert.False(t, s.mi.StartupLinksPending())
			assert.False(t, s.mi.RelationsPending())
			assert.Empty(t, store.AllRepoWork(), "nothing is owed any more")
		})
	}
}

// Without such a repository the startup must not run any pass a second time,
// even if a shared pass left a record behind: an enrichment that stopped partial
// keeps its record for the next start.
func TestStartupWithoutLateRepositoryRepeatsNoPass(t *testing.T) {
	lateStartEnv(t)
	first := writeCallRepository(t, "first")
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%v", partial), func(t *testing.T) {
			s := newLateStart(t, openWarmupWorkStore(t), lateStartConfig(t, first))
			s.provider.partial = partial
			s.run(context.Background(), t)
			require.Equal(t, partial, len(s.store.AllRepoWork()) == 1, "records: %v", s.store.AllRepoWork())
			assert.Zero(t, s.lateRounds())
			assert.Equal(t, 1, s.logs.FilterMessage("global passes complete").Len())
			assert.Equal(t, 1, s.provider.passes(first))
		})
	}
}

// A daemon that is stopped while it catches up on an added repository must leave
// a record, so that the next start does the rest.
func TestStartupStoppedBeforeALateRepositoryIsDone(t *testing.T) {
	lateStartEnv(t)
	first, late := writeCallRepository(t, "first"), writeShelfRepository(t)
	want := graphOfOneStart(t, first, late)
	for _, point := range []string{"late_repositories", "infer_implements"} {
		t.Run(point, func(t *testing.T) {
			store, cm := openWarmupWorkStore(t), lateStartConfig(t, first)
			s := newLateStart(t, store, cm)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stopped := false
			stop := func() { cancel(); stopped = true }
			s.at("end_batch", func() { s.add(t, late) })
			s.at("late_repositories", func() {
				if point == "late_repositories" {
					stop()
					return
				}
				// The startup's own derived passes are over: the next ones
				// are those of the added repository.
				s.at(point, stop)
			})
			s.run(ctx, t)
			require.True(t, stopped, "the startup never came to the added repository")
			row, found := graph.FindRepoWork(store.RepoWork(filepath.Base(late)), graph.RepoWorkDeferredPasses)
			require.True(t, found, "the stopped startup left no record")
			assert.True(t, row.HasPass(graph.DeferredPassResolve), "owed: %v", row.Passes)
			s.close()

			next := newLateStart(t, store, cm)
			next.run(context.Background(), t)
			require.NoError(t, next.warmup.resolveErr)
			next.assertGraph(t, want)
			assert.Empty(t, store.AllRepoWork())
		})
	}
}

// Two repositories can come in at different points. The first one here is still
// in time for the shared contract and semantic passes, but not for the resolve.
func TestTwoRepositoriesAddedDuringStartup(t *testing.T) {
	lateStartEnv(t)
	first, second, third := writeCallRepository(t, "first"), writeCallRepository(t, "second"), writeShelfRepository(t)
	want := graphOfOneStart(t, first, second, third)
	s := newLateStart(t, openWarmupWorkStore(t), lateStartConfig(t, first))
	s.at("deferred_passes_all", func() { s.add(t, second) })
	s.at("end_batch", func() { s.add(t, third) })
	s.run(context.Background(), t)
	require.NoError(t, s.warmup.resolveErr)
	s.assertGraph(t, want)
	assert.Equal(t, 1, s.lateRounds())
	for _, repo := range []string{second, third} {
		assert.Equal(t, 1, s.provider.passes(repo), "semantic passes over %s", filepath.Base(repo))
	}
	assert.Empty(t, s.store.AllRepoWork())
}
