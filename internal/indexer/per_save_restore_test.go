//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/search"
)

// Re-parsing a file evicts its inferred hierarchy and its capability rows. The
// rows captured before the eviction put them back only when they cover every
// file of the plan, and a plan can name files the batch did not re-parse: a
// manifest, a comment-only refresh, a rebound caller, a carried retry.
// rederiveUncovered then has the rows derived again. Either way the updated
// index must equal a clean one.

const perSaveRestoreShape = `package shape

import (
	"os"
	"os/exec"
)

// Shape has an area.
type Shape interface{ Area() int }

// Square is a Shape.
type Square struct {
	side int
	hits int
}

// Area counts the call and returns the area.
func (s *Square) Area() int {
	s.hits++
	return s.side * s.side
}

// Fresh makes a shape.
func Fresh() any { return nil }

// Home reads the environment.
func Home() string { return os.Getenv("SHAPE_HOME") }

// Run starts a process.
func Run() error { return exec.Command("true").Run() }
`

func perSaveRestoreTree() map[string]string {
	return map[string]string{
		// Environment reads are recorded only with this domain on.
		".gortex.yaml":   "index:\n  coverage:\n    configs:\n      enabled: true\n",
		"go.mod":         "module example.com/restore\n\ngo 1.22\n\nrequire example.com/dep v1.0.0\n",
		"shape/shape.go": perSaveRestoreShape,
		// A field read from another file.
		"shape/use.go": "package shape\n\n// Frame holds a square.\ntype Frame struct{ sq *Square }\n\n// Side reads a field of the other file.\nfunc (f *Frame) Side() int { return f.sq.side }\n",
		// Methods declared apart from their type.
		"shape/base.go":    "package shape\n\n// Base has a name.\ntype Base struct{}\n\n// Name is the base name.\nfunc (Base) Name() string { return \"base\" }\n\n// Disc is a Base.\ntype Disc struct{ Base }\n\n// Zero makes a base.\nfunc Zero() any { return nil }\n",
		"shape/methods.go": "package shape\n\n// Name overrides the base name.\nfunc (Disc) Name() string { return \"disc\" }\n\n// Blank makes a shape.\nfunc Blank() any { return nil }\n",
		"note/note.go":     "package note\n\n// Note is a note.\nfunc Note() int { return 1 }\n",
		"gone/gone.go":     "package gone\n\n// Gone goes.\nfunc Gone() int { return 1 }\n",
		"web/cb.ts":        "export class Box {}\nexport function on(f: () => number) { return f }\nexport function tick() { return 1 }\nexport function setup() { on(tick) }\nexport function make(): any { return null }\n",
		"web/api.ts":       "export function alpha() { return 1 }\n",
		"web/page.ts":      "import { alpha } from './api'\nexport function page() { return alpha() }\n",
		// A method overridden in another file.
		"web/root.ts": "export class Root { label() { return 'root' } }\nexport function seed(): any { return null }\n",
		"web/leaf.ts": "import { Root } from './root'\nexport class Leaf extends Root { label() { return 'leaf' } }\n",
	}
}

// perSaveRestoreSheet is a module that declares the name area several times, in
// two shapes and not in the order the store returns them, and a file that calls
// the function of that name.
func perSaveRestoreSheet() map[string]string {
	return map[string]string{
		"web/sheet.ts": `export interface Sized { area(size: number): number }
export class Square {
  side = 1
  area(size: number): number { return size * this.side }
}
export class Dot extends Square {
  area(): number { return 0 }
}
export function area(): number { return 1 }
export function watch(f: () => number) { return f }
export function ping(): number { return 1 }
export function start() { watch(ping) }
export function fresh(): any { return null }
`,
		"web/draw.ts": "import { area } from './sheet'\nexport function draw(): number { return area() }\n",
	}
}

func perSaveRestoreReplace(t *testing.T, text, from, to string) string {
	t.Helper()
	require.Contains(t, text, from, "fixture: the edit must apply")
	return strings.Replace(text, from, to, 1)
}

type perSaveRestoreCase struct {
	name string
	// files are added to the tree.
	files map[string]string
	// edits are the batch's new file contents; an empty one deletes the file.
	edits map[string]string
	// unset are flags the save's own plan must not carry: with them the rows
	// are derived again anyway, and the case would not test their recovery.
	unset DerivedInvalidationFlags
	// extra is a file the plan names although the batch did not re-parse it.
	extra string
	// retry is a file whose resolution an earlier save left pending.
	retry string
	// drops is a file that records an implements row before the batch and must
	// record none after it.
	drops string
	// quiet says that the captured rows suffice: the derived pass sets none of
	// the unset flags itself.
	quiet bool
	// doors are the entry points the batch runs through; empty means multi.
	// A reconcile runs in a new process, which carries no pending retry.
	doors []string
}

func perSaveRestoreCases(t *testing.T) []perSaveRestoreCase {
	t.Helper()
	tree := perSaveRestoreTree()
	const declarations, runtime = DerivedInvalidatesDeclarations, DerivedInvalidatesRuntime
	env := func(text string) string {
		return perSaveRestoreReplace(t, text, `os.Getenv("SHAPE_HOME")`, `os.Getenv("SHAPE_ROOT")`)
	}
	// No derived family reads the instantiation this adds.
	body := perSaveRestoreReplace(t, perSaveRestoreShape, "any { return nil }", "any { return &Square{} }")
	const newFunction = "\n// Added is new.\nfunc Added() {}\n"
	const added = perSaveRestoreShape + newFunction
	methods := tree["shape/methods.go"]
	parent := perSaveRestoreReplace(t, tree["shape/base.go"], "any { return nil }", "any { return &Base{} }")
	root := perSaveRestoreReplace(t, tree["web/root.ts"], "return null", "return new Root()")
	sheet := perSaveRestoreSheet()
	sheetBody := perSaveRestoreReplace(t, sheet["web/sheet.ts"], "return null", "return new Dot()")
	// The other parameters have the call in web/draw.ts bound again.
	sheetArea := perSaveRestoreReplace(t, sheetBody, "function area()", "function area(n?: number)")
	split := maps.Clone(sheet)
	split["shape/tri.go"] = "package shape\n\n// Tri is a Shape.\ntype Tri struct{}\n\n// Tris makes one.\nfunc Tris() any { return nil }\n"
	split["shape/tri_area.go"] = "package shape\n\n// Area is the area.\nfunc (Tri) Area() int { return 3 }\n"

	var cases []perSaveRestoreCase
	// Each edit alone, and with a file the batch does not re-parse. Alone,
	// it runs through the reconcile only: that one hands the derived pass no
	// captured rows, so they come back only if they are derived again.
	for _, c := range []perSaveRestoreCase{
		{name: "body", edits: map[string]string{"shape/shape.go": body}, unset: declarations | runtime},
		{name: "declarations", edits: map[string]string{"shape/shape.go": added}, unset: runtime},
		{name: "runtime", edits: map[string]string{"shape/shape.go": env(perSaveRestoreShape)}, unset: declarations},
		{name: "methods_body", edits: map[string]string{
			"shape/methods.go": perSaveRestoreReplace(t, methods, "any { return nil }", "any { return &Square{} }"),
		}, unset: declarations | runtime},
	} {
		c.doors = []string{"reconcile"}
		cases = append(cases, c)
		c.name += "_and_go_mod"
		c.edits = maps.Clone(c.edits)
		c.edits["go.mod"] = perSaveRestoreReplace(t, tree["go.mod"], "v1.0.0", "v1.1.0")
		c.extra = "go.mod"
		c.doors = []string{"standalone", "multi", "reconcile"}
		cases = append(cases, c)
	}
	return append(cases,
		perSaveRestoreCase{name: "body_and_comment_elsewhere", edits: map[string]string{
			"shape/shape.go": body, "note/note.go": "\n" + tree["note/note.go"],
		}, unset: declarations | runtime, extra: "note/note.go"},
		// The evicted rows include a callback registration.
		perSaveRestoreCase{name: "callback_body_and_comment_elsewhere", edits: map[string]string{
			"web/cb.ts":    perSaveRestoreReplace(t, tree["web/cb.ts"], "return null", "return new Box()"),
			"note/note.go": "\n" + tree["note/note.go"],
		}, unset: declarations | DerivedInvalidatesImports | runtime, extra: "note/note.go"},
		perSaveRestoreCase{name: "body_and_rebound_caller", edits: map[string]string{
			"shape/shape.go": body, "web/api.ts": "export function alpha(n: number) { return 1 }\n",
		}, unset: runtime, extra: "web/page.ts"},
		perSaveRestoreCase{name: "methods_body_and_rebound_caller", edits: map[string]string{
			"shape/methods.go": perSaveRestoreReplace(t, methods, "any { return nil }", "any { return &Square{} }"),
			"web/api.ts":       "export function alpha(n: number) { return 1 }\n",
		}, unset: runtime, extra: "web/page.ts"},
		perSaveRestoreCase{name: "body_and_deleted_file", edits: map[string]string{
			"shape/shape.go": body, "gone/gone.go": "",
		}, extra: "gone/gone.go"},
		perSaveRestoreCase{name: "body_and_own_retry", edits: map[string]string{"shape/shape.go": body},
			unset: declarations | runtime, retry: "shape/shape.go"},
		perSaveRestoreCase{name: "body_and_other_retry", edits: map[string]string{"shape/shape.go": body},
			unset: declarations | runtime, retry: "note/note.go", extra: "note/note.go"},
		perSaveRestoreCase{name: "methods_body_and_own_retry", edits: map[string]string{
			"shape/methods.go": perSaveRestoreReplace(t, methods, "any { return nil }", "any { return &Square{} }"),
		}, unset: declarations | runtime, retry: "shape/methods.go"},
		// The file of the overridden method is saved, and another one records
		// the overrides row.
		perSaveRestoreCase{name: "parent_body", edits: map[string]string{"shape/base.go": parent},
			unset: declarations | runtime, doors: []string{"standalone", "multi"}},
		perSaveRestoreCase{name: "typescript_parent_body", edits: map[string]string{"web/root.ts": root},
			unset: declarations | DerivedInvalidatesImports | runtime, doors: []string{"standalone", "multi"}},
		// The declarations changed in a file that names no type.
		perSaveRestoreCase{name: "methods_and_new_function", edits: map[string]string{"shape/methods.go": methods + newFunction},
			unset: runtime, doors: []string{"standalone", "multi", "reconcile"}},
		perSaveRestoreCase{name: "bodies_and_rebound_caller", files: sheet, edits: map[string]string{
			"shape/shape.go": body, "web/sheet.ts": sheetArea,
		}, unset: runtime, extra: "web/draw.ts", quiet: true, doors: []string{"standalone", "multi"}},
		perSaveRestoreCase{name: "body_behind_module_import", files: map[string]string{
			"web/sheet.ts": sheet["web/sheet.ts"],
			"web/space.ts": "import * as sheet from './sheet'\nexport function space(): number { return sheet.area() }\n",
		}, edits: map[string]string{"web/sheet.ts": sheetBody},
			unset: declarations | DerivedInvalidatesImports | runtime, quiet: true, doors: []string{"standalone", "multi"}},
		perSaveRestoreCase{name: "parent_bodies_and_rebound_caller", edits: map[string]string{
			"shape/base.go": parent, "web/root.ts": root, "web/api.ts": "export function alpha(n: number) { return 1 }\n",
		}, unset: runtime, extra: "web/page.ts"},
		perSaveRestoreCase{name: "body_and_rebound_caller_and_retry", files: sheet, edits: map[string]string{"web/sheet.ts": sheetArea},
			unset: runtime, extra: "web/draw.ts", retry: "note/note.go"},
		perSaveRestoreCase{name: "bodies_and_rebound_caller_and_deleted_method", files: split, edits: map[string]string{
			"shape/tri.go":      perSaveRestoreReplace(t, split["shape/tri.go"], "any { return nil }", "any { return Tri{} }"),
			"shape/tri_area.go": "", "web/sheet.ts": sheetArea,
		}, extra: "web/draw.ts", drops: "shape/tri.go"},
	)
}

func perSaveRestoreMulti(t *testing.T, store graph.Store, log *zap.Logger) *MultiIndexer {
	t.Helper()
	mi := NewMultiIndexer(store, goTSRegistry(), search.NewNull(), newTestConfigManager(t), log)
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	return mi
}

func perSaveRestoreIndexer(t *testing.T, store graph.Store, log *zap.Logger) *Indexer {
	t.Helper()
	cfg, on := config.Default().Index, true
	cfg.Coverage.Configs.Enabled = &on
	idx := New(store, goTSRegistry(), cfg, log)
	t.Cleanup(func() { idx.Close() })
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	return idx
}

func perSaveRestoreHolds(edges []*graph.Edge, file string, kind graph.EdgeKind) bool {
	return slices.ContainsFunc(edges, func(e *graph.Edge) bool {
		return e.Kind == kind && e.FilePath == builderRepoPrefix+"/"+file
	})
}

// perSaveRestoreCompare fails when store and clean hold different rows, after
// checking that clean holds the ones the saves evict.
func perSaveRestoreCompare(t *testing.T, store, clean *store_sqlite.Store) {
	t.Helper()
	edges := clean.AllEdges()
	for file, kinds := range map[string][]graph.EdgeKind{
		"shape/shape.go": {
			graph.EdgeImplements, graph.EdgeReadsEnv, graph.EdgeExecutesProcess, graph.EdgeAccessesField,
		},
		"shape/use.go":     {graph.EdgeAccessesField},
		"shape/methods.go": {graph.EdgeOverrides},
		"web/leaf.ts":      {graph.EdgeOverrides},
	} {
		for _, kind := range kinds {
			require.True(t, perSaveRestoreHolds(edges, file, kind), "fixture: a clean index records no %s row at %s", kind, file)
		}
	}
	extraNodes, lostNodes := diffRows(builderRenderNodes(store.AllNodes()), builderRenderNodes(clean.AllNodes()))
	extraEdges, lostEdges := diffRows(builderRenderEdges(store.AllEdges()), builderRenderEdges(edges))
	lost, extra := append(lostNodes, lostEdges...), append(extraNodes, extraEdges...)
	if len(lost)+len(extra) > 0 {
		t.Errorf("the updated index differs from a clean one\nmissing:\n  %s\nextra:\n  %s",
			strings.Join(lost, "\n  "), strings.Join(extra, "\n  "))
	}
}

func TestPerSaveBatchRestoresReparsedFilesDerivedRows(t *testing.T) {
	for _, c := range perSaveRestoreCases(t) {
		doors := c.doors
		if len(doors) == 0 {
			doors = []string{"multi"}
		}
		for _, door := range doors {
			t.Run(c.name+"/"+door, func(t *testing.T) {
				dir := builderTempDir(t, "repo")
				tree := perSaveRestoreTree()
				maps.Copy(tree, c.files)
				builderWriteTree(t, dir, tree)
				entry := config.RepoEntry{Path: dir, Name: builderRepoPrefix}
				store, clean := builderOpenStore(t, "updated"), builderOpenStore(t, "clean")
				core, logs := observer.New(zap.InfoLevel)
				log := zap.New(core)

				var idx *Indexer
				var mi *MultiIndexer
				if door == "standalone" {
					idx = perSaveRestoreIndexer(t, store, log)
					_, err := idx.Index(dir)
					require.NoError(t, err)
				} else {
					mi = perSaveRestoreMulti(t, store, log)
					_, err := mi.TrackRepo(entry)
					require.NoError(t, err)
					idx = mi.GetIndexer(builderRepoPrefix)
				}
				if c.retry != "" {
					idx.recordPendingResolutionRetry([]string{builderRepoPrefix + "/" + c.retry}, false, DerivedInvalidationPlan{})
				}
				if c.drops != "" {
					require.True(t, perSaveRestoreHolds(store.AllEdges(), c.drops, graph.EdgeImplements), "fixture: there is no row to drop")
				}

				var paths []string
				for _, name := range slices.Sorted(maps.Keys(c.edits)) {
					path := filepath.Join(dir, filepath.FromSlash(name))
					paths = append(paths, path)
					if c.edits[name] == "" {
						require.NoError(t, os.Remove(path))
						continue
					}
					bumpMtime(t, path, c.edits[name])
				}

				logs.TakeAll()
				var result *IndexResult
				var err error
				switch door {
				case "standalone":
					result, err = idx.IncrementalReindexPaths(dir, paths)
				case "multi":
					result, err = mi.IncrementalReindexRepo(builderRepoPrefix, paths)
				case "reconcile":
					prior := mi.FileMtimes(builderRepoPrefix)
					require.NoError(t, mi.Close(context.Background()))
					result, err = perSaveRestoreMulti(t, store, log).ReconcileRepoCtx(t.Context(), entry, prior)
				}
				require.NoError(t, err)
				require.False(t, result.FullRetrack, "fixture: the batch must stay incremental")
				require.Empty(t, result.FailedFiles)
				plan := result.DerivedInvalidation
				require.Zero(t, plan.Flags&c.unset, "fixture: with these flags the rows are derived again anyway")
				for name, text := range c.edits {
					switch {
					case name == c.extra:
					case text == "":
						require.Contains(t, plan.Files, builderRepoPrefix+"/"+name)
					default:
						require.Contains(t, plan.structuralFiles, builderRepoPrefix+"/"+name)
					}
				}
				if c.extra != "" {
					require.Contains(t, plan.Files, builderRepoPrefix+"/"+c.extra)
					require.NotContains(t, plan.structuralFiles, builderRepoPrefix+"/"+c.extra)
				}

				if door == "standalone" {
					_, err = perSaveRestoreIndexer(t, clean, zap.NewNop()).Index(dir)
				} else {
					_, err = perSaveRestoreMulti(t, clean, zap.NewNop()).TrackRepo(entry)
				}
				require.NoError(t, err)
				if c.drops != "" {
					require.False(t, perSaveRestoreHolds(clean.AllEdges(), c.drops, graph.EdgeImplements), "fixture: the row must go")
				}
				perSaveRestoreCompare(t, store, clean)
				if c.quiet {
					passes := logs.FilterMessage("incremental derived passes complete").All()
					require.NotEmpty(t, passes)
					for _, pass := range passes {
						flags, logged := pass.ContextMap()["flags"].(uint32)
						require.True(t, logged)
						require.Zero(t, DerivedInvalidationFlags(flags)&c.unset, "families were derived again")
					}
				}
			})
		}
	}
}

// A file that moves while it is read is indexed by the per-file fallback,
// which evicts its rows without capturing them.
func TestPerSaveFallbackRestoresDerivedRows(t *testing.T) {
	const owner = "shape/shape.go"
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, perSaveRestoreTree())
	store, clean := builderOpenStore(t, "updated"), builderOpenStore(t, "clean")
	idx := perSaveRestoreIndexer(t, store, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	path := filepath.Join(dir, filepath.FromSlash(owner))
	body := func(value string) string {
		return perSaveRestoreReplace(t, perSaveRestoreShape, "any { return nil }", "any { return "+value+" }")
	}
	bumpMtime(t, path, body("&Square{}"))
	fs, err := source.NewFilesystemSource(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fs.Close()) })
	idx.SetContentSource(&persistentRefreshSource{ContentSource: fs, name: owner, absolute: path, next: []byte(body("Square{}"))})
	result, err := idx.IncrementalReindexPaths(dir, []string{path})
	idx.SetContentSource(nil)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	plan := result.DerivedInvalidation
	require.Equal(t, []string{builderRepoPrefix + "/" + owner}, plan.structuralFiles)
	require.False(t, result.capabilityPrior.covers(plan.structuralFiles), "fixture: the fallback must have indexed the file")
	require.Zero(t, plan.Flags&(DerivedInvalidatesDeclarations|DerivedInvalidatesRuntime))

	_, err = perSaveRestoreIndexer(t, clean, zap.NewNop()).Index(dir)
	require.NoError(t, err)
	// The fallback leaves other rows of the file unresolved; those are not
	// the derived passes' to restore.
	rows := func(s *store_sqlite.Store) []string {
		return builderRenderEdges(slices.DeleteFunc(s.AllEdges(), func(e *graph.Edge) bool {
			return e.FilePath != builderRepoPrefix+"/"+owner || (e.Kind != graph.EdgeImplements && !isCapabilityEdgeKind(e.Kind))
		}))
	}
	want := rows(clean)
	require.Len(t, want, 4, "fixture: one implements, reads_env, executes_process and accesses_field row")
	require.ElementsMatch(t, want, rows(store))
}

// A save can read importers again that did not change. Their rows are written
// anew, but they declare what they did, so the files that call them stay out.
func TestUnchangedRereadJoinsNoCaller(t *testing.T) {
	const module = "web/sheet.ts"
	tree := perSaveRestoreTree()
	maps.Copy(tree, perSaveRestoreSheet())
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, tree)
	store := builderOpenStore(t, "reread")
	idx := perSaveRestoreIndexer(t, store, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	rows := func() []string {
		return append(builderRenderNodes(store.AllNodes()), builderRenderEdges(store.AllEdges())...)
	}
	before := rows()

	path := filepath.Join(dir, filepath.FromSlash(module))
	bumpMtime(t, path, tree[module])
	idx.forcedReparse = map[string]struct{}{path: {}}
	result, err := idx.IncrementalReindexPaths(dir, []string{path})
	idx.forcedReparse = nil
	require.NoError(t, err)
	plan := result.DerivedInvalidation
	require.Equal(t, []string{builderRepoPrefix + "/" + module}, plan.structuralFiles, "fixture: the file must be read again")
	require.Equal(t, plan.structuralFiles, plan.Files)
	lost, extra := diffRows(before, rows())
	require.Empty(t, lost)
	require.Empty(t, extra)
}
