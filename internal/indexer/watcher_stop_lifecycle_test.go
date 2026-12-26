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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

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
			importsGone: "import { gone } from \"./away\";\nexport function user() { gone() }\n",
		},
	} {
		for _, also := range []string{"nothing", "deletion", "addition"} { // of a file that another one imports
			t.Run(fmt.Sprintf("%s_%s", lang.name, also), func(t *testing.T) {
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
					if also != "addition" {
						write("away"+lang.ext, lang.gone, earlier)
					} else {
						require.NoError(t, os.RemoveAll(filepath.Join(dir, "away"+lang.ext)))
					}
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
					switch also {
					case "deletion":
						require.NoError(t, os.Remove(filepath.Join(dir, "away"+lang.ext)))
					case "addition":
						write("away"+lang.ext, lang.gone, later)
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
					switch {
					case also == "nothing":
						require.Len(t, finished, 1)
					case also == "addition" && lang.ext == ".ts":
						// Its content is as it was, so only this pass can tell that its import has a target now.
						require.Equal(t, []string{"away.ts", "user.ts"}, finished)
					case also == "addition":
						require.Equal(t, []string{"away.go"}, finished)
					}

					_, release = extractor.arm()
					close(release)
					store, _ = restart(store, path)
					defer func() { require.NoError(t, store.Close()) }()
					unread := slices.DeleteFunc(slices.Clone(changed), func(name string) bool { return slices.Contains(finished, name) })
					if also == "deletion" {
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

const (
	gitStopFiles     = 12
	gitStopUnchanged = 30
)

type gitStopFixture struct {
	dir, first, second string
	files              []string
	sqlite             bool
}

func newGitStopFixture(t *testing.T, sqlite bool) *gitStopFixture {
	t.Helper()
	dir, _ := initGitWatcherRepo(t)
	f := &gitStopFixture{dir: dir, sqlite: sqlite}
	writeTestFile(t, filepath.Join(dir, "helper.go"), "package main\n\nfunc Helper() {}\n")
	writeTestFile(t, filepath.Join(dir, "gone.go"), "package main\n\nfunc Gone() {}\n")
	for i := range gitStopFiles {
		f.files = append(f.files, fmt.Sprintf("f%02d.go", i))
		writeTestFile(t, filepath.Join(dir, f.files[i]), fmt.Sprintf("package main\n\nfunc F%02d() {}\n", i))
	}
	for i := range gitStopUnchanged {
		writeTestFile(t, filepath.Join(dir, fmt.Sprintf("u%02d.go", i)), fmt.Sprintf("package main\n\nfunc U%02d() {}\n", i))
	}
	commit := func() string {
		runGitWatcherGit(t, dir, "add", "-A")
		runGitWatcherGit(t, dir, "commit", "-m", "change")
		return runGitWatcherGit(t, dir, "rev-parse", "HEAD")
	}
	f.first = commit()
	runGitWatcherGit(t, dir, "checkout", "-b", "other")
	for i, name := range f.files {
		writeTestFile(t, filepath.Join(dir, name), fmt.Sprintf("package main\n\nfunc F%02d() { Helper() }\n", i))
	}
	require.NoError(t, os.Remove(filepath.Join(dir, "gone.go")))
	writeTestFile(t, filepath.Join(dir, "added.go"), "package main\n\nfunc Added() { Helper() }\n")
	f.files = append(f.files, "added.go")
	slices.Sort(f.files)
	f.second = commit()
	return f
}

func (f *gitStopFixture) checkout(t *testing.T, rev string, age time.Duration) {
	t.Helper()
	runGitWatcherGit(t, f.dir, "checkout", "--detach", rev)
	at := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Add(age)
	paths, err := filepath.Glob(filepath.Join(f.dir, "*.go"))
	require.NoError(t, err)
	for _, path := range paths {
		stamp := at
		if !slices.Contains(f.files, filepath.Base(path)) {
			stamp = at.Add(-age)
		}
		require.NoError(t, os.Chtimes(path, stamp, stamp))
	}
}

type gitStopRun struct {
	store     graph.Store
	dbPath    string
	mi        *MultiIndexer
	mw        *MultiWatcher
	w         *Watcher
	gw        *GitWatcher
	extractor *gatedGoExtractor
	logger    *zap.Logger
	logs      *observer.ObservedLogs
	drained   chan int
	entry     config.RepoEntry
	cm        *config.ConfigManager
}

func (f *gitStopFixture) open(t *testing.T, r *gitStopRun) {
	t.Helper()
	if f.sqlite {
		s, err := store_sqlite.Open(r.dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		r.store = s
	}
	reg := parser.NewRegistry()
	reg.Register(r.extractor)
	r.mi = NewMultiIndexer(r.store, reg, search.NewNull(), r.cm, r.logger)
}

func (f *gitStopFixture) start(t *testing.T) *gitStopRun {
	t.Helper()
	f.checkout(t, f.first, 0)
	cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	r := &gitStopRun{
		store:     graph.New(),
		dbPath:    filepath.Join(t.TempDir(), "g.sqlite"),
		extractor: &gatedGoExtractor{GoExtractor: languages.NewGoExtractor()},
		drained:   make(chan int, 8),
		entry:     config.RepoEntry{Path: f.dir, Name: "repo"},
		cm:        cm,
	}
	core, logs := observer.New(zap.InfoLevel)
	r.logger, r.logs = zap.New(core), logs
	cm.Global().ReplaceRepos([]config.RepoEntry{r.entry})
	f.open(t, r)
	_, err = r.mi.TrackRepoCtx(t.Context(), r.entry)
	require.NoError(t, err)

	r.mw, err = NewMultiWatcher(r.mi, map[string]config.WatchConfig{"repo": {Enabled: true, DebounceMs: 10}}, r.logger)
	require.NoError(t, err)
	r.w = r.mw.watchers["repo"]
	require.NotNil(t, r.w)
	r.w.degradedNoFsnotify = true

	f.checkout(t, f.second, time.Hour)
	r.gw, err = NewGitWatcher(f.dir, r.mi.GetIndexer("repo"), r.logger)
	require.NoError(t, err)
	r.gw.setTopologyOwner(false)
	r.mw.configureGitWatcher("repo", r.gw)
	r.gw.drained = func(n int) { r.drained <- n }
	require.NoError(t, r.gw.Start())
	r.gw.mu.Lock()
	r.gw.lastSHA, r.gw.debounce = f.first, 0
	r.gw.mu.Unlock()
	r.mw.mu.Lock()
	r.mw.started["repo"] = true
	r.mw.installStartedGitWatcherLocked("repo", r.gw)
	r.mw.mu.Unlock()
	t.Cleanup(func() { _ = r.mw.Stop() })
	return r
}

func (r *gitStopRun) lastSHA() string {
	r.gw.mu.Lock()
	defer r.gw.mu.Unlock()
	return r.gw.lastSHA
}

func (f *gitStopFixture) nextStart(t *testing.T, r *gitStopRun) {
	t.Helper()
	_, release := r.extractor.arm()
	close(release)
	if !f.sqlite {
		_, err := r.mi.IncrementalReindexRepo("repo", nil)
		require.NoError(t, err)
		return
	}
	require.NoError(t, r.store.(*store_sqlite.Store).Close())
	f.open(t, r)
	_, err := r.mi.ReconcileRepoCtx(t.Context(), r.entry, r.store.(*store_sqlite.Store).LoadFileMtimes("repo"))
	require.NoError(t, err)
}

func TestStopEndsBranchSwitchReconcileAfterCurrentFile(t *testing.T) {
	for name, sqlite := range map[string]bool{"memory": false, "sqlite": true} {
		t.Run(name, func(t *testing.T) {
			f := newGitStopFixture(t, sqlite)

			whole := f.start(t)
			whole.gw.scheduleReconcile("test")
			<-whole.drained
			require.Equal(t, f.second, whole.lastSHA())
			require.NoError(t, whole.mw.Stop())
			f.nextStart(t, whole)
			want := graphRows(t, whole.store)

			r := f.start(t)
			entered, release := r.extractor.arm()
			r.gw.scheduleReconcile("test")
			<-entered
			stopDone := make(chan error, 1)
			go func() { stopDone <- r.mw.Stop() }()
			<-r.w.done
			close(release)
			require.NoError(t, <-stopDone)

			finished := r.extractor.readFiles()
			require.Len(t, finished, 1)
			require.Equal(t, f.first, r.lastSHA(), "the stopped branch switch was recorded as done")
			require.Empty(t, r.drained)
			require.Zero(t, r.logs.FilterMessage("git-watcher: reconciled ref change").Len())
			require.Empty(t, r.logs.FilterLevelExact(zap.WarnLevel).All())
			require.Empty(t, r.logs.FilterLevelExact(zap.ErrorLevel).All())

			f.nextStart(t, r)
			unread := slices.DeleteFunc(slices.Clone(f.files), func(name string) bool { return slices.Contains(finished, name) })
			require.Equal(t, unread, r.extractor.readFiles(), "read before the stop: %v", finished)
			if sqlite {
				requireNoUnreadMark(t, r.store.(*store_sqlite.Store))
			}
			require.Equal(t, want, graphRows(t, r.store))
		})
	}
}

func TestStopKeepsSharedBranchSwitchPassForOtherCallers(t *testing.T) {
	for name, readRepair := range map[string]bool{"explicit": false, "read_repair": true} {
		t.Run(name, func(t *testing.T) {
			f := newGitStopFixture(t, false)
			r := f.start(t)
			idx := r.mi.GetIndexer("repo")
			coordinator := idx.repositoryMutations()
			queued := func(n int) func() bool {
				return func() bool {
					coordinator.mu.Lock()
					defer coordinator.mu.Unlock()
					return len(coordinator.waiters) == n
				}
			}
			held, unhold := make(chan struct{}), make(chan struct{})
			holderDone := make(chan error, 1)
			go func() {
				holderDone <- idx.coordinateRepositoryMutation(context.Background(), OutputEntryGitWatcherFinalize, func() error {
					close(held)
					<-unhold
					return nil
				})
			}()
			<-held
			entered, release := r.extractor.arm()
			r.gw.scheduleReconcile("test")
			require.Eventually(t, queued(1), 20*time.Second, time.Millisecond)
			other := make(chan error, 1)
			go func() {
				var observed *ReadRepairObserver
				if readRepair {
					observed = &ReadRepairObserver{Complete: func(ReadRepairObservation) {}}
				}
				_, err := r.mi.IncrementalReindexRepoObserved("repo", nil, observed)
				other <- err
			}()
			require.Eventually(t, queued(2), 20*time.Second, time.Millisecond)
			close(unhold)
			require.NoError(t, <-holderDone)

			<-entered
			stopDone := make(chan error, 1)
			go func() { stopDone <- r.mw.Stop() }()
			<-r.w.done
			close(release)
			require.NoError(t, <-other)
			require.NoError(t, <-stopDone)
			require.Subset(t, r.extractor.readFiles(), f.files)
			require.Equal(t, f.second, r.lastSHA())
		})
	}
}

func TestStoppedWatcherStartsNoFollowUpBranchSwitchReconcile(t *testing.T) {
	f := newGitStopFixture(t, false)
	r := f.start(t)
	var passes atomic.Int32
	reindex := r.gw.batchReindex
	r.gw.batchReindex = func(paths []string) (*IndexResult, error) {
		passes.Add(1)
		return reindex(paths)
	}
	entered, release := r.extractor.arm()
	r.gw.scheduleReconcile("test")
	<-entered
	r.gw.scheduleReconcile("test")
	require.Eventually(t, func() bool {
		r.gw.mu.Lock()
		defer r.gw.mu.Unlock()
		return r.gw.rerun
	}, 20*time.Second, time.Millisecond)
	require.NoError(t, r.w.Stop())
	r.mw.mu.Lock()
	r.mw.started["repo"] = false
	r.mw.mu.Unlock()
	close(release)
	r.gw.reconcileTimerWG.Wait()

	require.Equal(t, int32(1), passes.Load())
	require.Equal(t, f.first, r.lastSHA())
}
