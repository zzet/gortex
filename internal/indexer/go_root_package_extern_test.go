//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// goSelectorUse is a file that uses R and F of the imported package.
func goSelectorUse(pkg, importPath string) string {
	return "package " + pkg + "\n\nimport p \"" + importPath + "\"\n\n" +
		"func use(v any) {\n\t_ = p.R{}\n\t_, _ = v.(p.R)\n\tp.F()\n}\n"
}

// A package at the root of the repository or of a nested module has no folder
// named after its import path.
func TestGoRootPackageUsesStayInRepository(t *testing.T) {
	declare := func(pkg string) string { return "package " + pkg + "\n\ntype R struct{}\n\nfunc F() {}\n" }
	// The call of an outside F has no edge to a node named F; a link into the
	// repository would show up as one.
	outside := func(importPath string) []string { return []string{"dep::" + importPath + "::R"} }
	for name, tc := range map[string]struct {
		files map[string]string
		want  map[string][]string
		save  string // a file to save after the index; the links must stay
	}{
		"root package with go.mod": {
			files: map[string]string{
				"go.mod":     "module example.com/root\n\nrequire github.com/o/root v1.0.0\n",
				"r.go":       declare("root"),
				"r_test.go":  goSelectorUse("root_test", "example.com/root"),
				"cmd/m.go":   goSelectorUse("main", "example.com/root"),
				"other/m.go": goSelectorUse("main", "github.com/o/root"),
			},
			want: map[string][]string{
				"r_test.go":  {"r.go::F", "r.go::R"},
				"cmd/m.go":   {"r.go::F", "r.go::R"},
				"other/m.go": outside("github.com/o/root"),
			},
		},
		"nested module": {
			files: map[string]string{
				"go.mod":             "module example.com/root\n",
				"backend/go.mod":     "module example.com/sub\n\nrequire github.com/o/sub v1.0.0\n",
				"backend/t.go":       declare("sub"),
				"backend/t_test.go":  goSelectorUse("sub_test", "example.com/sub"),
				"backend/cmd/m.go":   goSelectorUse("main", "example.com/sub"),
				"backend/other/m.go": goSelectorUse("main", "github.com/o/sub"),
			},
			want: map[string][]string{
				"backend/t_test.go":  {"backend/t.go::F", "backend/t.go::R"},
				"backend/cmd/m.go":   {"backend/t.go::F", "backend/t.go::R"},
				"backend/other/m.go": outside("github.com/o/sub"),
			},
		},
		"root package without go.mod": {
			files: map[string]string{
				"r.go":          declare("root"),
				"r_test.go":     goSelectorUse("root_test", "example.com/root"),
				"cmd/m.go":      goSelectorUse("main", "example.com/root"),
				"cmd/s.go":      "package main\n\nimport _ \"example.com/root/sub\"\n", // shows the path of the root
				"sub/s.go":      "package sub\n",
				"other/m.go":    goSelectorUse("main", "github.com/o/other"),
				"same/m.go":     goSelectorUse("main", "github.com/o/root"),
				"wrap.go":       goSelectorUse("root", "github.com/o/root"),
				"nested/go.mod": "module example.com/nested\n\nrequire github.com/o/root v1.0.0\n",
				"nested/m.go":   goSelectorUse("main", "github.com/o/root"),
			},
			want: map[string][]string{
				"r_test.go":   {"r.go::F", "r.go::R"},
				"cmd/m.go":    {"r.go::F", "r.go::R"},
				"other/m.go":  outside("github.com/o/other"),
				"same/m.go":   outside("github.com/o/root"), // an outside package with the same last path part
				"wrap.go":     outside("github.com/o/root"), // a package can't import itself
				"nested/m.go": outside("github.com/o/root"), // a module can't import a package without one
			},
			save: "cmd/m.go",
		},
		"without go.mod nothing shows the path of the root": {
			files: map[string]string{
				"r.go":          declare("root"),
				"cmd/m.go":      goSelectorUse("main", "github.com/o/root"),
				"cmd/s.go":      "package main\n\nimport _ \"github.com/o/root/gone\"\n", // no such folder here
				"sub/s.go":      "package sub\n",
				"nested/go.mod": "module example.com/nested\n\nrequire github.com/o/root v1.0.0\n",
				"nested/m.go":   "package main\n\nimport _ \"github.com/o/root/sub\"\n", // a module imports the outside one
			},
			want: map[string][]string{"cmd/m.go": outside("github.com/o/root")},
		},
		"without go.mod a folder of that name comes first": {
			files: map[string]string{
				"r.go":           declare("root"),
				"lib/root/x.go":  "package root\n",
				"cmd/m.go":       goSelectorUse("main", "example.com/lib/root"),
				"other/other.go": "package other\n",
			},
			want: map[string][]string{"cmd/m.go": outside("example.com/lib/root")},
		},
	} {
		write := func(t *testing.T) string {
			dir := t.TempDir()
			for file, body := range tc.files {
				writeFileMk(t, filepath.Join(dir, filepath.FromSlash(file)), body)
			}
			return dir
		}
		links := func(g graph.Store, prefix string) map[string][]string {
			got := map[string][]string{}
			for _, e := range g.AllEdges() {
				if e.Kind == graph.EdgeDefines || !strings.HasSuffix(e.To, "::R") && !strings.HasSuffix(e.To, "::F") {
					continue
				}
				file := strings.TrimPrefix(e.FilePath, prefix)
				if to := strings.TrimPrefix(e.To, prefix); tc.want[file] != nil && !slices.Contains(got[file], to) {
					got[file] = append(got[file], to)
				}
			}
			for file := range got {
				slices.Sort(got[file])
			}
			return got
		}
		if tc.save != "" {
			t.Run(name+"/save", func(t *testing.T) {
				dir := write(t)
				mi, store := fnValueSQLiteMultiIndexer(t, dir)
				require.Equal(t, tc.want, links(store, "repo/"), "new index")
				path := filepath.Join(dir, filepath.FromSlash(tc.save))
				writeFile(t, path, "// saved\n"+tc.files[tc.save])
				_, err := mi.IncrementalReindexRepo("repo", []string{path})
				require.NoError(t, err)
				require.Equal(t, tc.want, links(store, "repo/"), "after a save")
			})
		}
		for _, prefix := range []string{"", "repo/"} {
			t.Run(name+"/prefix="+prefix, func(t *testing.T) {
				dir := write(t)
				g := graph.New()
				if prefix == "" {
					_, err := New(g, newTestRegistry(), config.Default().Index, zap.NewNop()).Index(dir)
					require.NoError(t, err)
				} else {
					second := t.TempDir()
					writeFile(t, filepath.Join(second, "s.go"), declare("second"))
					cm := newTestConfigManager(t)
					cm.Global().ReplaceRepos([]config.RepoEntry{{Path: dir, Name: "repo"}, {Path: second, Name: "second"}})
					_, err := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop()).IndexAll()
					require.NoError(t, err)
				}
				require.Equal(t, tc.want, links(g, prefix))
			})
		}
	}
}

// Nothing ties the import path of a root package without a go.mod to its
// folder, so a save of a root file has to find the uses in other packages.
func TestGoRootPackageUsesRelinkAfterRootFileSave(t *testing.T) {
	const declared = "package root\n\ntype R struct{}\n\nfunc F() {}\n"
	files := map[string]string{
		"r.go":      declared,
		"r_test.go": goSelectorUse("root_test", "example.com/root"),
		"cmd/m.go":  goSelectorUse("main", "example.com/root"),
		"cmd/s.go":  "package main\n\nimport _ \"example.com/root/sub\"\n", // shows the path of the root
		"sub/s.go":  "package sub\n",
	}
	users := []string{"repo/r_test.go", "repo/cmd/m.go"}
	const gone = "\x00" // the save deletes the file
	for name, tc := range map[string]struct {
		extra map[string]string   // optional file overrides before indexing
		saves []map[string]string // each is one incremental save
		want  []string            // where the uses link at the end
	}{
		"root file deleted and restored": {
			saves: []map[string]string{{"r.go": gone}, {"r.go": declared}},
			want:  []string{"repo/r.go::F", "repo/r.go::R"},
		},
		"code moves to another root file in one save": {
			saves: []map[string]string{{"r.go": "package root\n", "moved.go": declared}},
			want:  []string{"repo/moved.go::F", "repo/moved.go::R"},
		},
		"code moves to another root file, the old file saved first": {
			saves: []map[string]string{{"r.go": "package root\n"}, {"moved.go": declared}},
			want:  []string{"repo/moved.go::F", "repo/moved.go::R"},
		},
		"code moves to another root file with rival symbols in another package": {
			extra: map[string]string{"sub/s.go": "package sub\n\ntype R struct{}\n\nfunc F() {}\n"},
			saves: []map[string]string{{"r.go": "package root\n"}, {"moved.go": declared}},
			want:  []string{"repo/moved.go::F", "repo/moved.go::R"},
		},
		"code moves to another root file, the new file saved first": {
			saves: []map[string]string{{"moved.go": declared}, {"r.go": "package root\n"}},
			want:  []string{"repo/moved.go::F", "repo/moved.go::R"},
		},
		"code moves to a new root file and the old file is deleted": {
			saves: []map[string]string{{"r.go": gone}, {"moved.go": declared}},
			want:  []string{"repo/moved.go::F", "repo/moved.go::R"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, body := range files {
				writeFileMk(t, filepath.Join(dir, filepath.FromSlash(file)), body)
			}
			for file, body := range tc.extra {
				writeFileMk(t, filepath.Join(dir, filepath.FromSlash(file)), body)
			}
			// Every edge of the using files, so the saves have to leave what an index leaves.
			uses := func(g graph.Store) (edges, targets []string) {
				for _, e := range g.AllEdges() {
					if !slices.Contains(users, e.FilePath) {
						continue
					}
					edges = append(edges, e.From+" -"+string(e.Kind)+"-> "+e.To+" ("+e.Origin+")")
					if (strings.HasSuffix(e.To, "::R") || strings.HasSuffix(e.To, "::F")) && !slices.Contains(targets, e.To) {
						targets = append(targets, e.To)
					}
				}
				slices.Sort(edges)
				slices.Sort(targets)
				return edges, targets
			}
			mi, store := fnValueSQLiteMultiIndexer(t, dir)
			_, linked := uses(store)
			require.Equal(t, []string{"repo/r.go::F", "repo/r.go::R"}, linked, "new index")
			for _, save := range tc.saves {
				var paths []string
				for file, body := range save {
					path := filepath.Join(dir, filepath.FromSlash(file))
					if body == gone {
						require.NoError(t, os.Remove(path))
					} else {
						writeFile(t, path, body)
					}
					paths = append(paths, path)
				}
				_, err := mi.IncrementalReindexRepo("repo", paths)
				require.NoError(t, err)
			}
			edges, linked := uses(store)
			require.Equal(t, tc.want, linked, "after the last save")
			_, full := fnValueSQLiteMultiIndexer(t, dir)
			wantEdges, _ := uses(full)
			require.Equal(t, wantEdges, edges, "the edges of a full reindex")
		})
	}
}

// Single-file saves via IndexFile (ResolveFileAndIncoming) and disabled
// external-call synthesis (dep::<path>::<name> calls) must also relink.
func TestGoRootPackageUsesRelinkViaIndexFile(t *testing.T) {
	const declared = "package root\n\ntype R struct{}\n\nfunc F() {}\n"
	files := map[string]string{
		"r.go":      declared,
		"r_test.go": goSelectorUse("root_test", "example.com/root"),
		"cmd/m.go":  goSelectorUse("main", "example.com/root"),
		"cmd/s.go":  "package main\n\nimport _ \"example.com/root/sub\"\n",
		"sub/s.go":  "package sub\n\ntype R struct{}\n\nfunc F() {}\n",
	}
	users := []string{"r_test.go", "cmd/m.go"}
	uses := func(g graph.Store) (edges, targets []string) {
		for _, e := range g.AllEdges() {
			if !slices.Contains(users, e.FilePath) {
				continue
			}
			edges = append(edges, e.From+" -"+string(e.Kind)+"-> "+e.To+" ("+e.Origin+")")
			if (strings.HasSuffix(e.To, "::R") || strings.HasSuffix(e.To, "::F")) && !slices.Contains(targets, e.To) {
				targets = append(targets, e.To)
			}
		}
		slices.Sort(edges)
		slices.Sort(targets)
		return edges, targets
	}
	for _, synth := range []bool{true, false} {
		label := "synth_on"
		if !synth {
			label = "synth_off"
		}
		t.Run(label, func(t *testing.T) {
			dir := t.TempDir()
			for file, body := range files {
				writeFileMk(t, filepath.Join(dir, filepath.FromSlash(file)), body)
			}
			cfg := config.Default().Index
			synthVal := synth
			cfg.SynthesizeExternalCalls = &synthVal
			store := graph.New()
			idx := New(store, newTestRegistry(), cfg, zap.NewNop())
			_, err := idx.Index(dir)
			require.NoError(t, err)
			_, linked := uses(store)
			require.Equal(t, []string{"r.go::F", "r.go::R"}, linked, "new index")

			// Two-save move via IndexFile with rival R/F in sub/s.go.
			writeFile(t, filepath.Join(dir, "r.go"), "package root\n")
			require.NoError(t, idx.IndexFile(filepath.Join(dir, "r.go")))
			writeFile(t, filepath.Join(dir, "moved.go"), declared)
			require.NoError(t, idx.IndexFile(filepath.Join(dir, "moved.go")))

			edges, linked := uses(store)
			require.Equal(t, []string{"moved.go::F", "moved.go::R"}, linked, "after IndexFile move")

			full := graph.New()
			_, err = New(full, newTestRegistry(), cfg, zap.NewNop()).Index(dir)
			require.NoError(t, err)
			wantEdges, _ := uses(full)
			require.Equal(t, wantEdges, edges, "the edges of a full reindex")
		})
	}
}
