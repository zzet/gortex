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
				"other/m.go":    goSelectorUse("main", "github.com/o/other"),
				"wrap.go":       goSelectorUse("root", "github.com/o/root"),
				"nested/go.mod": "module example.com/nested\n\nrequire github.com/o/root v1.0.0\n",
				"nested/m.go":   goSelectorUse("main", "github.com/o/root"),
			},
			want: map[string][]string{
				"r_test.go":   {"r.go::F", "r.go::R"},
				"cmd/m.go":    {"r.go::F", "r.go::R"},
				"other/m.go":  outside("github.com/o/other"),
				"wrap.go":     outside("github.com/o/root"), // a package can't import itself
				"nested/m.go": outside("github.com/o/root"), // a module can't import a package without one
			},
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
		for _, prefix := range []string{"", "repo/"} {
			t.Run(name+"/prefix="+prefix, func(t *testing.T) {
				dir := t.TempDir()
				for file, body := range tc.files {
					path := filepath.Join(dir, filepath.FromSlash(file))
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					writeFile(t, path, body)
				}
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
				require.Equal(t, tc.want, got)
			})
		}
	}
}
