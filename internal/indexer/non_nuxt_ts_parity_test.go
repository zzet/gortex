package indexer

import (
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// reindexCountingSQLiteStore embeds *store_sqlite.Store so every optional
// SQLite capability stays promoted, and counts the re-keys that touch edges
// recorded in one watched file. Each override delegates straight to the
// embedded store, never to another method of the wrapper.
type reindexCountingSQLiteStore struct {
	*store_sqlite.Store
	watchFile string

	mu          sync.Mutex
	watched     int
	aliasInputs int
}

func (s *reindexCountingSQLiteStore) note(batch []graph.EdgeReindex) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, move := range batch {
		if move.Edge != nil && move.Edge.FilePath == s.watchFile {
			s.watched++
		}
	}
}

func (s *reindexCountingSQLiteStore) ReindexEdges(batch []graph.EdgeReindex) {
	s.note(batch)
	s.Store.ReindexEdges(batch)
}

func (s *reindexCountingSQLiteStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	s.note(batch)
	return s.Store.ReindexEdgesApplied(batch)
}

func (s *reindexCountingSQLiteStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	s.note(batch)
	return s.Store.ReindexEdgesTryApplied(batch, maxWait)
}

func (s *reindexCountingSQLiteStore) SetTSAliasInputs(repoPrefix string, payload map[string]string) error {
	s.mu.Lock()
	s.aliasInputs++
	s.mu.Unlock()
	return s.Store.SetTSAliasInputs(repoPrefix, payload)
}

func (s *reindexCountingSQLiteStore) counts() (watched, aliasInputs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.watched, s.aliasInputs
}

func newReindexCountingIndexer(t *testing.T, watchFile string) (*Indexer, *reindexCountingSQLiteStore) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "g.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	wrapped := &reindexCountingSQLiteStore{Store: store, watchFile: watchFile}
	var g graph.Store = wrapped
	_, ok := g.(graph.MutationReceiptStore)
	require.True(t, ok, "wrapper must keep graph.MutationReceiptStore")
	_, ok = g.(graph.RefFactsRebuilder)
	require.True(t, ok, "wrapper must keep graph.RefFactsRebuilder")
	_, ok = g.(aliasStateStore)
	require.True(t, ok, "wrapper must keep aliasStateStore")
	_, ok = g.(resolutionInputStore)
	require.True(t, ok, "wrapper must keep resolutionInputStore")
	_, ok = g.(interface{ JSModuleDependents(string) []*graph.Edge })
	require.True(t, ok, "wrapper must keep the JS module dependency index")

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Workers = 1
	return New(wrapped, reg, cfg, zap.NewNop()), wrapped
}

const (
	parityTSConfigBase = `{"compilerOptions":{"baseUrl":"."}}`
	parityTSConfig     = `{"extends":"./tsconfig.base.json","compilerOptions":{"paths":{"@/*":["src/*"]}}}`
	parityConsumer     = "import { Example, missing } from '@/provider'\n" +
		"export function Use(): number { missing(); return Example(); }\n"
	parityProviderBase = "export function Example(): number { return localA(); }\n" +
		"export function Caller(): number { return Example(); }\n" +
		"export function Other(x: number): number { return x; }\n" +
		"function localA(): number { return 1; }\n" +
		"function localB(): number { return 2; }\n"
)

// A non-Nuxt TypeScript save that keeps the provider's exports must not
// restub, park or re-resolve the importer: its import and call edges into
// the surviving export are carried, and only the edited file is resolved.
func TestNonNuxtTS_SurvivingExportEditHasZeroRestubAndOneFileScope(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "tsconfig.base.json"), parityTSConfigBase)
	writeFileMk(t, filepath.Join(root, "tsconfig.json"), parityTSConfig)
	provider := filepath.Join(root, "src", "provider.ts")
	writeFileMk(t, provider, parityProviderBase)
	writeFileMk(t, filepath.Join(root, "src", "consumer.ts"), parityConsumer)

	idx, store := newReindexCountingIndexer(t, "src/consumer.ts")
	_, err := idx.Index(root)
	require.NoError(t, err)
	g := idx.Graph()

	requireConsumerBound := func(step string) {
		t.Helper()
		var imports, calls int
		for _, e := range g.GetOutEdges("src/consumer.ts") {
			if e.Kind == graph.EdgeImports && e.To == "src/provider.ts::Example" {
				imports++
			}
		}
		for _, e := range g.GetOutEdges(fnNodeID(t, g, "src/consumer.ts", "Use")) {
			if e.Kind == graph.EdgeCalls && e.To == "src/provider.ts::Example" {
				calls++
				require.Equal(t, "src/provider", e.Meta[graph.JSBindingModuleMeta], step)
			}
		}
		require.Equal(t, 1, imports, "%s: consumer import of Example", step)
		require.Equal(t, 1, calls, "%s: consumer call of Example", step)
	}
	requireConsumerBound("initial")

	var hookMu sync.Mutex
	var resolveFiles []string
	reindexBeforeResolve := -1
	idx.incrementalCatchupHook = func(kind string, files []string) {
		if kind != "resolve" {
			return
		}
		hookMu.Lock()
		defer hookMu.Unlock()
		resolveFiles = append(resolveFiles, files...)
		if reindexBeforeResolve < 0 {
			reindexBeforeResolve, _ = store.counts()
		}
	}
	watchedBase, aliasBase := store.counts()

	const (
		exampleLine = "export function Example(): number { return localA(); }\n"
		callerLine  = "export function Caller(): number { return Example(); }\n"
		otherLine   = "export function Other(x: number): number { return x; }\n"
		helpers     = "function localA(): number { return 1; }\nfunction localB(): number { return 2; }\n"
	)
	edits := []struct {
		name    string
		content string
	}{
		{"body-only", "export function Example(): number { return localB(); }\n" + callerLine + otherLine + helpers},
		{"private helper", exampleLine + callerLine + otherLine + helpers + "function helper(): number { return localA(); }\n"},
		// bench/load's insert-after-anchor shape: a new export on line 2
		// pushes the intra-file caller and every other declaration down.
		{"insert marker export", exampleLine + "\nexport function GortexLoadMarkerA0S1(): number { return Example(); }\n" + callerLine + otherLine + helpers},
		{"replace unused export", exampleLine + "\nexport function GortexLoadMarkerA0S2(): number { return Example(); }\n" + callerLine + otherLine + helpers},
		{"unrelated signature", exampleLine + "\nexport function GortexLoadMarkerA0S2(): number { return Example(); }\n" + callerLine +
			"export function Other(x: number, y: string): number { return x + y.length; }\n" + helpers},
	}
	for _, edit := range edits {
		hookMu.Lock()
		resolveFiles, reindexBeforeResolve = nil, -1
		hookMu.Unlock()
		advanceMtimeWrite(t, provider, edit.content)
		res, err := idx.incrementalPointWatcherPath(root, provider)
		require.NoError(t, err, edit.name)
		require.Equal(t, 1, res.StaleFileCount, edit.name)
		require.Zero(t, res.DerivedInvalidation.InertFiles, edit.name)
		require.Zero(t, res.DerivedInvalidation.MetadataOnlyFiles, edit.name)

		watched, aliasInputs := store.counts()
		hookMu.Lock()
		gotResolve := appendUniqueSorted(nil, resolveFiles...)
		before := reindexBeforeResolve
		hookMu.Unlock()
		require.Equal(t, watchedBase, before, "%s: no consumer re-key before resolve", edit.name)
		require.Equal(t, watchedBase, watched, "%s: no consumer re-key at all", edit.name)
		require.Equal(t, []string{"src/provider.ts"}, gotResolve, "%s: resolve scope", edit.name)
		files := append([]string(nil), res.DerivedInvalidation.Files...)
		sort.Strings(files)
		require.Equal(t, []string{"src/provider.ts"}, files, "%s: derived scope", edit.name)
		_ = aliasInputs
		_ = aliasBase
		requireConsumerBound(edit.name)
		require.Equal(t, "src/provider.ts::Example", callTargetForName(t, g, "src/provider.ts", "Caller"), "%s: intra-file call", edit.name)
	}

	missingCallTarget := func() string {
		t.Helper()
		for _, e := range g.GetOutEdges(fnNodeID(t, g, "src/consumer.ts", "Use")) {
			if e.Kind == graph.EdgeCalls && e.To != "src/provider.ts::Example" {
				return e.To
			}
		}
		return ""
	}
	require.True(t, graph.IsUnresolvedTarget(missingCallTarget()), "missing() stays pending")

	// Adding the export the consumer is waiting for wakes and binds it.
	advanceMtimeWrite(t, provider, exampleLine+callerLine+otherLine+helpers+"export function missing(): void {}\n")
	_, err = idx.incrementalPointWatcherPath(root, provider)
	require.NoError(t, err)
	require.Equal(t, "src/provider.ts::missing", missingCallTarget())
	requireConsumerBound("add missing")

	// Removing the consumer's export parks its call back to the caller's spelling.
	advanceMtimeWrite(t, provider, callerLine+otherLine+helpers+"export function missing(): void {}\nfunction Example(): number { return 3; }\n")
	_, err = idx.incrementalPointWatcherPath(root, provider)
	require.NoError(t, err)
	var exampleCall string
	for _, e := range g.GetOutEdges(fnNodeID(t, g, "src/consumer.ts", "Use")) {
		if e.Kind == graph.EdgeCalls && e.To != "src/provider.ts::missing" {
			exampleCall = e.To
		}
	}
	require.Equal(t, "unresolved::Example", exampleCall, "unexported Example no longer binds")
}

// coldCallTarget indexes root from scratch and returns the call target of
// fn in file, the oracle an incremental save must match.
func coldCallTarget(t *testing.T, root, file, fn string) string {
	t.Helper()
	cold, _ := newSQLiteIndexer(t)
	_, err := cold.Index(root)
	require.NoError(t, err)
	return callTargetForName(t, cold.Graph(), file, fn)
}

// Exact export deltas must still re-bind every caller whose binding a module
// edit can move: forwarded locals, star-barrel shadows and conflicts, diamond
// barrels and CommonJS forwarders. Each step is checked against a cold index.
func TestExactBindingModuleEdits_BarrelStarAndForwardedLocal(t *testing.T) {
	type step struct{ file, content string }
	for _, tc := range []struct {
		name     string
		files    map[string]string
		consumer string
		steps    []step
	}{
		{
			name: "forwarded imported default",
			files: map[string]string{
				"impl.ts":   "export function alpha(){}\nexport function beta(){}\n",
				"barrel.ts": "import { alpha, beta } from './impl'\nexport default alpha\n",
			},
			consumer: "import d from './barrel'\nexport function run(){ return d() }\n",
			steps:    []step{{"barrel.ts", "import { alpha, beta } from './impl'\nexport default beta\n"}},
		},
		{
			name: "star barrel local shadow",
			files: map[string]string{
				"impl.ts":   "export function foo(){}\n",
				"barrel.ts": "export * from './impl'\n",
			},
			consumer: "import { foo } from './barrel'\nexport function run(){ return foo() }\n",
			steps:    []step{{"barrel.ts", "export * from './impl'\nexport function foo(){}\n"}},
		},
		{
			name: "dual star conflict and settle",
			files: map[string]string{
				"a.ts":   "export function foo(){}\n",
				"b.ts":   "export function other(){}\n",
				"mid.ts": "export * from './a'\nexport * from './b'\n",
			},
			consumer: "import { foo } from './mid'\nexport function run(){ return foo() }\n",
			steps: []step{
				{"b.ts", "export function other(){}\nexport function foo(){}\n"},
				{"b.ts", "export function other(){}\n"},
			},
		},
		{
			name: "diamond barrel",
			files: map[string]string{
				"impl.ts":  "export function foo(){}\nexport function keep(){}\n",
				"left.ts":  "export * from './impl'\n",
				"right.ts": "export * from './impl'\n",
				"top.ts":   "export * from './left'\nexport * from './right'\n",
			},
			consumer: "import { foo } from './top'\nexport function run(){ return foo() }\n",
			steps: []step{
				{"impl.ts", "function foo(){}\nexport function keep(){}\n"},
				{"impl.ts", "export function foo(){}\nexport function keep(){}\n"},
			},
		},
		{
			name: "commonjs forwarding barrel shadow",
			files: map[string]string{
				"impl.js":   "exports.foo = function foo(){}\n",
				"barrel.js": "module.exports = require('./impl')\n",
			},
			consumer: "const { foo } = require('./barrel')\nfunction run(){ return foo() }\nmodule.exports = { run }\n",
			steps:    []step{{"barrel.js", "module.exports = require('./impl')\nexports.foo = function foo(){}\n"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range tc.files {
				writeFileMk(t, filepath.Join(root, name), content)
			}
			consumer := "consumer.ts"
			if filepath.Ext(firstFileName(tc.files)) == ".js" {
				consumer = "consumer.js"
			}
			writeFileMk(t, filepath.Join(root, consumer), tc.consumer)
			idx, _ := newSQLiteIndexer(t)
			_, err := idx.Index(root)
			require.NoError(t, err)
			require.Equal(t, coldCallTarget(t, root, consumer, "run"), callTargetForName(t, idx.Graph(), consumer, "run"), "initial")
			for i, st := range tc.steps {
				changed := filepath.Join(root, st.file)
				advanceMtimeWrite(t, changed, st.content)
				_, err := idx.incrementalPointWatcherPath(root, changed)
				require.NoError(t, err)
				got := callTargetForName(t, idx.Graph(), consumer, "run")
				require.Equal(t, coldCallTarget(t, root, consumer, "run"), got, "step %d (%s)", i+1, st.file)
			}
		})
	}
}

func firstFileName(files map[string]string) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names[0]
}

// A Nuxt auto-import call left pending by a missing composable wakes only
// when the composable adds the export the generated list names.
func TestExactBindingModuleEdits_NuxtPendingWakesOnlyOnItsExport(t *testing.T) {
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, ".nuxt/imports.d.ts"), "export { useFoo } from '../composables/foo'\n")
	composable := filepath.Join(root, "composables", "foo.ts")
	writeFileMk(t, composable, "export function other(){}\n")
	writeFileMk(t, filepath.Join(root, "pages", "index.ts"), "export function run(){ return useFoo() }\n")
	idx, _ := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	page := "pages/index.ts"
	require.True(t, graph.IsUnresolvedTarget(callTargetForName(t, idx.Graph(), page, "run")))

	var resolved []string
	idx.incrementalCatchupHook = func(kind string, files []string) {
		if kind == "resolve" {
			resolved = append(resolved, files...)
		}
	}
	advanceMtimeWrite(t, composable, "export function other(){}\nexport function another(){}\n")
	_, err = idx.incrementalPointWatcherPath(root, composable)
	require.NoError(t, err)
	require.NotContains(t, resolved, page, "an unrelated export must not wake the page")
	require.True(t, graph.IsUnresolvedTarget(callTargetForName(t, idx.Graph(), page, "run")))

	resolved = nil
	advanceMtimeWrite(t, composable, "export function other(){}\nexport function useFoo(){}\n")
	_, err = idx.incrementalPointWatcherPath(root, composable)
	require.NoError(t, err)
	require.Contains(t, resolved, page)
	require.Equal(t, "composables/foo.ts::useFoo", callTargetForName(t, idx.Graph(), page, "run"))
}

// A forwarding module reparsed in the same mutation as the module it
// forwards has lost its bound forwarding edges until the catch-up. The
// untouched consumer behind it must still re-bind: within one chunk, across
// chunks, and on the non-deferred path.
func TestMultiFileBatch_ReparsedForwarderReachesUntouchedConsumer(t *testing.T) {
	type mutation func(idx *Indexer, root string, paths []string) error
	deferred := func(idx *Indexer, root string, paths []string) error {
		_, err := idx.IncrementalReindexPaths(root, paths)
		return err
	}
	nonDeferred := func(idx *Indexer, root string, paths []string) error {
		_, err := idx.incrementalReindexPathsMode(root, paths, incrementalPathMode{detectDeletions: true})
		return err
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		edits map[string]string
	}{
		{
			name: "dual star conflict",
			files: map[string]string{
				"a.ts":        "export function foo(){}\n",
				"b.ts":        "export function other(){}\n",
				"mid.ts":      "export * from './a'\nexport * from './b'\nfunction helper(){ return 1 }\n",
				"consumer.ts": "import { foo } from './mid'\nexport function run(){ return foo() }\n",
			},
			edits: map[string]string{
				"mid.ts": "export * from './a'\nexport * from './b'\nfunction helper(){ return 2 }\n",
				"b.ts":   "export function other(){}\nexport function foo(){}\n",
			},
		},
		{
			name: "directory barrel default repoint",
			files: map[string]string{
				"impl.ts":      "function alpha(){}\nfunction beta(){}\nexport default alpha\n",
				"dir/index.ts": "import d from '../impl'\nexport default d\nfunction helper(){ return 1 }\n",
				"consumer.ts":  "import d from './dir'\nexport function run(){ return d() }\n",
			},
			edits: map[string]string{
				"dir/index.ts": "import d from '../impl'\nexport default d\nfunction helper(){ return 2 }\n",
				"impl.ts":      "function alpha(){}\nfunction beta(){}\nexport default beta\n",
			},
		},
	} {
		for _, mode := range []struct {
			name    string
			run     mutation
			fillers int
		}{
			{"one chunk", deferred, 0},
			{"across chunks", deferred, incrementalBatchFiles + 4},
			{"non-deferred", nonDeferred, 0},
		} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				root := t.TempDir()
				for name, content := range tc.files {
					writeFileMk(t, filepath.Join(root, name), content)
				}
				var fillers []string
				for i := range mode.fillers {
					// Sorted before the edited files, so the forwarder and the
					// module it forwards land in different chunks.
					name := filepath.Join(root, "0fill", "f"+string(rune('a'+i/26))+string(rune('a'+i%26))+".ts")
					writeFileMk(t, name, "export const v = 1\n")
					fillers = append(fillers, name)
				}
				idx, _ := newSQLiteIndexer(t)
				_, err := idx.Index(root)
				require.NoError(t, err)
				require.Equal(t, coldCallTarget(t, root, "consumer.ts", "run"), callTargetForName(t, idx.Graph(), "consumer.ts", "run"), "initial")
				paths := append([]string(nil), fillers...)
				for _, f := range fillers {
					advanceMtimeWrite(t, f, "export const v = 2\n")
				}
				for name, content := range tc.edits {
					p := filepath.Join(root, name)
					advanceMtimeWrite(t, p, content)
					paths = append(paths, p)
				}
				sort.Strings(paths)
				require.NoError(t, mode.run(idx, root, paths))
				require.Equal(t, coldCallTarget(t, root, "consumer.ts", "run"), callTargetForName(t, idx.Graph(), "consumer.ts", "run"), "after edit")
			})
		}
	}
}
