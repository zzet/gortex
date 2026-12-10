package indexer

import (
	"path/filepath"
	"sort"
	"strings"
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
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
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
		require.Equal(t, aliasBase, aliasInputs, "%s: unchanged inputs are not rewritten", edit.name)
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
	return coldCallTargetCapped(t, root, file, fn, 0)
}

// coldCallTargetCapped is coldCallTarget under a MaxFileSize cap, which
// swaps an over-cap file for a synthetic skip node on both paths.
func coldCallTargetCapped(t *testing.T, root, file, fn string, maxFileSize int64) string {
	t.Helper()
	cold, _ := newSQLiteIndexer(t)
	cold.config.MaxFileSize = maxFileSize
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
		// fallback is the edited module the mixed mode routes through the
		// per-file fallback while its forwarder stages.
		fallback string
	}{
		{
			name:     "dual star conflict",
			fallback: "b.ts",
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
			name:     "directory barrel default repoint",
			fallback: "impl.ts",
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
			name     string
			run      mutation
			fillers  int
			fallback bool
		}{
			{"one chunk", deferred, 0, false},
			{"across chunks", deferred, incrementalBatchFiles + 4, false},
			{"non-deferred", nonDeferred, 0, false},
			{"fallback mixed", deferred, 0, true},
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
				const fallbackCap = 256
				var phases *observer.ObservedLogs
				if mode.fallback {
					// Only the padded module exceeds the cap, so the batch routes
					// it through indexFile while its forwarder stages. The
					// consumer must then match a capped cold index, which never
					// sees the module's exports.
					idx.config.MaxFileSize = fallbackCap
					var core zapcore.Core
					core, phases = observer.New(zapcore.InfoLevel)
					idx.logger = zap.New(core)
				}
				for name, content := range tc.edits {
					p := filepath.Join(root, name)
					if mode.fallback && name == tc.fallback {
						content = "// " + strings.Repeat("padding ", fallbackCap/8) + "\n" + content
					}
					advanceMtimeWrite(t, p, content)
					paths = append(paths, p)
				}
				sort.Strings(paths)
				require.NoError(t, mode.run(idx, root, paths))
				if mode.fallback {
					var fallbackFiles int64
					for _, entry := range phases.FilterMessage("indexer: reconcile phase complete").All() {
						if fields := entry.ContextMap(); fields["phase"] == "chunk_fallback_parse_apply" {
							fallbackFiles += fields["files"].(int64)
						}
					}
					require.Equal(t, int64(1), fallbackFiles, "the padded module took the fallback")
					// The fallback swaps the over-cap module for a skip node,
					// exactly as a capped cold index does.
					require.Equal(t, coldCallTargetCapped(t, root, "consumer.ts", "run", fallbackCap), callTargetForName(t, idx.Graph(), "consumer.ts", "run"), "after edit")
					return
				}
				require.Equal(t, coldCallTarget(t, root, "consumer.ts", "run"), callTargetForName(t, idx.Graph(), "consumer.ts", "run"), "after edit")
			})
		}
	}
}

// The scoped JS/TS reuse restores exact binds with their binding evidence,
// reuses same-file function calls, and never lets a bare call take the
// target of a same-named member or framework-routed call.
func TestExactBindingReuse_CaptureAndApplyScopes(t *testing.T) {
	const file = "src/consumer.ts"
	caller := &graph.Node{ID: file + "::run", Name: "run", Kind: graph.KindFunction, FilePath: file}
	nodesByID := map[string]*graph.Node{
		"src/lib.ts::alpha":       {ID: "src/lib.ts::alpha", Name: "alpha", Kind: graph.KindFunction, FilePath: "src/lib.ts"},
		"src/lib.ts::orig":        {ID: "src/lib.ts::orig", Name: "orig", Kind: graph.KindFunction, FilePath: "src/lib.ts"},
		"src/lib.ts::semantic":    {ID: "src/lib.ts::semantic", Name: "semantic", Kind: graph.KindFunction, FilePath: "src/lib.ts"},
		"src/other.ts::foo":       {ID: "src/other.ts::foo", Name: "foo", Kind: graph.KindMethod, FilePath: "src/other.ts"},
		"src/store.ts::login":     {ID: "src/store.ts::login", Name: "login", Kind: graph.KindMethod, FilePath: "src/store.ts"},
		file + "::Example":        {ID: file + "::Example", Name: "Example", Kind: graph.KindFunction, FilePath: file},
		file + "::dynHelper":      {ID: file + "::dynHelper", Name: "dynHelper", Kind: graph.KindVariable, FilePath: file},
		"src/auth.ts::loginOther": {ID: "src/auth.ts::loginOther", Name: "login", Kind: graph.KindFunction, FilePath: "src/auth.ts"},
	}
	exact := func(local, to, module, res string) *graph.Edge {
		meta := map[string]any{graph.JSBindingNameMeta: local, graph.JSBindingModuleMeta: module}
		if res != "" {
			meta["resolution"] = res
		}
		return &graph.Edge{From: caller.ID, To: to, Kind: graph.EdgeCalls, FilePath: file, Origin: graph.OriginASTResolved, Confidence: 0.9, Meta: meta}
	}
	prior := []*graph.Edge{
		exact("alpha", "src/lib.ts::alpha", "src/lib", "import_binding"),
		exact("aliased", "src/lib.ts::orig", "src/lib", "import_binding"),
		exact("semantic", "src/lib.ts::semantic", "src/lib", ""),
		// A pending import call and a resolved member call of the same name.
		{From: caller.ID, To: "unresolved::foo", Kind: graph.EdgeCalls, FilePath: file,
			Meta: map[string]any{graph.JSBindingNameMeta: "foo", graph.JSPendingBindingMeta: graph.JSPendingImport}},
		{From: caller.ID, To: "src/other.ts::foo", Kind: graph.EdgeCalls, FilePath: file, Origin: graph.OriginASTResolved},
		// A store-factory call keeps its binding name but not its binding.
		{From: caller.ID, To: "src/store.ts::login", Kind: graph.EdgeCalls, FilePath: file,
			Meta: map[string]any{graph.JSBindingNameMeta: "login", "via": "store-factory"}},
		{From: caller.ID, To: file + "::Example", Kind: graph.EdgeCalls, FilePath: file, Origin: graph.OriginASTResolved, Confidence: 0.9,
			Meta: map[string]any{graph.JSAmbientShadowMeta: graph.JSShadowModule}},
		{From: caller.ID, To: file + "::dynHelper", Kind: graph.EdgeCalls, FilePath: file,
			Meta: map[string]any{graph.JSAmbientShadowMeta: graph.JSShadowModule, "resolution": "value_callee"}},
	}
	reuse, _ := captureIncrementalStateFromView([]*graph.Node{caller}, map[string][]*graph.Edge{caller.ID: prior}, nodesByID)

	fresh := func(name string, meta map[string]any) *graph.Edge {
		return &graph.Edge{From: caller.ID, To: "unresolved::" + name, Kind: graph.EdgeCalls, FilePath: file, Meta: meta}
	}
	edges := map[string]*graph.Edge{
		"alpha":     fresh("alpha", nil),
		"aliased":   fresh("aliased", nil),
		"semantic":  fresh("semantic", nil),
		"foo":       fresh("foo", nil),
		"x.foo":     fresh("*.foo", nil),
		"login":     fresh("login", nil),
		"Example":   fresh("Example", map[string]any{graph.JSAmbientShadowMeta: graph.JSShadowModule}),
		"dynHelper": fresh("dynHelper", map[string]any{graph.JSAmbientShadowMeta: graph.JSShadowModule}),
	}
	list := make([]*graph.Edge, 0, len(edges))
	for _, e := range edges {
		list = append(list, e)
	}
	existing := make(map[string]struct{}, len(nodesByID))
	for id := range nodesByID {
		existing[id] = struct{}{}
	}
	applyResolvedOutEdgesFromView(list, reuse, existing)

	for local, to := range map[string]string{"alpha": "src/lib.ts::alpha", "aliased": "src/lib.ts::orig", "semantic": "src/lib.ts::semantic"} {
		e := edges[local]
		require.Equal(t, to, e.To, local)
		require.Equal(t, local, e.Meta[graph.JSBindingNameMeta], local)
		require.Equal(t, "src/lib", e.Meta[graph.JSBindingModuleMeta], local)
	}
	require.Equal(t, "import_binding", edges["alpha"].Meta["resolution"])
	require.Nil(t, edges["semantic"].Meta["resolution"], "a semantic rebind keeps no resolver tag")
	require.Equal(t, "unresolved::foo", edges["foo"].To, "a pending import call never takes the member call's target")
	require.Equal(t, "src/other.ts::foo", edges["x.foo"].To, "the member call keeps its own reuse")
	require.Equal(t, "unresolved::login", edges["login"].To, "a bare call never takes a store-factory target")
	require.Equal(t, file+"::Example", edges["Example"].To, "a same-file function call is reused")
	require.Equal(t, graph.JSShadowModule, edges["Example"].Meta[graph.JSAmbientShadowMeta])
	require.Equal(t, "unresolved::dynHelper", edges["dynHelper"].To, "a value callee keeps the resolver's value_callee pass")

	// Builtin pruning poisons a scoped key instead of exposing the plain key.
	scoped := map[reuseKey]*reuseVal{
		{from: caller.ID, kind: graph.EdgeCalls, name: "len", jsScope: jsScopeExact}: {to: "builtin::len"},
		{from: caller.ID, kind: graph.EdgeCalls, name: "len"}:                        {to: "builtin::len"},
	}
	pruneBuiltinReuse(scoped)
	v, ok := scoped[reuseKey{from: caller.ID, kind: graph.EdgeCalls, name: "len", jsScope: jsScopeExact}]
	require.True(t, ok)
	require.Nil(t, v)
	_, ok = scoped[reuseKey{from: caller.ID, kind: graph.EdgeCalls, name: "len"}]
	require.False(t, ok)
}

// Saves of the calling file reuse exact and same-file binds only while the
// declarations and imports they depend on are unchanged. Each step must
// match a cold index, on the batch and the single-file paths.
func TestExactBindingReuse_ScopeChangesRebind(t *testing.T) {
	const lib = "export function alpha(){}\nexport function orig(){}\nexport function bar(){}\n"
	const other = "export class Other { alpha(){} bar(){} }\n"
	for _, tc := range []struct {
		name, initial string
		steps         []string
	}{
		{
			name:    "unrelated edit then local shadow",
			initial: "import { alpha, orig as aliased } from './lib'\nexport function Example(){}\nexport function run(){ alpha(); aliased(); Example() }\nexport function other(){ return 1 }\n",
			steps: []string{
				"import { alpha, orig as aliased } from './lib'\nexport function Example(){}\nexport function run(){ alpha(); aliased(); Example() }\nexport function other(){ return 2 }\n",
				"import { alpha, orig as aliased } from './lib'\nexport function Example(){}\nexport function run(){ alpha(); aliased(); Example() }\nexport function other(){ return 2 }\nfunction alpha(){}\n",
			},
		},
		{
			name:    "same-file kind swap",
			initial: "export function run(){ return Example() }\nexport function Example(){}\n",
			steps:   []string{"export function run(){ return Example() }\nexport type Example = number\n"},
		},
		{
			name:    "import repointed",
			initial: "import { alpha } from './lib'\nexport function run(){ return alpha() }\n",
			steps:   []string{"import { orig as alpha } from './lib'\nexport function run(){ return alpha() }\n"},
		},
		{
			name:    "bare call added beside member call",
			initial: "import { bar } from './lib'\nimport { Other } from './other'\nexport function run(x: any){ x.bar() }\n",
			steps:   []string{"import { bar } from './lib'\nimport { Other } from './other'\nexport function run(x: any){ x.bar(); bar() }\n"},
		},
	} {
		for _, path := range []string{"batch", "indexFile"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				root := t.TempDir()
				writeFileMk(t, filepath.Join(root, "lib.ts"), lib)
				writeFileMk(t, filepath.Join(root, "other.ts"), other)
				consumer := filepath.Join(root, "consumer.ts")
				writeFileMk(t, consumer, tc.initial)
				idx, _ := newSQLiteIndexer(t)
				_, err := idx.Index(root)
				require.NoError(t, err)
				for i, content := range tc.steps {
					advanceMtimeWrite(t, consumer, content)
					if path == "batch" {
						_, err = idx.incrementalPointWatcherPath(root, consumer)
					} else {
						// The single-file replacement path the batch falls back to.
						err = idx.indexFile(consumer, true, nil)
					}
					require.NoError(t, err)
					cold, _ := newSQLiteIndexer(t)
					_, err = cold.Index(root)
					require.NoError(t, err)
					require.ElementsMatch(t, callTargetsOf(t, cold.Graph(), "consumer.ts", "run"), callTargetsOf(t, idx.Graph(), "consumer.ts", "run"), "step %d", i+1)
				}
			})
		}
	}
}

// callTargetsOf lists fn's call targets with their binding evidence.
func callTargetsOf(t *testing.T, g graph.Store, file, fn string) []string {
	t.Helper()
	var out []string
	for _, e := range g.GetOutEdges(fnNodeID(t, g, file, fn)) {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		out = append(out, e.To+"|"+stringMeta(e.Meta, graph.JSBindingNameMeta)+"|"+stringMeta(e.Meta, graph.JSBindingModuleMeta)+"|"+stringMeta(e.Meta, "resolution"))
	}
	sort.Strings(out)
	return out
}

// A consumer edited in the same batch as a provider whose exports change
// must not reuse an exact bind that export change undid.
func TestMultiFileBatch_EditedConsumerAndExportChange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		edits map[string]string
	}{
		{
			name: "unexport behind a reparsed barrel",
			files: map[string]string{
				"impl.ts":     "export function foo(){}\n",
				"mid.ts":      "export * from './impl'\nfunction helper(){ return 1 }\n",
				"consumer.ts": "import { foo } from './mid'\nexport function run(){ return foo() }\nexport function tail(){ return 1 }\n",
			},
			edits: map[string]string{
				"impl.ts":     "function foo(){}\n",
				"mid.ts":      "export * from './impl'\nfunction helper(){ return 2 }\n",
				"consumer.ts": "import { foo } from './mid'\nexport function run(){ return foo() }\nexport function tail(){ return 2 }\n",
			},
		},
		{
			name: "aliased barrel repoint beside a member call",
			files: map[string]string{
				"impl.ts":     "export function alpha(){}\nexport function beta(){}\n",
				"barrel.ts":   "export { alpha as target } from './impl'\n",
				"other.ts":    "export class O { alpha(){} }\n",
				"consumer.ts": "import { target as alpha } from './barrel'\nexport function run(obj: any){ obj.alpha(); alpha(); }\nexport function tail(){ return 1 }\n",
			},
			edits: map[string]string{
				"barrel.ts":   "export { beta as target } from './impl'\n",
				"consumer.ts": "import { target as alpha } from './barrel'\nexport function run(obj: any){ obj.alpha(); alpha(); }\nexport function tail(){ return 2 }\n",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range tc.files {
				writeFileMk(t, filepath.Join(root, name), content)
			}
			idx, _ := newSQLiteIndexer(t)
			_, err := idx.Index(root)
			require.NoError(t, err)
			var paths []string
			for name, content := range tc.edits {
				p := filepath.Join(root, name)
				advanceMtimeWrite(t, p, content)
				paths = append(paths, p)
			}
			sort.Strings(paths)
			_, err = idx.IncrementalReindexPaths(root, paths)
			require.NoError(t, err)
			cold, _ := newSQLiteIndexer(t)
			_, err = cold.Index(root)
			require.NoError(t, err)
			require.ElementsMatch(t, callTargetsOf(t, cold.Graph(), "consumer.ts", "run"), callTargetsOf(t, idx.Graph(), "consumer.ts", "run"))
		})
	}
}
