package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// linksOfFile lists the calls, imports and re-exports of the files whose path ends with suffix.
func linksOfFile(g graph.Reader, suffix string) (out []string) {
	for _, e := range g.AllEdges() {
		if !strings.HasSuffix(e.FilePath, suffix) || e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeImports && e.Kind != graph.EdgeReExports {
			continue
		}
		// The module that a Python import statement names gets its target in a whole index only.
		if strings.HasSuffix(e.FilePath, ".py") && e.Kind == graph.EdgeImports && !strings.Contains(e.To, "::extern::") && !strings.Contains(e.To, ".py") {
			continue
		}
		out = append(out, fmt.Sprintf("%d %s %s", e.Line, e.Kind, e.To))
	}
	slices.Sort(out)
	return out
}

type rustImporterReads struct {
	*graph.Graph
	targets []string
}

func (g *rustImporterReads) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	g.targets = append(g.targets, ids...)
	return g.Graph.GetInEdgesByNodeIDs(ids)
}

func TestRustAddedModulesLimitImporterReads(t *testing.T) {
	dir := t.TempDir()
	const user = "app/src/user.rs"
	builderWriteTree(t, dir, map[string]string{user: "use crate::net::Cell;\nuse crate::ui::form;\n", "other/src/user.rs": "use crate::net::Cell;\n"})
	g := &rustImporterReads{Graph: graph.New()}
	for i, target := range []string{"net/Cell", "ui/form", "network/Cell", "other/net/Cell", "ui/format", "form"} {
		g.AddEdge(&graph.Edge{From: user, FilePath: user, Kind: graph.EdgeImports, Line: i + 1, To: "external::crate/" + target})
	}
	g.AddEdge(&graph.Edge{From: "other/src/user.rs", FilePath: "other/src/user.rs", Kind: graph.EdgeImports, To: "external::crate/net/Cell"})
	idx := &Indexer{graph: g, rootPath: dir, addedFiles: []string{"app/src/net/mod.rs", "app/src/ui/form.rs"}}
	require.Equal(t, []string{filepath.Join(dir, user)}, idx.importersOfAddedFiles(nil))
	require.ElementsMatch(t, []string{"external::crate/net/Cell", "external::crate/ui/form"}, g.targets)
}

// When a file comes back, or is written after its import, a save links what a new index links:
// the import and every call in the files that import it.
func TestImportersFollowAnAddedFile(t *testing.T) {
	type files = map[string]string
	const (
		area    = "export class Area {\n  fold() { return 1; }\n}\nexport function plain() { return 2; }\n"
		use     = "export function use(a: Area) {\n  a.fold();\n  new Area().fold();\n  plain();\n}\n"
		pyArea  = "class Area:\n    def fold(self):\n        return 1\n\n\ndef plain():\n    return 2\n"
		pyUse   = "\n\ndef use(a: Area):\n    a.fold()\n    Area().fold()\n    plain()\n"
		goArea  = "package shop\n\ntype Area struct{}\n\nfunc (Area) Fold() int { return 1 }\n\nfunc Plain() int { return 2 }\n"
		goUse   = "package app\n\nimport \"ex/shop\"\n\nfunc Use(a shop.Area) {\n\ta.Fold()\n\tshop.Area{}.Fold()\n\tshop.Plain()\n}\n"
		deleted = ""
	)
	from := func(specifier string) string { return "import { Area, plain } from '" + specifier + "';\n" + use }
	for _, tc := range []struct {
		name  string
		files files
		steps []files
		want  string // a link after the last step
	}{
		{"typescript", files{"src/shop/area.ts": area, "src/app/user.ts": from("../shop/area")},
			[]files{{"src/shop/area.ts": deleted}, {"src/shop/area.ts": area}}, "4 calls repo/src/shop/area.ts::Area.fold"},
		{"typescript, a folder", files{"src/shop/area/index.ts": area, "src/app/user.ts": from("../shop/area")},
			[]files{{"src/shop/area/index.ts": deleted}, {"src/shop/area/index.ts": area}}, "4 calls repo/src/shop/area/index.ts::Area.fold"},
		{"typescript, exported again", files{"src/shop/area.ts": area, "src/shop/all.ts": "export * from './area';\n", "src/app/user.ts": from("../shop/all")},
			[]files{{"src/shop/area.ts": deleted}, {"src/shop/area.ts": area}}, "4 calls repo/src/shop/area.ts::Area.fold"},
		{"typescript, the import first", files{"src/app/user.ts": from("../shop/area")},
			[]files{{"src/shop/area.ts": area}}, "4 calls repo/src/shop/area.ts::Area.fold"},
		{"typescript, both files in one batch", files{"src/shop/area.ts": area, "src/app/user.ts": from("../shop/area")},
			[]files{{"src/shop/area.ts": deleted}, {"src/shop/area.ts": area, "src/app/user.ts": from("../shop/area") + "// more\n"}}, "4 calls repo/src/shop/area.ts::Area.fold"},
		{"typescript, a package of the name", files{"package.json": "{\"name\": \"app\", \"dependencies\": {\"area\": \"1.0.0\"}}\n", "src/app/user.ts": from("area")},
			[]files{{"src/shop/area.ts": area}, {"src/area/index.ts": area}}, "1 imports external::area"},
		// Without the call of plain, which a new index leaves open here and a save links.
		{"typescript, a folder by its name alone", files{"src/app/user.ts": strings.ReplaceAll(strings.ReplaceAll(from("area"), ", plain", ""), "  plain();\n", "")},
			[]files{{"src/area/index.ts": area}}, "4 calls repo/src/area/index.ts::Area.fold"},
		{"python", files{"shop/__init__.py": "", "shop/area.py": pyArea, "app/user.py": "from shop.area import Area, plain" + pyUse},
			[]files{{"shop/area.py": deleted}, {"shop/area.py": pyArea}}, "5 calls repo/shop/area.py::Area.fold"},
		{"python, a module of the package", files{"shop/__init__.py": "", "shop/area.py": pyArea, "shop/user.py": "from . import area\n\n\ndef use():\n    area.plain()\n"},
			[]files{{"shop/area.py": deleted}, {"shop/area.py": pyArea}}, "5 calls repo/shop/area.py::plain"},
		{"python, a relative import", files{"shop/__init__.py": "", "shop/area.py": pyArea, "shop/user.py": "from .area import Area, plain" + pyUse},
			[]files{{"shop/area.py": deleted}, {"shop/area.py": pyArea}}, "5 calls repo/shop/area.py::Area.fold"},
		{"python, a module by its name alone", files{"shop/area.py": pyArea, "shop/user.py": "import area\n\n\ndef use():\n    area.plain()\n"},
			[]files{{"shop/area.py": deleted}, {"shop/area.py": pyArea}}, "5 calls repo/shop/area.py::plain"},
		{"go, the only file of a package", files{"go.mod": "module ex\n\ngo 1.22\n", "shop/area.go": goArea, "app/user.go": goUse},
			[]files{{"shop/area.go": deleted}, {"shop/area.go": goArea}}, "8 calls repo/shop/area.go::Plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := builderTempDir(t, "repo")
			builderWriteTree(t, dir, tc.files)
			store := builderOpenStore(t, "saves")
			idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
			defer idx.Close()
			idx.SetRepoPrefix(builderRepoPrefix)
			idx.SetWorkspaceID(builderRepoPrefix)
			idx.SetProjectID(builderRepoPrefix)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			for i, step := range tc.steps {
				for name, body := range step {
					file := filepath.Join(dir, filepath.FromSlash(name))
					if body == deleted {
						require.NoError(t, os.Remove(file))
						continue
					}
					require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
					require.NoError(t, os.WriteFile(file, []byte(body), 0o600))
				}
				_, err := idx.IncrementalReindexPaths(dir, slices.Sorted(maps.Keys(step)))
				require.NoError(t, err)
				clean := builderOpenStore(t, fmt.Sprint("clean", i))
				builderIndex(t, clean, dir)
				require.Equal(t, linksOfFile(clean, ""), linksOfFile(store, ""), "step %d", i+1)
			}
			require.Contains(t, linksOfFile(store, ""), tc.want)
		})
	}
}

// A file that is only in a worktree gets the calls of that worktree.
func TestImportersFollowAnAddedFileInTheirWorktreeOnly(t *testing.T) {
	f := newCoordinatorFixtureWithTree(t, map[string]string{
		"package.json":    "{\"name\": \"app\"}\n",
		"src/app/user.ts": "import { Area } from '../shop/area';\nexport function use(a: Area) {\n  a.fold();\n}\n",
	})
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	base := linksOfFile(f.store.AtGeneration(0), "user.ts")
	require.Contains(t, strings.Join(base, " "), "external::../shop/area")
	links := func() []string {
		coordinatorReconcile(t, c)
		require.Equal(t, base, linksOfFile(f.store.AtGeneration(0), "user.ts"))
		route := f.route()
		return linksOfFile(coordinatorComposedReader(t, f, route.CommitGenerationID, route.DirtyGenerationID), "user.ts")
	}
	file := filepath.Join(f.worktree, "src/shop/area.ts")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(t, os.WriteFile(file, []byte("export class Area {\n  fold() { return 1; }\n}\n"), 0o600))
	got := strings.Join(links(), " ")
	require.Contains(t, got, "1 imports repo/src/shop/area.ts::Area")
	require.Contains(t, got, "3 calls repo/src/shop/area.ts::Area.fold")
	require.NoError(t, os.Remove(file))
	require.Equal(t, base, links())
}

// The resolver says exactly which JavaScript and TypeScript imports mean an added file. For the
// other languages the names only suggest it, so a save reads few of these files again.
func TestImportersReadAgainForAnAddedFile(t *testing.T) {
	const manifest = "{\"name\": \"app\", \"dependencies\": {\"area\": \"1.0.0\"}}\n"
	for _, tc := range []struct {
		name, added, body, importer, text string
		importers, want                   int
	}{
		{"typescript", "src/shop/area.ts", "export function plain() {}\n", "src/app/user%d.ts", "import { plain } from '../shop/area';\nplain();\n", maxGuessedImporters + 1, maxGuessedImporters + 1},
		{"typescript, a declared package", "src/area/index.ts", "export function plain() {}\n", "src/app/user%d.ts", "import { plain } from 'area';\nplain();\n", 2, 0},
		{"python", "shop/area.py", "def plain():\n    pass\n", "app/user%d.py", "from shop.area import plain\n\nplain()\n", maxGuessedImporters, maxGuessedImporters},
		{"python, a module of the standard library", "shop/types.py", "def plain():\n    pass\n", "app/user%d.py", "import types\n\ntypes.plain()\n", 2, 0},
		{"python, too many", "shop/area.py", "def plain():\n    pass\n", "app/user%d.py", "from shop.area import plain\n\nplain()\n", maxGuessedImporters + 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := builderTempDir(t, "repo")
			files := map[string]string{"package.json": manifest, tc.added: tc.body}
			for i := range tc.importers {
				files[fmt.Sprintf(tc.importer, i)] = tc.text
			}
			builderWriteTree(t, dir, files)
			idx := New(builderOpenStore(t, "saves"), builderRegistry(), config.Default().Index, zap.NewNop())
			defer idx.Close()
			idx.SetRepoPrefix(builderRepoPrefix)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			added := filepath.Join(dir, filepath.FromSlash(tc.added))
			require.NoError(t, os.Remove(added))
			_, err = idx.IncrementalReindexPaths(dir, []string{tc.added})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(added, []byte(tc.body), 0o600))
			result, err := idx.IncrementalReindexPaths(dir, []string{tc.added})
			require.NoError(t, err)
			require.Len(t, result.ReparsedFiles, tc.want+1)
			require.Empty(t, result.FailedFiles)
		})
	}
}
