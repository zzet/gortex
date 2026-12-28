//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A save links the uses of a root package without a go.mod as a new index does when the
// file with the declarations comes back, and when they move to another file of the package.
func TestGoRootPackageUsesRelinkAfterASave(t *testing.T) {
	const declared = "package root\n\ntype R struct{}\n\nfunc F() {}\n"
	base := map[string]string{
		"r.go":      declared,
		"r_test.go": goSelectorUse("root_test", "example.com/root"),
		"b.go":      "package root\n\nfunc B() {}\n",
		"cmd/m.go":  goSelectorUse("main", "example.com/root"),
		"cmd/s.go":  "package main\n\nimport _ \"example.com/root/sub\"\n",
		"sub/s.go":  "package sub\n\ntype R struct{}\n\nfunc F() {}\n", // the same names in another package
		"out/m.go":  goSelectorUse("main", "github.com/o/root"),        // an outside package with the same last path part
	}
	type step map[string]string // file -> body, "" deletes the file
	for i := range maxGuessedImporters + 1 {
		base[fmt.Sprintf("cmd%d/m.go", i)] = goSelectorUse("main", "example.com/root")
	}
	for name, steps := range map[string][]step{
		"every root file deleted and restored": {
			{"r.go": "", "b.go": ""}, {"r.go": declared, "b.go": "package root\n\nfunc B() {}\n"},
		},
		"root file deleted and restored": {{"r.go": ""}, {"r.go": declared}},
		"code moves to another root file, old first": {
			{"r.go": "package root\n"}, {"b.go": declared + "\nfunc B() {}\n"},
		},
		"code moves to another root file, new first": {
			{"b.go": declared + "\nfunc B() {}\n"}, {"r.go": "package root\n"},
		},
		"code moves to another root file at once": {
			{"r.go": "package root\n", "b.go": declared + "\nfunc B() {}\n"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, body := range base {
				writeFileMk(t, filepath.Join(dir, filepath.FromSlash(file)), body)
			}
			mi, store := fnValueSQLiteMultiIndexer(t, dir)
			for _, s := range steps {
				var paths []string
				for file, body := range s {
					path := filepath.Join(dir, filepath.FromSlash(file))
					if body == "" {
						require.NoError(t, os.Remove(path))
					} else {
						writeFile(t, path, body)
					}
					paths = append(paths, path)
				}
				_, err := mi.IncrementalReindexRepo("repo", paths)
				require.NoError(t, err)
			}
			_, fresh := fnValueSQLiteMultiIndexer(t, dir)
			require.Equal(t, rootImporterLinks(fresh), rootImporterLinks(store))
		})
	}
}

// rootImporterLinks counts the links of every file that is not in the root package itself.
func rootImporterLinks(g graph.Store) map[string]int {
	got := map[string]int{}
	for _, e := range g.AllEdges() {
		if e.FilePath != "" && e.FilePath != "repo/r.go" && e.FilePath != "repo/b.go" {
			got[fmt.Sprint(e.Kind, " ", e.From, " -> ", e.To, " ", e.Origin, " ", e.Confidence)]++
		}
	}
	return got
}
