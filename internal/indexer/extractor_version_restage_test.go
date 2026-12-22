//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/merkle"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// beforeParameterEvidence writes the previous extractor output for the same
// bytes the current extractor will see on restart. In the one-line Java class
// the old line-based lookup attributed implements to its first method.
type beforeParameterEvidence struct{ parser.Extractor }

func (e beforeParameterEvidence) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	r, err := e.Extractor.Extract(path, src)
	if err != nil {
		return nil, err
	}
	for _, n := range r.Nodes {
		delete(n.Meta, graph.MetaFileScopeType)
		delete(n.Meta, graph.MetaGoPackage)
		if n.Kind == graph.KindParam {
			delete(n.Meta, graph.MetaParamTypeRefs)
			delete(n.Meta, graph.MetaParamTypeImport)
			delete(n.Meta, "optional")
		}
	}
	for _, edge := range r.Edges {
		if edge.Meta["ref_context"] == "inherit" {
			edge.From += ".save"
		}
	}
	return r, nil
}

func TestReconcileRestoresParameterEvidence(t *testing.T) {
	oldVersions := map[string]int{
		"go": 14, "python": 6, "java": 2, "typescript": 14, "vue": 3, "svelte": 2, "astro": 2,
	}
	files := map[string]string{
		"model.go": `package local
import "net/http"
type Request struct{}
func Remote(req *http.Request) {}
`,
		"model.py": `import vendor
class PyItem:
    pass

def remote(value: vendor.PyItem):
    pass
`,
		"Users.java": `interface Policy {}
class Controller implements Policy { public void save(User value) {} }
class User {}
`,
		"model.ts": "interface Patch {}\nfunction update(value?: Partial<Patch>) {}\n",
		"V.vue": `<script lang="ts">
interface VueItem {}
function editVue(value?: VueItem[]) {}
</script>`,
		"S.svelte": `<script lang="ts">
interface SvelteItem {}
function editSvelte(value?: SvelteItem[]) {}
</script>`,
		"A.astro":      "---\ninterface AstroItem {}\nfunction editAstro(value?: AstroItem[]) {}\n---\n",
		"unchanged.js": "export function unchanged() {}\n",
	}
	current, old := parser.NewRegistry(), parser.NewRegistry()
	for _, e := range []parser.Extractor{
		languages.NewGoExtractor(), languages.NewPythonExtractor(), languages.NewJavaExtractor(),
		languages.NewTypeScriptExtractor(), languages.NewVueExtractor(), languages.NewSvelteExtractor(),
		languages.NewAstroExtractor(), languages.NewJavaScriptExtractor(),
	} {
		current.Register(e)
		if _, changed := oldVersions[e.Language()]; changed {
			e = beforeParameterEvidence{e}
		}
		old.Register(e)
	}
	type evidence struct {
		refs, imported, optional, goPackage any
		owner                               string
	}
	params := func(t *testing.T, store *store_sqlite.Store) map[string]evidence {
		t.Helper()
		out := make(map[string]evidence)
		for file := range files {
			for _, n := range store.GetFileNodes("fixture/" + file) {
				if n.Kind != graph.KindParam {
					continue
				}
				var owners []string
				for _, e := range store.GetOutEdges(n.ID) {
					if e.Kind == graph.EdgeParamOf {
						owners = append(owners, e.To)
					}
				}
				require.Len(t, owners, 1, n.ID)
				require.NotContains(t, out, file, "fixture should have one parameter per affected file")
				out[file] = evidence{n.Meta[graph.MetaParamTypeRefs], n.Meta[graph.MetaParamTypeImport], n.Meta["optional"], n.Meta[graph.MetaGoPackage], owners[0]}
			}
		}
		return out
	}
	inheritance := func(store *store_sqlite.Store) []string {
		var owners []string
		for _, e := range store.GetInEdges("fixture/Users.java::Policy") {
			if e.Kind == graph.EdgeReferences {
				owners = append(owners, e.From)
			}
		}
		return owners
	}
	index := func(t *testing.T, registry *parser.Registry) (*store_sqlite.Store, *MultiIndexer, config.RepoEntry, *config.ConfigManager) {
		t.Helper()
		entry := config.RepoEntry{Path: t.TempDir(), Name: "fixture"}
		for file, body := range files {
			writeFile(t, filepath.Join(entry.Path, file), body)
		}
		cm := newTestConfigManager(t)
		cm.Global().ReplaceRepos([]config.RepoEntry{entry})
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		idx := NewMultiIndexer(store, registry, search.NewNull(), cm, zap.NewNop())
		_, err = idx.IndexAll()
		require.NoError(t, err)
		return store, idx, entry, cm
	}
	clean, _, _, _ := index(t, current)
	want := params(t, clean)
	require.Len(t, want, len(oldVersions))
	require.Equal(t, "net/http", want["model.go"].imported)
	require.Equal(t, "local", want["model.go"].goPackage)
	require.Equal(t, map[string]any{"PyItem": false}, want["model.py"].refs)
	require.Equal(t, map[string]any{"User": true}, want["Users.java"].refs)
	for file, name := range map[string]string{"model.ts": "Patch", "V.vue": "VueItem", "S.svelte": "SvelteItem", "A.astro": "AstroItem"} {
		require.Equal(t, true, want[file].optional, file)
		require.Equal(t, map[string]any{name: true}, want[file].refs, file)
	}
	require.Equal(t, []string{"fixture/Users.java::Controller"}, inheritance(clean))
	seeds := []string{"fixture/model.go::Request", "fixture/model.py::PyItem", "fixture/Users.java::User", "fixture/model.ts::Patch"}
	impact := analysis.AnalyzeImpactContext(t.Context(), clean, seeds, nil, nil)
	require.Equal(t, 2, impact.ScoredTotal(), impact.Summary)
	require.Zero(t, impact.InferredCount, impact.Summary)

	for _, mode := range []string{"0", "1"} {
		t.Run("merkle="+mode, func(t *testing.T) {
			t.Setenv("GORTEX_MERKLE", mode)
			store, seed, entry, cm := index(t, old)
			prior := seed.FileMtimes(entry.Name)
			require.NotNil(t, store.GetNode("fixture/unchanged.js::unchanged"))
			before := params(t, store)
			require.Len(t, before, len(want))
			for file, fresh := range want {
				require.NotEqual(t, fresh, before[file], file)
			}
			require.Equal(t, []string{"fixture/Users.java::Controller.save"}, inheritance(store))
			legacy := analysis.AnalyzeImpactContext(t.Context(), store, seeds, nil, nil)
			require.Positive(t, legacy.InferredCount, legacy.Summary)
			state, found, err := store.GetRepoIndexState(entry.Name)
			require.NoError(t, err)
			require.True(t, found)
			state.ExtractorVersions = snapshotJSON(t, oldVersions)
			if mode == "1" {
				path := merkleTreeFile(entry.Path)
				baseline, err := merkle.Load(path)
				require.NoError(t, err)
				tree := merkle.Build(entry.Path, slices.Collect(maps.Keys(files)), baseline, func(rel string) string {
					lang := ExtractorLangForFile(rel)
					if v, ok := oldVersions[lang]; ok {
						policy, _, _ := strings.Cut(merkleSaltFor(rel), "|")
						return policy + "|" + lang + "@" + strconv.Itoa(v)
					}
					return merkleSaltFor(rel)
				})
				require.NoError(t, tree.Save(path))
				state.WorkspaceFP = tree.Root
			}
			require.NoError(t, store.SetRepoIndexState(state))
			restart := func() *MultiIndexer {
				return NewMultiIndexer(store, current, search.NewNull(), cm, zap.NewNop())
			}
			warm := restart()
			result, err := warm.ReconcileRepoCtx(t.Context(), entry, prior)
			require.NoError(t, err)
			require.False(t, result.FullRetrack)
			require.Equal(t, len(oldVersions), result.StaleFileCount, "unchanged JavaScript must not be re-extracted")
			require.Equal(t, want, params(t, store))
			require.Equal(t, inheritance(clean), inheritance(store))
			got := analysis.AnalyzeImpactContext(t.Context(), store, seeds, nil, nil)
			require.Equal(t, impact.ByDepth, got.ByDepth)
			require.Equal(t, impact.Summary, got.Summary)
			state, found, err = store.GetRepoIndexState(entry.Name)
			require.NoError(t, err)
			require.True(t, found)
			require.Empty(t, ExtractorVersionStaleLangs(state.ExtractorVersions))
			again, err := restart().ReconcileRepoCtx(t.Context(), entry, warm.FileMtimes(entry.Name))
			require.NoError(t, err)
			require.False(t, again.FullRetrack)
			require.Zero(t, again.StaleFileCount)
		})
	}
}

// Seed the type-only payload produced by v2 for an exported C++ class.
type preExportMacroCpp struct{ parser.Extractor }

func (e preExportMacroCpp) Extract(path string, _ []byte) (*parser.ExtractionResult, error) {
	return e.Extractor.Extract(path, []byte("class MYGAME_API;"))
}

func TestReconcileRestoresExportedCppHeaderOwnership(t *testing.T) {
	t.Setenv("GORTEX_MERKLE", "0")
	root := t.TempDir()
	cppPaths := []string{"Exported.h", "Exported.hpp", "Source.C", "Header.H"}
	for _, header := range cppPaths {
		writeFile(t, filepath.Join(root, header), "class MYGAME_API Widget : public Base { public: int value() { return 1; } };\n")
	}
	writeFile(t, filepath.Join(root, "plain.c"), "int plain(void) { return 1; }\n")
	entry := config.RepoEntry{Path: root, Name: "fixture"}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	reg := parser.NewRegistry()
	reg.Register(languages.NewCExtractor())
	cpp := languages.NewCppExtractor()
	reg.Register(preExportMacroCpp{cpp})
	seed := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = seed.IndexAll()
	require.NoError(t, err)
	prior := seed.GetIndexer(entry.Name).FileMtimes()
	for _, header := range cppPaths {
		require.NotNil(t, store.GetNode("fixture/"+header+"::MYGAME_API"))
		require.Nil(t, store.GetNode("fixture/"+header+"::Widget"))
		require.Nil(t, store.GetNode("fixture/"+header+"::Widget.value"))
	}
	state, found, err := store.GetRepoIndexState(entry.Name)
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"cpp": 2})
	require.NoError(t, store.SetRepoIndexState(state))

	reg.Register(cpp)
	restarted := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	result, err := restarted.ReconcileRepoCtx(t.Context(), entry, prior)
	require.NoError(t, err)
	require.Equal(t, len(cppPaths), result.StaleFileCount)
	for _, header := range cppPaths {
		id := "fixture/" + header + "::Widget"
		require.Nil(t, store.GetNode("fixture/"+header+"::MYGAME_API"))
		require.NotNil(t, store.GetNode(id))
		require.NotNil(t, store.GetNode(id+".value"))
		var owners []string
		for _, edge := range store.GetOutEdges(id + ".value") {
			if edge.Kind == graph.EdgeMemberOf {
				owners = append(owners, edge.To)
			}
		}
		require.Equal(t, []string{id}, owners)
	}
	again, err := restarted.ReconcileRepoCtx(t.Context(), entry, prior)
	require.NoError(t, err)
	require.Nil(t, again)
}

type restageFixtureExtractor struct {
	parser.Extractor
	fail bool
	name string
}

func (e *restageFixtureExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	if filepath.Base(path) == "failed.go" {
		if e.fail {
			return nil, errors.New("synthetic permanent parse failure")
		}
		src = []byte(strings.ReplaceAll(string(src), "Keep", e.name))
	}
	return e.Extractor.Extract(path, src)
}

func TestExtractorRestageParseFailureRecoveryReplacesOldExtraction(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"good.go", "also_good.go", "failed.go"} {
		writeFile(t, filepath.Join(root, name), "package fixture\nfunc Keep() {}\n")
	}
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "fixture.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	extractor := &restageFixtureExtractor{Extractor: languages.NewGoExtractor(), name: "OldExtraction"}
	reg := parser.NewRegistry()
	reg.Register(extractor)
	idx := New(store, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.SetRepoPrefix("fixture")
	_, err = idx.Index(root)
	require.NoError(t, err)
	require.NotNil(t, store.GetNode("fixture/failed.go::OldExtraction"))
	baselineStats := store.RepoStats()
	baselineNodes, baselineEdges := len(store.AllNodes()), len(store.AllEdges())
	assertCounts := func() {
		t.Helper()
		require.Len(t, store.AllNodes(), baselineNodes, "reconciliation must not inflate or discard nodes")
		require.Len(t, store.AllEdges(), baselineEdges, "reconciliation must not inflate or discard edges")
		require.Equal(t, baselineStats, store.RepoStats(), "authoritative repository aggregates must remain stable")
	}
	state, found, err := store.GetRepoIndexState("fixture")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"go": extractorVersionForLang("go") - 1})
	require.NoError(t, store.SetRepoIndexState(state))
	extractor.fail, extractor.name = true, "NewExtraction"
	for pass, want := range []int{3, 1, 1} {
		result, err := idx.IncrementalReindexPaths(root, nil)
		require.NoError(t, err)
		require.Equal(t, want, result.StaleFileCount, "pass %d", pass)
		require.Len(t, result.FailedFiles, 1)
		require.NotNil(t, store.GetNode("fixture/failed.go::OldExtraction"))
		assertCounts()
	}
	extractor.fail = false
	result, err := idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount)
	require.Empty(t, result.FailedFiles)
	require.Empty(t, LoadFileIndexFailures(store, "fixture"))
	require.Nil(t, store.GetNode("fixture/failed.go::OldExtraction"))
	require.NotNil(t, store.GetNode("fixture/failed.go::NewExtraction"))
	assertCounts()
}

type restageFailureLedgerStore struct {
	*graph.Graph
	readErr, writeErr error
	state             graph.RepoIndexState
	found             bool
}

func (s *restageFailureLedgerStore) GetRepoIndexState(string) (graph.RepoIndexState, bool, error) {
	return s.state, s.found, nil
}

func (s *restageFailureLedgerStore) SetRepoIndexState(state graph.RepoIndexState) error {
	s.state, s.found = state, true
	return nil
}

func (s *restageFailureLedgerStore) FileIndexFailuresForRepo(repo string) ([]graph.FileIndexFailure, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.Graph.FileIndexFailuresForRepo(repo)
}

func (s *restageFailureLedgerStore) ReplaceFileIndexFailures(repo string, rows []graph.FileIndexFailure) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	return s.Graph.ReplaceFileIndexFailures(repo, rows)
}

func TestExtractorRestageRequiresPersistedFailureCoverage(t *testing.T) {
	for _, mode := range []string{"persisted", "missing", "read_error", "write_error", "no_capability"} {
		t.Run(mode, func(t *testing.T) {
			store := &restageFailureLedgerStore{Graph: graph.New()}
			var g graph.Store = store
			if mode == "no_capability" {
				g = struct{ graph.Store }{store}
			}
			idx := newContentSourceIndexer(t, g)
			idx.SetRootPath(t.TempDir())
			idx.SetRepoPrefix("fixture")
			path := filepath.Join(idx.rootPath, "failed.go")
			if mode != "missing" {
				idx.noteFileIndexFailure(path, errors.New("synthetic parse failure"))
			}
			if mode == "read_error" {
				store.readErr = errors.New("ledger read unavailable")
			}
			if mode == "write_error" {
				store.writeErr = errors.New("ledger write unavailable")
			}
			require.Equal(t, mode == "persisted", idx.failedFilesSafelyRetryable([]string{path}))
		})
	}
}

func TestExtractorRestageUnavailableLedgerKeepsVersionsStale(t *testing.T) {
	for _, mode := range []string{"read_error", "write_error", "no_capability"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range []string{"good.go", "failed.go"} {
				writeFile(t, filepath.Join(root, name), "package fixture\nfunc Keep() {}\n")
			}
			store := &restageFailureLedgerStore{Graph: graph.New()}
			var g graph.Store = store
			if mode == "no_capability" {
				g = &indexStateStore{Store: store}
			}
			idx := newContentSourceIndexer(t, g)
			idx.SetRepoPrefix("fixture")
			_, err := idx.Index(root)
			require.NoError(t, err)
			reader := g.(graph.RepoIndexStateReader)
			writer := g.(graph.RepoIndexStateWriter)
			state, found, err := reader.GetRepoIndexState("fixture")
			require.NoError(t, err)
			require.True(t, found)
			state.ExtractorVersions = snapshotJSON(t, map[string]int{"go": extractorVersionForLang("go") - 1})
			require.NoError(t, writer.SetRepoIndexState(state))
			fs, err := source.NewFilesystemSource(root)
			require.NoError(t, err)
			t.Cleanup(func() { _ = fs.Close() })
			idx.SetContentSource(&failingIndexSource{ContentSource: fs, opens: map[string]int{}, errs: map[string][]error{"failed.go": {syscall.EACCES}}})
			switch mode {
			case "read_error":
				store.readErr = errors.New("ledger unavailable")
			case "write_error":
				store.writeErr = errors.New("ledger unavailable")
			}
			for range 2 {
				result, err := idx.IncrementalReindexPaths(root, nil)
				require.NoError(t, err)
				require.Len(t, result.FailedFiles, 1)
				require.Equal(t, 2, result.StaleFileCount)
				stored, _, err := reader.GetRepoIndexState("fixture")
				require.NoError(t, err)
				require.Equal(t, state.ExtractorVersions, stored.ExtractorVersions)
			}
		})
	}
}

func TestExtractorRestageLedgeredFailureDoesNotRestageSuccessfulFiles(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"good.go", "also_good.go", "failed.go"} {
		writeFile(t, filepath.Join(root, name), "package fixture\nfunc Keep() {}\n")
	}
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "fixture.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	idx := newContentSourceIndexer(t, store)
	idx.SetRepoPrefix("fixture")
	_, err = idx.Index(root)
	require.NoError(t, err)
	state, found, err := store.GetRepoIndexState("fixture")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"go": extractorVersionForLang("go") - 1})
	require.NoError(t, store.SetRepoIndexState(state))
	fs, err := source.NewFilesystemSource(root)
	require.NoError(t, err)
	t.Cleanup(func() { _ = fs.Close() })
	failing := &failingIndexSource{ContentSource: fs, opens: map[string]int{}, errs: map[string][]error{
		"failed.go": {syscall.EACCES},
	}}
	idx.SetContentSource(failing)
	first, err := idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)
	require.Equal(t, 3, first.StaleFileCount)
	require.Len(t, first.FailedFiles, 1)
	require.Len(t, LoadFileIndexFailures(store, "fixture"), 1)
	second, err := idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)
	require.Equal(t, 1, second.StaleFileCount, "only the ledgered failure must retry")
	state, _, err = store.GetRepoIndexState("fixture")
	require.NoError(t, err)
	require.Empty(t, ExtractorVersionStaleLangs(state.ExtractorVersions))
	idx.SetContentSource(fs)
	recovered, err := idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)
	require.Equal(t, 1, recovered.StaleFileCount)
	require.Empty(t, recovered.FailedFiles)
	require.Empty(t, LoadFileIndexFailures(store, "fixture"))
	clean, err := idx.IncrementalReindexPaths(root, nil)
	require.NoError(t, err)
	require.Zero(t, clean.StaleFileCount)
}

// R6 (PR #432 review): the extractor version is mixed into the Merkle
// leaf salt, so under Merkle change detection a bump restages the
// language's files on its own. The mtime ledger knows nothing of
// versions — a non-Merkle store upgraded to a binary with a bumped
// extractor kept serving the OLD extraction of mtime-unchanged files
// forever. A full-tree pass must count those files stale and, once the
// restage lands, re-stamp the stored versions so it happens only once.

func TestIncrementalReindex_NonMerkleExtractorBumpRestagesLanguage(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "W.cs"), csVisCrate)

	store := &indexStateStore{Store: graph.New()}
	reg := parser.NewRegistry()
	reg.Register(languages.NewCSharpExtractor())
	idx := New(store, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)

	// Simulate the upgrade: the stored row predates the current csharp
	// extractor version. File content and mtimes are untouched.
	stale, _ := json.Marshal(map[string]int{
		postExtractionPolicySnapshotKey: postExtractionPolicyVersion,
		"csharp":                        extractorVersionForLang("csharp") - 1,
	})
	store.st = graph.RepoIndexState{ExtractorVersions: string(stale)}
	store.found = true

	res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.StaleFileCount, 1,
		"a version-stale language's files must restage on a full-tree pass even with unchanged mtimes")

	var restamped map[string]int
	require.NoError(t, json.Unmarshal([]byte(store.st.ExtractorVersions), &restamped))
	assert.Equal(t, extractorVersionForLang("csharp"), restamped["csharp"],
		"a clean restage must re-stamp the stored versions so it does not repeat forever")

	res, err = idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	assert.Zero(t, res.StaleFileCount,
		"after the re-stamp an unchanged tree must be a no-op again")
}

// lastTypeWins gives every call the type an older Go extractor gave it: the
// one of the file's last variable of that name.
type lastTypeWins struct{ parser.Extractor }

func (e lastTypeWins) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	r, err := e.Extractor.Extract(path, src)
	if err != nil {
		return nil, err
	}
	for _, edge := range r.Edges {
		if edge.Kind == graph.EdgeCalls && edge.To == "unresolved::*.Run" {
			edge.Meta["receiver_type"] = "Beta"
		}
	}
	return r, nil
}

// A store indexed before receivers followed Go's scopes binds some calls to
// another type's method. The version bump re-binds them without an edit.
func TestIncrementalReindexRebindsGoReceiversAfterUpgrade(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "p.go"), `package p
type Alpha struct{}
func (*Alpha) Run() {}
type Beta struct{}
func (*Beta) Run() {}
func a() { s := &Alpha{}; s.Run() }
func b() { s := &Beta{}; s.Run() }
type Gamma struct{ external.Runner }
func c(g *Gamma) { g.Run() }
`)
	store := &indexStateStore{Store: graph.New()}
	callees := func() map[string]string {
		out := map[string]string{}
		for _, from := range []string{"p.go::a", "p.go::b", "p.go::c"} {
			for _, e := range store.GetOutEdges(from) {
				if e.Kind == graph.EdgeCalls {
					out[from] = e.To
				}
			}
		}
		return out
	}
	index := func(ex parser.Extractor) *Indexer {
		reg := parser.NewRegistry()
		reg.Register(ex)
		return New(store, reg, config.Default().Index, zap.NewNop())
	}
	old := index(lastTypeWins{languages.NewGoExtractor()})
	_, err := old.Index(dir)
	require.NoError(t, err)
	// A call whose receiver type was right, bound to another type's method.
	for _, e := range store.GetOutEdges("p.go::c") {
		if e.Kind == graph.EdgeCalls {
			from := e.To
			e.To, e.Origin = "p.go::Beta.Run", graph.OriginASTInferred
			store.ReindexEdges([]graph.EdgeReindex{{Edge: e, OldTo: from}})
		}
	}
	require.Equal(t, map[string]string{"p.go::a": "p.go::Beta.Run", "p.go::b": "p.go::Beta.Run", "p.go::c": "p.go::Beta.Run"}, callees())
	state, found, err := store.GetRepoIndexState("")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"go": 15})
	require.NoError(t, store.SetRepoIndexState(state))

	upgraded := index(languages.NewGoExtractor())
	upgraded.SetFileMtimes(old.FileMtimes())
	result, err := upgraded.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.StaleFileCount)
	require.Equal(t, map[string]string{"p.go::a": "p.go::Alpha.Run", "p.go::b": "p.go::Beta.Run", "p.go::c": "unresolved::*.Run"}, callees())
}

// TestIncrementalReindex_NonMerkleVersionCurrentNoRestage: a stored row
// at the current versions must not trigger any restage.
func TestIncrementalReindex_NonMerkleVersionCurrentNoRestage(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "W.cs"), csVisCrate)

	store := &indexStateStore{Store: graph.New()}
	reg := parser.NewRegistry()
	reg.Register(languages.NewCSharpExtractor())
	idx := New(store, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)

	current, _ := json.Marshal(map[string]int{
		postExtractionPolicySnapshotKey: postExtractionPolicyVersion,
		"csharp":                        extractorVersionForLang("csharp"),
	})
	store.st = graph.RepoIndexState{ExtractorVersions: string(current)}
	store.found = true

	res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	assert.Zero(t, res.StaleFileCount,
		"current extractor versions with unchanged mtimes must stay a no-op")
	if !strings.Contains(store.st.ExtractorVersions, "csharp") {
		t.Fatalf("stored row lost: %q", store.st.ExtractorVersions)
	}
}

func TestIncrementalReindex_NonMerkleAdmissionPolicyUpgradeRestoresPersistedORMFacts(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "model.go"), "package model\n\ntype User struct {\n\tID int `gorm:\"primaryKey\"`\n}\n")

	dbPath := filepath.Join(t.TempDir(), "warm.sqlite")
	store1, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	store1Closed := false
	t.Cleanup(func() {
		if !store1Closed {
			_ = store1.Close()
		}
	})

	const repoPrefix = "warm"
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := New(store1, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRepoPrefix(repoPrefix)
	idx.SetRootPath(root)
	_, err = idx.IndexCtx(testCtx(), root)
	require.NoError(t, err)

	graphPath := idx.prefixPath("model.go")
	nodes, edges := store1.GetFileSubGraph(graphPath)
	hasTable, hasModelEdge := persistedORMFacts(nodes, edges)
	require.True(t, hasTable, "fixture must initially emit an ORM table")
	require.True(t, hasModelEdge, "fixture must initially emit models_table")

	// Recreate the pre-policy persisted graph: the source file and its mtime
	// stay current, but the old strip pass removed the ORM table and its edge.
	strippedIDs := make(map[string]struct{})
	keptNodes := make([]*graph.Node, 0, len(nodes))
	for _, node := range nodes {
		dialect, _ := node.Meta["dialect"].(string)
		if node.Kind == graph.KindTable && dialect == "orm" {
			strippedIDs[node.ID] = struct{}{}
			continue
		}
		if node.Kind == graph.KindFile && node.Meta != nil {
			// The pre-policy index predates the whole-index fingerprints
			// too: its file node carries none, so the restage cannot prove
			// the file inert against the new policy's extraction.
			copied := *node
			copied.Meta = make(map[string]any, len(node.Meta))
			for key, value := range node.Meta {
				if !isFingerprintMeta(key) {
					copied.Meta[key] = value
				}
			}
			node = &copied
		}
		keptNodes = append(keptNodes, node)
	}
	require.NotEmpty(t, strippedIDs)
	keptEdges := make([]*graph.Edge, 0, len(edges))
	for _, edge := range edges {
		_, fromStripped := strippedIDs[edge.From]
		_, toStripped := strippedIDs[edge.To]
		if fromStripped || toStripped {
			continue
		}
		keptEdges = append(keptEdges, edge)
	}
	store1.EvictFile(graphPath)
	store1.AddBatch(keptNodes, keptEdges)
	hasTable, hasModelEdge = persistedORMFacts(store1.GetFileSubGraph(graphPath))
	require.False(t, hasTable)
	require.False(t, hasModelEdge)

	state, found, err := store1.GetRepoIndexState(repoPrefix)
	require.NoError(t, err)
	require.True(t, found)
	legacyVersions := extractorVersionsSnapshot()
	delete(legacyVersions, postExtractionPolicySnapshotKey)
	encoded, err := json.Marshal(legacyVersions)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, store1.SetRepoIndexState(state))
	require.NoError(t, store1.Close())
	store1Closed = true

	store2, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store2.Close() })
	reg = parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx = New(store2, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRepoPrefix(repoPrefix)
	idx.SetRootPath(root)
	persistedMtimes := store2.LoadFileMtimes(repoPrefix)
	require.NotEmpty(t, persistedMtimes)
	idx.SetFileMtimes(persistedMtimes)

	result, err := idx.incrementalReindexPathsMode(root, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	require.GreaterOrEqual(t, result.StaleFileCount, 1,
		"the missing global policy epoch must restage unchanged source")
	hasTable, hasModelEdge = persistedORMFacts(store2.GetFileSubGraph(graphPath))
	require.True(t, hasTable, "upgrade restage must restore the ORM table")
	require.True(t, hasModelEdge, "upgrade restage must restore models_table")

	state, found, err = store2.GetRepoIndexState(repoPrefix)
	require.NoError(t, err)
	require.True(t, found)
	var restamped map[string]int
	require.NoError(t, json.Unmarshal([]byte(state.ExtractorVersions), &restamped))
	require.Equal(t, postExtractionPolicyVersion, restamped[postExtractionPolicySnapshotKey])

	result, err = idx.incrementalReindexPathsMode(root, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	require.Zero(t, result.StaleFileCount,
		"the persisted current epoch must make the second reconcile a no-op")
}

func persistedORMFacts(nodes []*graph.Node, edges []*graph.Edge) (hasTable, hasModelEdge bool) {
	tableIDs := make(map[string]struct{})
	for _, node := range nodes {
		if node == nil || node.Kind != graph.KindTable {
			continue
		}
		dialect, _ := node.Meta["dialect"].(string)
		if dialect == "orm" {
			tableIDs[node.ID] = struct{}{}
			hasTable = true
		}
	}
	for _, edge := range edges {
		if edge == nil || edge.Kind != graph.EdgeModelsTable {
			continue
		}
		if _, ok := tableIDs[edge.To]; ok {
			hasModelEdge = true
		}
	}
	return hasTable, hasModelEdge
}

// TestIncrementalReindex_NonMerkleObjCHeaderRestages: a .h file's extractor
// is chosen from its content, so an Objective-C header is extracted by the
// Objective-C extractor while its extension maps to "c". An Objective-C
// extractor bump must still re-extract the unchanged header; keyed only by
// "c", it never did, and the header kept its old extraction.
func TestIncrementalReindex_NonMerkleObjCHeaderRestages(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Engine.h"),
		"#import <Foundation/Foundation.h>\n\n@protocol Starter\n- (void)start;\n@end\n\n"+
			"@interface Engine : NSObject <Starter>\n@end\n")

	store := &indexStateStore{Store: graph.New()}
	reg := parser.NewRegistry()
	reg.Register(languages.NewCExtractor())
	reg.Register(languages.NewObjCExtractor())
	idx := New(store, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)

	// Indexed before the Objective-C extractor's current version.
	previous := extractorVersionsSnapshot()
	previous["objc"] = extractorVersionForLang("objc") - 1
	encoded, err := json.Marshal(previous)
	require.NoError(t, err)
	store.st = graph.RepoIndexState{ExtractorVersions: string(encoded)}
	store.found = true

	res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	assert.Equal(t, 1, res.StaleFileCount, "an Objective-C extractor bump must restage an unchanged .h file")

	res, err = idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	assert.Zero(t, res.StaleFileCount, "after the re-stamp an unchanged tree must be a no-op again")
}

// TestIncrementalReindex_NonMerkleNewlyTrackedLanguageRestages is the Julia
// shape: `.jl` entered extractorSaltExtLang in the same change that set
// julia@2, so a repository indexed by the PREVIOUS release carries a snapshot
// with no julia key at all. Comparing only the keys that snapshot happens to
// hold leaves every such repository serving the regex-era Julia graph forever
// — no content change re-triggers extraction. Merkle mode catches this through
// the changed leaf salt; this is the default non-Merkle path.
func TestIncrementalReindex_NonMerkleNewlyTrackedLanguageRestages(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "geom.jl"), "module Geom\nradius(c) = c.r\nend\n")

	store := &indexStateStore{Store: graph.New()}
	reg := parser.NewRegistry()
	reg.Register(languages.NewJuliaExtractor())
	idx := New(store, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)

	// The previous release's snapshot: every language it tracked, at the
	// versions it shipped — but no julia key, because it had no .jl mapping.
	previous := extractorVersionsSnapshot()
	delete(previous, "julia")
	encoded, err := json.Marshal(previous)
	require.NoError(t, err)
	store.st = graph.RepoIndexState{ExtractorVersions: string(encoded)}
	store.found = true

	res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	// Exactly one: the repository holds a single .jl file and nothing
	// else, so a count above one would mean the restage stopped being
	// per-language — the whole point of the design.
	assert.Equal(t, 1, res.StaleFileCount,
		"a language whose first tracked version postdates the stored snapshot must restage")

	var restamped map[string]int
	require.NoError(t, json.Unmarshal([]byte(store.st.ExtractorVersions), &restamped))
	assert.Equal(t, extractorVersionForLang("julia"), restamped["julia"],
		"the clean restage must record julia so it does not repeat forever")

	res, err = idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	assert.Zero(t, res.StaleFileCount,
		"after the re-stamp an unchanged tree must be a no-op again")
}
