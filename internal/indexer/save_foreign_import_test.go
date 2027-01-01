//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

func importRows(store graph.Store, file string) []string {
	var rows []string
	for _, e := range store.GetOutEdges(file) {
		if e.Kind == graph.EdgeImports {
			rows = append(rows, fmt.Sprintf("%s @%d cross=%v", e.To, e.Line, e.CrossRepo))
		}
	}
	slices.Sort(rows)
	return rows
}

// A save looks for an imported folder in the other repositories too, and
// gives the import the target it has in a new index.
func TestSaveKeepsForeignImports(t *testing.T) {
	for name, tc := range map[string]struct {
		file, text, added string
		lib               []string // path, text, ...
		workspace         string   // of the library, if not the application's
		deps              []config.CrossWorkspaceDep
		want              string // target after the save
	}{
		"package": {
			file:  "main.go",
			text:  "package app\n\nimport \"example.org/lib/names\"\n\nfunc Use() { names.All() }\n",
			added: "\nfunc Added() {\n\tfor _, v := range names.All() {\n\t\tv.Later()\n\t}\n}\n",
			lib:   []string{"go.mod", "module example.org/lib\n", "names/names.go", "package names\n\ntype V struct{}\n\nfunc (V) Later() {}\n\nfunc All() []V { return nil }\n"},
			want:  "lib/names/names.go",
		},
		"root package": {
			file:  "main.go",
			text:  "package app\n\nimport \"example.org/other\"\n\nfunc Use() { other.All() }\n",
			added: "\nfunc Later() { other.All() }\n",
			lib:   []string{"go.mod", "module example.org/other\n", "other.go", "package other\n\nfunc All() {}\n", "deep/deep.go", "package deep\n"},
			want:  "lib/other.go",
		},
		"root package, another workspace": {
			file:      "main.go",
			text:      "package app\n\nimport \"example.org/other\"\n\nfunc Use() { other.All() }\n",
			added:     "\nfunc Later() { other.All() }\n",
			lib:       []string{"go.mod", "module example.org/other\n", "other.go", "package other\n\nfunc All() {}\n", "deep/deep.go", "package deep\n"},
			workspace: "other",
			want:      "external::example.org/other",
		},
		"no go.mod": {
			file:  "main.go",
			text:  "package app\n\nimport \"example.org/lib/names\"\n\nfunc Use() { names.All() }\n",
			added: "\nfunc Later() { names.All() }\n",
			lib:   []string{"names/names.go", "package names\n\nfunc All() {}\n"},
			want:  "lib/names/names.go",
		},
		"only tests in the folder": {
			file:  "main.go",
			text:  "package app\n\nimport \"example.org/lib/names\"\n\nfunc Use() { names.All() }\n",
			added: "\nfunc Later() {}\n",
			lib:   []string{"go.mod", "module example.org/lib\n", "names/names_test.go", "package names\n"},
			want:  "external::example.org/lib/names",
		},
		"folder of another module": {
			file:  "main.go",
			text:  "package app\n\nimport \"example.com/else/lib/names\"\n\nfunc Use() { names.All() }\n",
			added: "\nfunc Later() {}\n",
			lib:   []string{"go.mod", "module example.org/lib\n", "names/names.go", "package names\n\nfunc All() {}\n"},
			want:  "external::example.com/else/lib/names",
		},
		"another workspace": {
			file:      "main.go",
			text:      "package app\n\nimport \"example.org/lib/names\"\n\nfunc Use() { names.All() }\n",
			added:     "\nfunc Later() {}\n",
			lib:       []string{"go.mod", "module example.org/lib\n", "names/names.go", "package names\n\nfunc All() {}\n"},
			workspace: "other",
			want:      "external::example.org/lib/names",
		},
		"another workspace, declared dependency": {
			file:      "main.go",
			text:      "package app\n\nimport \"example.org/lib/names\"\n\nfunc Use() { names.All() }\n",
			added:     "\nfunc Later() {}\n",
			lib:       []string{"go.mod", "module example.org/lib\n", "names/names.go", "package names\n\nfunc All() {}\n"},
			workspace: "other",
			deps:      []config.CrossWorkspaceDep{{Workspace: "other", Modules: []string{"example.org/lib"}}},
			want:      "lib/names/names.go",
		},
		"another workspace, no go.mod": {
			file:      "main.go",
			text:      "package app\n\nimport \"example.org/lib/names\"\n\nfunc Use() { names.All() }\n",
			added:     "\nfunc Later() {}\n",
			lib:       []string{"names/names.go", "package names\n\nfunc All() {}\n"},
			workspace: "other",
			want:      "external::example.org/lib/names",
		},
		"TypeScript, another workspace": {
			file:      "main.ts",
			text:      "import { all } from 'lib/names';\n\nexport function first() { all(); }\n",
			added:     "\nexport function later() { all(); }\n",
			lib:       []string{"names/index.ts", "export function all() {}\n"},
			workspace: "other",
			want:      "external::lib/names",
		},
		"TypeScript": {
			file:  "main.ts",
			text:  "import { all } from 'lib/names';\n\nexport function first() { all(); }\n",
			added: "\nexport function later() { all(); }\n",
			lib:   []string{"names/index.ts", "export function all() {}\n"},
			want:  "lib/names/index.ts",
		},
	} {
		t.Run(name, func(t *testing.T) {
			app, lib := t.TempDir(), t.TempDir()
			writeFile(t, filepath.Join(app, "go.mod"), "module example.org/app\n")
			file := filepath.Join(app, tc.file)
			writeFile(t, file, tc.text)
			for i := 0; i < len(tc.lib); i += 2 {
				writeFileMk(t, filepath.Join(lib, tc.lib[i]), tc.lib[i+1])
			}
			repos := []config.RepoEntry{{Name: "app", Path: app, Workspace: "shared", CrossWorkspaceDeps: tc.deps}, {Name: "lib", Path: lib, Workspace: cmp.Or(tc.workspace, "shared")}}
			mi, store := ambiguousCallIndexer(t, repos...)
			id := "app/" + tc.file
			t.Logf("index: %v", importRows(store, id))

			writeFile(t, file, tc.text+tc.added)
			_, err := mi.IncrementalReindexRepo("app", []string{file})
			require.NoError(t, err)

			_, fresh := ambiguousCallIndexer(t, repos...)
			t.Logf("fresh: %v", importRows(fresh, id))
			require.Equal(t, importRows(fresh, id), importRows(store, id))
			require.Equal(t, callRows(fresh), callRows(store))
			require.Contains(t, strings.Join(importRows(store, id), "\n"), tc.want)
		})
	}
}

// An import whose link an earlier save lost gets it back with the next one, and
// the new call on a value of the imported package is linked as in a new index.
func TestSaveRestoresLostForeignImport(t *testing.T) {
	app, lib := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(app, "go.mod"), "module example.org/app\n")
	writeFile(t, filepath.Join(lib, "go.mod"), "module example.org/lib\n")
	writeFileMk(t, filepath.Join(lib, "names", "names.go"), "package names\n\ntype V struct{}\n\nfunc (V) Later() {}\n\nfunc All() []V { return nil }\n")
	file := filepath.Join(app, "main.go")
	text := "package app\n\nimport \"example.org/lib/names\"\n\nfunc Use() { names.All() }\n"
	writeFile(t, file, text)
	mi, store := ambiguousCallIndexer(t,
		config.RepoEntry{Name: "app", Path: app, Workspace: "shared"}, config.RepoEntry{Name: "lib", Path: lib, Workspace: "shared"})
	for _, e := range store.GetOutEdges("app/main.go") {
		if e.Kind == graph.EdgeImports {
			lost := *e
			lost.To, lost.CrossRepo = "external::example.org/lib/names", false
			store.ReindexEdges([]graph.EdgeReindex{{Edge: &lost, OldTo: e.To}})
		}
	}
	require.Equal(t, []string{"external::example.org/lib/names @3 cross=false"}, importRows(store, "app/main.go"))

	writeFile(t, file, text+"\nfunc Added() {\n\tfor _, v := range names.All() {\n\t\tv.Later()\n\t}\n}\n")
	_, err := mi.IncrementalReindexRepo("app", []string{file})
	require.NoError(t, err)
	require.Equal(t, []string{"lib/names/names.go @3 cross=true"}, importRows(store, "app/main.go"))
	require.Equal(t, "lib/names/names.go::V.Later", callTargets(store, "app/main.go::Added")[9])
}
