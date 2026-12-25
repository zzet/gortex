//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func indexReplaceFixture(t *testing.T, sources map[string]string) *pointEditWriteFixture {
	t.Helper()
	f := &pointEditWriteFixture{root: t.TempDir(), sources: sources}
	for name, source := range sources {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(f.root, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(f.root, name), []byte(source), 0o600))
	}
	f.open(t, filepath.Join(t.TempDir(), "g.sqlite"))
	_, err := f.mi.IndexAll()
	require.NoError(t, err)
	return f
}

// open attaches a store and an indexer over the fixture's sources, as a
// process start does.
func (f *pointEditWriteFixture) open(t *testing.T, path string) {
	t.Helper()
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	f.store, f.dbPath = store, path
	cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: "fixture", Path: f.root}}}
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg.SetConfigPath(configPath)
	require.NoError(t, cfg.Save())
	manager, err := config.NewConfigManager(configPath)
	require.NoError(t, err)
	registry := newTestRegistry()
	registry.Register(languages.NewTypeScriptExtractor())
	mi := NewMultiIndexer(store, registry, search.NewNull(), manager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	f.mi = mi
}

// rows renders every stored attribute and sidecar row, leaving out the per-run
// stamps a file node carries (parse epoch, enrichment ledger, mtimes). Two
// sidecar differences do not come from the replacement and are left out: a
// caller's fact is not rewritten when its target returns, and a reopened
// repository tokenizes paths with its prefix.
func (f *pointEditWriteFixture) rows(t *testing.T) []string {
	t.Helper()
	s := f.store
	var lines []string
	for _, n := range s.AllNodes() {
		copied := *n
		copied.Meta = map[string]any{}
		for k, v := range n.Meta {
			perRun := strings.Contains(k, "reparse") || strings.Contains(k, "mtime") || k == "updated_at"
			if n.Kind != graph.KindFile || !perRun {
				copied.Meta[k] = v
			}
		}
		raw, err := json.Marshal(copied)
		require.NoError(t, err)
		lines = append(lines, fmt.Sprintf("N %s", raw))
	}
	for _, e := range s.AllEdges() {
		raw, err := json.Marshal(e)
		require.NoError(t, err)
		lines = append(lines, fmt.Sprintf("E %s", raw))
	}
	db, err := sql.Open("sqlite", f.dbPath)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	for table, cols := range map[string]string{
		"symbol_fts":      "node_id || '|' || repo_prefix || '|' || replace(tokens, 'fixture ', '')",
		"ref_facts":       "from_id || '|' || to_id || '|' || kind || '|' || ref_name || '|' || line || '|' || origin || '|' || tier || '|' || candidates || '|' || file_path || '|' || lang || CASE WHEN file_path IN ('fixture/lib/hub.go', 'fixture/web/hub.ts') THEN '' END",
		"files":           "file_path || '|' || content_hash || '|' || size || '|' || node_count || '|' || errors",
		"constant_values": "node_id || '|' || file_path || '|' || value",
		"clone_shingles":  "node_id || '|' || coalesce(hex(shingles), '') || '|' || coalesce(signature, '') || '|' || token_count",
	} {
		rows, err := db.Query("SELECT row FROM (SELECT " + cols + " AS row FROM " + table + ") WHERE row IS NOT NULL")
		require.NoError(t, err)
		for rows.Next() {
			var row string
			require.NoError(t, rows.Scan(&row))
			lines = append(lines, table+" "+row)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
	}
	sort.Strings(lines)
	return lines
}

const replaceHub = `package lib

type Shape struct{ Side int }

func (s Shape) Area() int { return s.Side * s.Side }

func One() int { return 1 }

func Two() int {
	return One() + One()
}

func Three() int { return Two() + One() }

func Five() int { return 5 }
`

const replaceModule = `export const LIMIT = 3;

export class Shape {
  side = 2;
  area(): number { return this.side * this.side; }
}

export function one(): number { return LIMIT; }

export function two(): number {
  return one() + one();
}
`

func replaceSources() map[string]string {
	return map[string]string{
		"go.mod":        "module example.com/fixture\n\ngo 1.22\n",
		"lib/hub.go":    replaceHub,
		"lib/caller.go": "package lib\n\nfunc Local() int { return One() + Two() + Five() + Shape{Side: 2}.Area() }\n",
		"web/hub.ts":    replaceModule,
		"web/caller.ts": "import { one, two, Shape } from './hub';\n\nexport function local(): number { return one() + two() + new Shape().area(); }\n",
		"app/app.go":    "package app\n\nimport \"example.com/fixture/lib\"\n\nfunc Use() int { return lib.One() + lib.Two() }\n\nfunc Make() lib.Shape { return lib.Shape{Side: 3} }\n",
	}
}

// Whatever an edit changes in a file, the graph must be the one a whole index
// of the same sources builds: callers in other files keep their edges into a
// declaration that stays, and lose or re-park them when it is renamed,
// removed, or replaced by a different kind under the same name.
func TestReplaceFileRowsMatchesWholeIndex(t *testing.T) {
	const lib, web = "lib/hub.go", "web/hub.ts"
	sources := replaceSources()
	f := indexReplaceFixture(t, sources)
	for _, edit := range []struct{ file, name, old, new string }{
		{lib, "body", "return One() + One()", "return One() + One() + 1"},
		{lib, "shift", "func One()", "// one\nfunc One()"},
		{lib, "call moves onto its neighbour's line", "func Two() int {\n", "func Two() int {\n\t_ = One()\n"},
		{lib, "rename", "func Five() int", "func Cinco() int"},
		{lib, "remove", "func Three() int { return Two() + One() }\n", ""},
		{lib, "add", "func Three", "func Four() int { return Three() }\n\nfunc Three"},
		{lib, "signature", "func Two() int {", "func Two(n ...int) int {"},
		{lib, "kind", "func Five() int { return 5 }", "type Five int"},
		{lib, "revert", "", ""},
		{web, "body", "return LIMIT", "return LIMIT + 1"},
		{web, "shift", "export function one", "// one\nexport function one"},
		{web, "rename", "function two()", "function dos()"},
		{web, "remove", "export function one(): number { return LIMIT; }\n", ""},
		{web, "add", "export function two", "export function four(): number { return two(); }\n\nexport function two"},
		{web, "signature", "function one()", "function one(n = 0)"},
	} {
		t.Run(edit.file+" "+edit.name, func(t *testing.T) {
			if edit.file == web {
				// Undoing an export's removal does not bring its importers'
				// edges back, so these do not follow one another.
				f = indexReplaceFixture(t, sources)
			}
			hub := sources[edit.file]
			text := strings.Replace(hub, edit.old, edit.new, 1)
			f.edit(t, edit.file, text)
			whole := map[string]string{}
			for name, source := range sources {
				whole[name] = source
			}
			whole[edit.file] = text
			require.Equal(t, indexReplaceFixture(t, whole).rows(t), f.rows(t))
			f.edit(t, edit.file, hub)
		})
	}
}

// The argument of `add(One())` is recorded in the caller's file but leaves the
// hub's function. While it names a local value it stays unresolved, and saving
// the hub must not resolve the caller again for it. References the save does
// take the target from follow it. Rows under no node, which the hub's own
// nested library call leaves, change neither.
func TestSaveResolvesOnlyFilesWithNewReferences(t *testing.T) {
	const caller = "fixture/lib/caller.go"
	for name, hub := range map[string]string{
		"plain hub":              "package lib\n\nfunc One() int { return 1 }\n",
		"hub with a nested call": "package lib\n\nimport \"strings\"\n\nfunc One() int { return 1 }\n\nfunc Up() string { return keep(strings.ToUpper(\"a\")) }\n",
	} {
		t.Run(name, func(t *testing.T) {
			sources := map[string]string{
				"go.mod":        "module example.com/fixture\n\ngo 1.22\n",
				"lib/hub.go":    hub,
				"lib/other.go":  "package lib\n\nfunc take(n int) int { return n }\n\nfunc keep(s string) string { return s }\n",
				"lib/caller.go": "package lib\n\nfunc Local(box struct{ add func(int) }) int {\n\tbox.add(One())\n\treturn take(One())\n}\n",
			}
			links := func(f *pointEditWriteFixture) (out []string) {
				for _, e := range f.store.AllEdges() {
					if e.FilePath == caller && (e.Kind == graph.EdgeArgOf || e.Kind == graph.EdgeCalls) {
						out = append(out, fmt.Sprintf("%s %s %s@%d", e.From, e.Kind, e.To, e.Line))
					}
				}
				sort.Strings(out)
				return out
			}
			f := indexReplaceFixture(t, sources)
			f.mi.ResetBatch()
			require.True(t, slices.ContainsFunc(f.store.GetOutEdges("fixture/lib/hub.go::One"), func(e *graph.Edge) bool {
				return e.FilePath == caller && graph.IsUnresolvedTarget(e.To)
			}), "the caller records an unresolved argument that leaves the hub: %v", links(f))
			underNoNode := false
			for _, e := range f.store.AllEdges() {
				underNoNode = underNoNode || e.FilePath == "fixture/lib/hub.go" && graph.IsStub(e.From) && strings.HasPrefix(e.To, "fixture/lib/other.go")
			}
			require.Equal(t, name != "plain hub", underNoNode, "the hub's row that touches no node of its own")
			var resolved []string
			f.mi.GetIndexer("fixture").incrementalCatchupHook = func(kind string, files []string) {
				if kind == "resolve" {
					resolved = append(resolved, files...)
				}
			}
			const one = "func One() int { return 1 }\n"
			f.edit(t, "lib/hub.go", hub+"\nfunc Added() int { return 1 }\n")
			require.Equal(t, []string{"fixture/lib/hub.go"}, resolved)

			for _, step := range []struct{ name, hub, other string }{
				{"renamed", strings.Replace(hub, "One", "Uno", 1), sources["lib/other.go"]},
				{"renamed back", hub, sources["lib/other.go"]},
				{"removed", strings.Replace(hub, one, "", 1), sources["lib/other.go"]},
				{"restored", hub, sources["lib/other.go"]},
				{"moved to another file", strings.Replace(hub, one, "", 1), sources["lib/other.go"] + "\n" + one},
			} {
				f.edit(t, "lib/other.go", step.other)
				f.edit(t, "lib/hub.go", step.hub)
				whole := map[string]string{"go.mod": sources["go.mod"], "lib/hub.go": step.hub, "lib/other.go": step.other, "lib/caller.go": sources["lib/caller.go"]}
				require.Equal(t, links(indexReplaceFixture(t, whole)), links(f), step.name)
			}
		})
	}
}

// The same in a linked worktree, whose saves write a layer over the index:
// fill.go stores One's result in a field, a row that leaves One and stays
// unresolved. A save of the hub that adds a method of that name still binds it.
func TestWorktreeSaveResolvesOnlyFilesWithNewReferences(t *testing.T) {
	const hub = "package lib\n\ntype Box struct{}\n\nfunc One() int { return 1 }\n"
	f, _, l := mcpChainFixture(t, map[string]string{
		"go.mod":      "module example.com/fixture\n\ngo 1.22\n",
		"lib/hub.go":  hub,
		"lib/fill.go": "package lib\n\ntype Stats struct{ Rate int }\n\nfunc Fill(s *Stats) {\n\ts.Rate = One()\n}\n",
	}, false)
	for _, step := range []struct{ name, added, target string }{
		{"another function", "\nfunc Added() int { return 1 }\n", "unresolved::*.Rate"},
		{"the method", "\nfunc (b *Box) Rate() int { return 1 }\n", "lib/hub.go::Box.Rate"},
	} {
		out := mcpEdit(t, l, f, func() { builderWriteFile(t, f.worktree, "lib/hub.go", hub+step.added) })
		if step.name == "another function" {
			require.Equal(t, 1, LastEditDeltaReport().ResolveFrontier, "the save resolves the hub alone")
		}
		view := chainMaterialize(t, f)
		var targets []string
		for _, e := range view.Reader.GetOutEdges(builderRepoPrefix + "/lib/hub.go::One") {
			if e.Kind == graph.EdgeReturnsTo && e.FilePath == builderRepoPrefix+"/lib/fill.go" {
				targets = append(targets, strings.TrimPrefix(e.To, builderRepoPrefix+"/"))
			}
		}
		require.Equal(t, []string{step.target}, targets, step.name)
		kindParityCheck(t, "restated/"+step.name, f.worktree, view.Reader,
			generationCovered(t, f.store, out.DirtyGenerationID), []string{"lib/hub.go"})
		view.Close()
	}
}

// A replacement whose write fails, or that a crash cuts off, leaves the file's
// prior rows whole and the file stale. The next save, or the next start's
// census, then rebuilds it.
func TestFailedReplacementLeavesFileWholeAndStale(t *testing.T) {
	text := strings.Replace(replaceHub, "func Five() int { return 5 }\n", "// Five is gone\nfunc Six() int { return One() }\n", 1)
	for _, heal := range []string{"next save", "reopen"} {
		t.Run(heal, func(t *testing.T) {
			sources := replaceSources()
			f := indexReplaceFixture(t, sources)
			path := filepath.Join(f.root, "lib/hub.go")
			require.NoError(t, f.store.BulkSetFileMtimes("fixture", f.mi.GetIndexer("fixture").FileMtimes()))
			fileNodes := func() []string {
				var out []string
				for _, n := range f.store.GetFileNodes("fixture/lib/hub.go") {
					out = append(out, fmt.Sprint(n.ID, n.Kind, n.StartLine, n.EndLine))
				}
				sort.Strings(out)
				return out
			}
			before := fileNodes()
			require.NotEmpty(t, before)

			require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
			full, failed := sqliteFullError(t), false
			restore := f.store.SetBatchWriteHookForTest(func(nodes, _ int) error {
				if nodes == 0 || failed {
					return nil
				}
				failed = true
				return full
			})
			err := func() (err error) {
				defer func() {
					if storageErr, ok := store_sqlite.StorageErrorFromPanic(recover()); ok {
						err = storageErr
					}
				}()
				_, err = f.mi.incrementalPointRepoRaw("fixture", path)
				return err
			}()
			restore()
			require.ErrorIs(t, err, full, "the failure reaches the caller")
			require.True(t, failed)
			require.Equal(t, before, fileNodes(), "the file's prior rows are whole")
			require.False(t, f.mi.GetIndexer("fixture").indexedFileReceiptMatches(path), "the file is stale")

			if heal == "reopen" {
				db := f.dbPath
				require.NoError(t, f.mi.Close(context.Background()))
				require.NoError(t, f.store.Close())
				f.open(t, db)
				result, err := f.mi.ReconcileRepoCtx(context.Background(), config.RepoEntry{Name: "fixture", Path: f.root}, f.store.LoadFileMtimes("fixture"))
				require.NoError(t, err)
				require.Equal(t, 1, result.StaleFileCount, "the census finds the one file")
			} else {
				f.edit(t, "lib/hub.go", text)
			}
			require.True(t, f.mi.GetIndexer("fixture").indexedFileReceiptMatches(path))
			sources["lib/hub.go"] = text
			require.Equal(t, indexReplaceFixture(t, sources).rows(t), f.rows(t))
		})
	}
}

// The test-edge passes keep one edge per test and subject, at its first call.
// An edit that puts a new call above a stored one moves it there.
func TestEarlierCallMovesTheTestEdge(t *testing.T) {
	const name = "lib/hub_test.go"
	sources := replaceSources()
	sources[name] = "package lib\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\n\tOne()\n}\n"
	f := indexReplaceFixture(t, sources)
	f.edit(t, name, strings.Replace(sources[name], "{\n\n", "{\n\tOne()\n", 1))
	want := []int{6}
	lines := func() (out []int) {
		for _, e := range f.store.GetOutEdges("fixture/" + name + "::TestOne") {
			if e.Kind == graph.EdgeTests {
				out = append(out, e.Line)
			}
		}
		return out
	}
	require.Equal(t, want, lines())
	markTestSymbolsAndEmitEdges(f.store)
	require.Equal(t, want, lines(), "the whole pass")
	markTestSymbolsAndEmitEdgesScoped(f.store, map[string]bool{"fixture": true})
	require.Equal(t, want, lines(), "the repository pass")
}
