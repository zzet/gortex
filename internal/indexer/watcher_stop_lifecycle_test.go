//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func TestWatcherStopReturnsAfterPreLoopStartFailure(t *testing.T) {
	_, _, watcher := inertTestWatcher(t, "main.go", "package main\n\nfunc Value() int { return 0 }\n")

	require.Error(t, watcher.Start(nil))
	require.NoError(t, watcher.Stop())
}

func TestWatcherConcurrentStopAndPreLoopStartFailureSignalOnce(t *testing.T) {
	_, _, watcher := inertTestWatcher(t, "main.go", "package main\n\nfunc Value() int { return 0 }\n")
	failureReady := make(chan struct{})
	releaseFailure := make(chan struct{})
	watcher.startFailureBeforeSignal = func() {
		close(failureReady)
		<-releaseFailure
	}
	stopAdmissionClosed := make(chan struct{})
	watcher.stopAdmissionClosed = func() { close(stopAdmissionClosed) }

	startDone := make(chan error, 1)
	go func() { startDone <- watcher.Start(nil) }()
	<-failureReady
	stopDone := make(chan error, 1)
	go func() { stopDone <- watcher.Stop() }()
	<-stopAdmissionClosed
	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned before the failed Start published loop termination: %v", err)
	default:
	}

	close(releaseFailure)
	require.Error(t, <-startDone)
	require.NoError(t, <-stopDone)

	// A late loop owner observes done and publishes through the same once. This
	// would panic here if Start's error path and loop teardown could both close
	// stopped directly.
	watcher.loop()
	select {
	case <-watcher.stopped:
	default:
		t.Fatal("watcher termination was not published")
	}
}

func TestWatcherStopJoinsClaimedPointMutation(t *testing.T) {
	dir, _, watcher := inertTestWatcher(t, "main.go", "package main\n\nfunc Value() int { return 0 }\n")
	watcher.degradedNoFsnotify = true
	watcher.config.DebounceMs = 1
	path := filepath.Join(dir, "main.go")

	claimed := make(chan struct{})
	release := make(chan struct{})
	watcher.pointMutationClaimed = func(string) {
		close(claimed)
		<-release
	}
	admissionClosed := make(chan struct{})
	watcher.stopAdmissionClosed = func() { close(admissionClosed) }

	ticket, err := watcher.EnqueueFileMutation(context.Background(), path)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	<-claimed

	stopDone := make(chan error, 1)
	go func() { stopDone <- watcher.Stop() }()
	<-admissionClosed
	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned while a claimed point mutation still owned graph work: %v", err)
	default:
	}

	close(release)
	require.NoError(t, <-stopDone)
	result, ok := <-ticket.Done
	require.True(t, ok)
	require.ErrorIs(t, result.Err, errWatcherStopped)
}

func TestWatcherEnqueueAdmissionCannotCrossStop(t *testing.T) {
	dir, _, watcher := inertTestWatcher(t, "main.go", "package main\n\nfunc Value() int { return 0 }\n")
	watcher.degradedNoFsnotify = true
	path := filepath.Join(dir, "main.go")

	beforeAdmission := make(chan struct{})
	releaseAdmission := make(chan struct{})
	watcher.mutationBeforeAdmission = func() {
		close(beforeAdmission)
		<-releaseAdmission
	}
	admissionClosed := make(chan struct{})
	watcher.stopAdmissionClosed = func() { close(admissionClosed) }

	type enqueueResult struct {
		ticket *MutationTicket
		err    error
	}
	enqueued := make(chan enqueueResult, 1)
	go func() {
		ticket, err := watcher.EnqueueFileMutation(context.Background(), path)
		enqueued <- enqueueResult{ticket: ticket, err: err}
	}()
	<-beforeAdmission

	stopDone := make(chan error, 1)
	go func() { stopDone <- watcher.Stop() }()
	<-admissionClosed
	close(releaseAdmission)

	result := <-enqueued
	require.Nil(t, result.ticket)
	require.ErrorIs(t, result.err, errWatcherStopped)
	require.NoError(t, <-stopDone)
	watcher.mu.Lock()
	require.Empty(t, watcher.pending)
	require.Empty(t, watcher.mutationWaiters)
	watcher.mu.Unlock()
}

func TestWatcherStopJoinsAuxiliaryGraphWorkers(t *testing.T) {
	tests := []struct {
		name     string
		schedule func(*Watcher)
		install  func(*Watcher, func())
	}{
		{
			name: "overflow",
			schedule: func(w *Watcher) {
				w.triggerOverflowReconcile("test")
			},
			install: func(w *Watcher, fn func()) { w.reconcileFn = fn },
		},
		{
			name: "directory",
			schedule: func(w *Watcher) {
				w.enqueueDirScan(filepath.Join(w.indexer.rootPath, "new-dir"))
			},
			install: func(w *Watcher, fn func()) {
				w.scanFn = func(map[string]struct{}) { fn() }
			},
		},
		{
			name: "reresolve",
			schedule: func(w *Watcher) {
				w.enqueueReresolve(filepath.Join(w.indexer.rootPath, "main.go"))
			},
			install: func(w *Watcher, fn func()) {
				w.reresolveFn = func(map[string]struct{}) { fn() }
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, watcher := inertTestWatcher(t, "main.go", "package main\n\nfunc Value() int { return 0 }\n")
			watcher.degradedNoFsnotify = true
			entered := make(chan struct{})
			release := make(chan struct{})
			tt.install(watcher, func() {
				close(entered)
				<-release
			})
			admissionClosed := make(chan struct{})
			watcher.stopAdmissionClosed = func() { close(admissionClosed) }

			tt.schedule(watcher)
			<-entered
			stopDone := make(chan error, 1)
			go func() { stopDone <- watcher.Stop() }()
			<-admissionClosed
			select {
			case err := <-stopDone:
				t.Fatalf("Stop returned before %s worker left graph work: %v", tt.name, err)
			default:
			}
			close(release)
			require.NoError(t, <-stopDone)
		})
	}
}

func TestWatcherAdmissionAfterStopIsRejected(t *testing.T) {
	_, _, watcher := inertTestWatcher(t, "main.go", "package main\n\nfunc Value() int { return 0 }\n")
	watcher.degradedNoFsnotify = true
	require.NoError(t, watcher.Stop())

	ticket, err := watcher.EnqueueFileMutation(context.Background(), filepath.Join(watcher.indexer.rootPath, "main.go"))
	require.Nil(t, ticket)
	require.ErrorIs(t, err, errWatcherStopped)
}

const (
	stopReconcileFiles   = 40
	stopRestartChanged   = 12
	stopRestartUnchanged = 90
	stopRestartUnrelated = 200
)

type gatedGoExtractor struct {
	*languages.GoExtractor
	mu      sync.Mutex
	armed   bool
	reads   map[string]int
	entered chan struct{}
	release chan struct{}
}

func (g *gatedGoExtractor) arm() (<-chan struct{}, chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed, g.reads = true, map[string]int{}
	g.entered, g.release = make(chan struct{}), make(chan struct{})
	return g.entered, g.release
}

func (g *gatedGoExtractor) read(path string) {
	g.mu.Lock()
	if !g.armed {
		g.mu.Unlock()
		return
	}
	g.reads[filepath.Base(path)]++
	first := len(g.reads) == 1 && g.reads[filepath.Base(path)] == 1
	entered, release := g.entered, g.release
	g.mu.Unlock()
	if first {
		close(entered)
		<-release
	}
}

func (g *gatedGoExtractor) readFiles() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Sorted(maps.Keys(g.reads))
}

func (g *gatedGoExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	g.read(path)
	return g.GoExtractor.Extract(path, src)
}

func (g *gatedGoExtractor) ExtractWithOptions(path string, src []byte, opts parser.ExtractionOptions) (*parser.ExtractionResult, error) {
	g.read(path)
	return g.GoExtractor.ExtractWithOptions(path, src, opts)
}

func callsHelper(g graph.Store, idx *Indexer, file string) bool {
	for _, node := range g.GetFileNodes(idx.prefixPath(file)) {
		for _, edge := range g.GetOutEdges(node.ID) {
			if edge.Kind == graph.EdgeCalls && strings.HasSuffix(edge.To, "helper.go::Helper") {
				return true
			}
		}
	}
	return false
}

func TestWatcherStopEndsFullTreeReconcileAfterCurrentFile(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		sqlite, merkle, multi bool
	}{
		{name: "memory"},
		{name: "sqlite", sqlite: true},
		{name: "merkle", merkle: true},
		{name: "multi_memory", multi: true},
		{name: "multi_sqlite", multi: true, sqlite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "helper.go"), "package main\n\nfunc Helper() {}\n")
			var changed []string
			for i := range stopReconcileFiles {
				name := fmt.Sprintf("f%02d.go", i)
				changed = append(changed, name)
				writeTestFile(t, filepath.Join(dir, name), fmt.Sprintf("package main\n\nfunc F%02d() {}\n", i))
			}

			var store graph.Store = graph.New()
			if tc.sqlite {
				s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "g.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				store = s
			}
			extractor := &gatedGoExtractor{GoExtractor: languages.NewGoExtractor()}
			reg := parser.NewRegistry()
			reg.Register(extractor)

			var idx *Indexer
			var w *Watcher
			var reconcile func() error
			if tc.multi {
				cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
				require.NoError(t, err)
				cm.Global().ReplaceRepos([]config.RepoEntry{{Path: dir, Name: "repo"}})
				mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
				_, err = mi.IndexAll()
				require.NoError(t, err)
				mw, err := NewMultiWatcher(mi, map[string]config.WatchConfig{"repo": {Enabled: true, DebounceMs: 10}}, zap.NewNop())
				require.NoError(t, err)
				idx, w = mi.GetIndexer("repo"), mw.watchers["repo"]
				require.NotNil(t, w)
				w.degradedNoFsnotify = true
				reconcile = func() error {
					_, err := mi.IncrementalReindexRepo("repo", nil)
					return err
				}
			} else {
				cfg := config.Default().Index
				cfg.Workers, cfg.Merkle = 2, tc.merkle
				idx = New(store, reg, cfg, zap.NewNop())
				idx.search = search.NewNull()
				idx.SetRootPath(dir)
				_, err := idx.Index(dir)
				require.NoError(t, err)
				w, err = NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
				require.NoError(t, err)
				w.degradedNoFsnotify = true
				reconcile = func() error {
					_, err := idx.IncrementalReindexPaths(dir, nil)
					return err
				}
			}

			entered, release := extractor.arm()
			later := time.Now().Add(time.Hour)
			for i, name := range changed {
				path := filepath.Join(dir, name)
				writeTestFile(t, path, fmt.Sprintf("package main\n\nfunc F%02d() { Helper() }\n", i))
				require.NoError(t, os.Chtimes(path, later, later))
			}

			w.triggerFullTreeReconcile("test", true)
			<-entered
			stopDone := make(chan error, 1)
			go func() { stopDone <- w.Stop() }()
			<-w.done
			close(release)
			require.NoError(t, <-stopDone)

			finished := extractor.readFiles()
			require.Len(t, finished, 1)
			for _, name := range changed {
				require.Equal(t, name == finished[0], callsHelper(store, idx, name), name)
				require.NotEmpty(t, store.GetFileNodes(idx.prefixPath(name)), name)
			}

			_, release = extractor.arm()
			close(release)
			require.NoError(t, reconcile())
			require.Equal(t, slices.DeleteFunc(slices.Clone(changed), func(name string) bool { return name == finished[0] }), extractor.readFiles())
			for _, name := range changed {
				require.True(t, callsHelper(store, idx, name), name)
			}
		})
	}
}

type gatedTSExtractor struct {
	*languages.TypeScriptExtractor
	gate *gatedGoExtractor
}

func (g gatedTSExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	g.gate.read(path)
	return g.TypeScriptExtractor.Extract(path, src)
}

func graphRows(t *testing.T, g graph.Store) []string {
	t.Helper()
	var rows []string
	for _, node := range g.AllNodes() {
		row, err := json.Marshal(node)
		require.NoError(t, err)
		rows = append(rows, string(row))
	}
	for _, edge := range g.AllEdges() {
		row, err := json.Marshal(edge)
		require.NoError(t, err)
		rows = append(rows, string(row))
	}
	slices.Sort(rows)
	return rows
}

func TestRestartAfterStoppedReconcileReadsOnlyUnreadFiles(t *testing.T) {
	for _, lang := range []struct {
		name, ext, helper, gone, before, after, importsGone string
	}{
		{
			name: "go", ext: ".go",
			helper:      "package main\n\nfunc Helper() {}\n",
			gone:        "package main\n\nfunc Gone() {}\n",
			before:      "package main\n\nfunc F%02d() {}\n",
			after:       "package main\n\nfunc F%02d() { Helper() }\n",
			importsGone: "package main\n\nfunc User() { Gone() }\n",
		},
		{
			name: "typescript", ext: ".ts",
			helper:      "export function helper() {}\n",
			gone:        "export function gone() {}\n",
			before:      "export function f%02d() {}\n",
			after:       "import { helper } from \"./helper\";\nexport function f%02d() { helper() }\n",
			importsGone: "import { gone } from \"./gone\";\nexport function user() { gone() }\n",
		},
	} {
		for _, deletion := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_deletion_%t", lang.name, deletion), func(t *testing.T) {
				dir := t.TempDir()
				write := func(name, src string, at time.Time) {
					path := filepath.Join(dir, name)
					writeTestFile(t, path, src)
					require.NoError(t, os.Chtimes(path, at, at))
				}
				earlier := time.Now().Add(-time.Hour)
				later := time.Now().Add(time.Hour)
				var changed []string
				seed := func() {
					write("helper"+lang.ext, lang.helper, earlier)
					write("gone"+lang.ext, lang.gone, earlier)
					write("user"+lang.ext, lang.importsGone, earlier)
					for i := range stopRestartUnchanged {
						write(fmt.Sprintf("u%03d%s", i, lang.ext), fmt.Sprintf(lang.before, 100+i), earlier)
					}
					changed = changed[:0]
					for i := range stopRestartChanged {
						name := fmt.Sprintf("f%02d%s", i, lang.ext)
						changed = append(changed, name)
						write(name, fmt.Sprintf(lang.before, i), earlier)
					}
				}
				edit := func() {
					for i, name := range changed {
						write(name, fmt.Sprintf(lang.after, i), later)
					}
					if deletion {
						require.NoError(t, os.Remove(filepath.Join(dir, "gone"+lang.ext)))
					}
				}

				cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
				require.NoError(t, err)
				entry := config.RepoEntry{Path: dir, Name: "repo"}
				cm.Global().ReplaceRepos([]config.RepoEntry{entry})
				extractor := &gatedGoExtractor{GoExtractor: languages.NewGoExtractor()}
				open := func(path string) (*store_sqlite.Store, *MultiIndexer) {
					store, err := store_sqlite.Open(path)
					require.NoError(t, err)
					reg := parser.NewRegistry()
					reg.Register(extractor)
					reg.Register(gatedTSExtractor{languages.NewTypeScriptExtractor(), extractor})
					return store, NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
				}
				restart := func(store *store_sqlite.Store, path string) (*store_sqlite.Store, *MultiIndexer) {
					require.NoError(t, store.Close())
					store, mi := open(path)
					_, err := mi.ReconcileRepoCtx(t.Context(), entry, store.LoadFileMtimes("repo"))
					require.NoError(t, err)
					return store, mi
				}

				run := func(stop bool) []string {
					seed()
					path := filepath.Join(t.TempDir(), "g.sqlite")
					store, mi := open(path)
					_, err := mi.TrackRepoCtx(t.Context(), entry)
					require.NoError(t, err)
					edit()
					if !stop {
						store, _ = restart(store, path)
						defer func() { require.NoError(t, store.Close()) }()
						return graphRows(t, store)
					}

					mw, err := NewMultiWatcher(mi, map[string]config.WatchConfig{"repo": {Enabled: true, DebounceMs: 10}}, zap.NewNop())
					require.NoError(t, err)
					w := mw.watchers["repo"]
					require.NotNil(t, w)
					w.degradedNoFsnotify = true
					entered, release := extractor.arm()
					w.triggerFullTreeReconcile("test", true)
					<-entered
					stopDone := make(chan error, 1)
					go func() { stopDone <- w.Stop() }()
					<-w.done
					close(release)
					require.NoError(t, <-stopDone)
					finished := extractor.readFiles()
					if !deletion {
						require.Len(t, finished, 1)
					}

					_, release = extractor.arm()
					close(release)
					store, _ = restart(store, path)
					defer func() { require.NoError(t, store.Close()) }()
					unread := slices.DeleteFunc(slices.Clone(changed), func(name string) bool { return slices.Contains(finished, name) })
					if deletion {
						require.Contains(t, finished, "user"+lang.ext)
					}
					require.Equal(t, unread, extractor.readFiles(), "read before the stop: %v", finished)
					requireNoUnreadMark(t, store)
					return graphRows(t, store)
				}

				uninterrupted := run(false)
				require.Equal(t, uninterrupted, run(true))
			})
		}
	}
}

func TestStoppedReconcileRebindsChangedAlias(t *testing.T) {
	run := func(t *testing.T, stop, restart bool) []string {
		dir := t.TempDir()
		write := func(name, src string, at time.Time) {
			path := filepath.Join(dir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			writeTestFile(t, path, src)
			require.NoError(t, os.Chtimes(path, at, at))
		}
		earlier, later := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		const tsconfig = `{"compilerOptions":{"baseUrl":".","paths":{"@x/*":["./%s/*"]}}}`
		const caller = "import { helper } from \"@x/helper\";\nexport function f%02d() { helper() }\n"
		write("tsconfig.json", fmt.Sprintf(tsconfig, "a"), earlier)
		write("a/helper.ts", "export function helper() {}\n", earlier)
		write("b/helper.ts", "export function helper() {}\n", earlier)
		for i := range stopRestartChanged {
			write(fmt.Sprintf("f%02d.ts", i), fmt.Sprintf(caller, i), earlier)
		}
		for i := range stopRestartUnrelated {
			write(fmt.Sprintf("g%03d.go", i), fmt.Sprintf("package main\n\nfunc G%03d() {}\n", i), earlier)
		}

		cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, err)
		entry := config.RepoEntry{Path: dir, Name: "repo"}
		cm.Global().ReplaceRepos([]config.RepoEntry{entry})
		extractor := &gatedGoExtractor{GoExtractor: languages.NewGoExtractor()}
		path := filepath.Join(t.TempDir(), "g.sqlite")
		open := func() (*store_sqlite.Store, *MultiIndexer) {
			store, err := store_sqlite.Open(path)
			require.NoError(t, err)
			reg := parser.NewRegistry()
			reg.Register(extractor)
			reg.Register(gatedTSExtractor{languages.NewTypeScriptExtractor(), extractor})
			return store, NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
		}
		store, mi := open()
		defer func() { require.NoError(t, store.Close()) }()
		_, err = mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
		write("tsconfig.json", fmt.Sprintf(tsconfig, "b"), later)

		unreadable := filepath.Join(dir, "a", "helper.ts")
		if stop {
			mw, err := NewMultiWatcher(mi, map[string]config.WatchConfig{"repo": {Enabled: true, DebounceMs: 10}}, zap.NewNop())
			require.NoError(t, err)
			w := mw.watchers["repo"]
			require.NotNil(t, w)
			w.degradedNoFsnotify = true
			if !restart {
				require.NoError(t, os.Chmod(unreadable, 0))
				if _, err := os.ReadFile(unreadable); err == nil {
					t.Skip("file permissions do not make a file unreadable here")
				}
			}
			entered, release := extractor.arm()
			w.triggerFullTreeReconcile("test", true)
			<-entered
			stopDone := make(chan error, 1)
			go func() { stopDone <- w.Stop() }()
			<-w.done
			close(release)
			require.NoError(t, <-stopDone)
			require.NoError(t, os.Chmod(unreadable, 0o644))
			require.Len(t, extractor.readFiles(), 1)
		}

		_, release := extractor.arm()
		close(release)
		if restart {
			require.NoError(t, os.Remove(filepath.Join(dir, "f05.ts")))
			require.NoError(t, store.Close())
			store, mi = open()
			_, err = mi.ReconcileRepoCtx(t.Context(), entry, store.LoadFileMtimes("repo"))
		} else {
			_, err = mi.IncrementalReindexRepo("repo", []string{filepath.Join(dir, "f05.ts")})
		}
		require.NoError(t, err)
		requireNoUnreadMark(t, store)
		digest, err := store.TSAliasDigest("repo")
		require.NoError(t, err)
		require.NotEmpty(t, digest)
		return graphRows(t, store)
	}

	for name, restart := range map[string]bool{"restart": true, "same_process_after_a_failed_file": false} {
		t.Run(name, func(t *testing.T) {
			uninterrupted := run(t, false, restart)
			require.Equal(t, uninterrupted, run(t, true, restart))
		})
	}
}

func requireNoUnreadMark(t *testing.T, store *store_sqlite.Store) {
	t.Helper()
	for path, mtime := range store.LoadFileMtimes("repo") {
		require.Positive(t, mtime, path)
	}
}

func TestReattachedWatcherReadsFilesLeftUnread(t *testing.T) {
	dir := t.TempDir()
	write := func(i int, body string, at time.Time) {
		path := filepath.Join(dir, fmt.Sprintf("f%02d.go", i))
		writeTestFile(t, path, fmt.Sprintf("package main\n\nfunc F%02d() {%s}\n", i, body))
		require.NoError(t, os.Chtimes(path, at, at))
	}
	writeTestFile(t, filepath.Join(dir, "helper.go"), "package main\n\nfunc Helper() {}\n")
	for i := range stopRestartChanged {
		write(i, "", time.Now().Add(-time.Hour))
	}
	cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	entry := config.RepoEntry{Path: dir, Name: "repo"}
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "g.sqlite"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	extractor := &gatedGoExtractor{GoExtractor: languages.NewGoExtractor()}
	reg := parser.NewRegistry()
	reg.Register(extractor)
	mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)

	cfg := config.WatchConfig{DebounceMs: 10}
	mw, err := NewMultiWatcher(mi, nil, zap.NewNop())
	require.NoError(t, err)
	reconciled := make(chan error, 64)
	mw.onWatcherCreated = func(_ string, w *Watcher) {
		w.slowWatchMountFn = func(string) bool { return true }
		reindex := w.treeReindex
		w.treeReindex = func(stop context.Context) (*IndexResult, error) {
			result, err := reindex(stop)
			reconciled <- err
			return result, err
		}
	}
	require.NoError(t, mw.AddRepo("repo", cfg))
	for i := range stopRestartChanged {
		write(i, " Helper() ", time.Now().Add(time.Hour))
	}
	entered, release := extractor.arm()
	w := mw.watchers["repo"]
	w.triggerFullTreeReconcile("test", true)
	<-entered
	removed := make(chan error, 1)
	go func() { removed <- mw.RemoveRepo("repo") }()
	<-w.done
	close(release)
	require.NoError(t, <-removed)
	require.ErrorIs(t, <-reconciled, errReindexStopped)
	require.Less(t, len(extractor.readFiles()), stopRestartChanged)

	require.NoError(t, mw.AddRepo("repo", cfg))
	defer func() { require.NoError(t, mw.RemoveRepo("repo")) }()
	select {
	case err := <-reconciled:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("the new watcher did not read the files its predecessor left unread")
	}
	idx := mi.GetIndexer("repo")
	for i := range stopRestartChanged {
		require.True(t, callsHelper(store, idx, fmt.Sprintf("f%02d.go", i)), "f%02d.go", i)
	}
	require.False(t, idx.unreadAfterStop.Load())
	requireNoUnreadMark(t, store)
}

func TestKeepUnreadFilesChangedWhenMerkleTreeCannotBeSaved(t *testing.T) {
	setup := func(t *testing.T) (*Indexer, string, string) {
		dir := t.TempDir()
		path := filepath.Join(dir, "f.go")
		writeTestFile(t, path, "package main\n\nfunc F() {}\n")
		idx := newTestIndexer(graph.New())
		idx.storeRootPath(dir)
		idx.passUnread = []string{path}
		tree := merkleTreeFile(dir)
		require.NoError(t, os.MkdirAll(tree, 0o755))
		return idx, dir, tree
	}
	t.Run("removed", func(t *testing.T) {
		idx, dir, tree := setup(t)
		require.True(t, idx.keepUnreadFilesChanged(dir, true))
		require.NoFileExists(t, tree)
		require.NoDirExists(t, tree)
	})
	t.Run("not_removable", func(t *testing.T) {
		idx, dir, tree := setup(t)
		writeTestFile(t, filepath.Join(tree, "held"), "")
		require.False(t, idx.keepUnreadFilesChanged(dir, true))
	})
}
