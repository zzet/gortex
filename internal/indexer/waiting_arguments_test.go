//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A call can wait for a save of another file: its function is written later, or
// a second method of its name has to go first. That save links the call's
// arguments and its result as well, as a new index does.
func TestSaveLinksTheArgumentsOfWaitingCalls(t *testing.T) {
	const mod = "module example.test/p\n\ngo 1.24\n"
	area := func(owner, param string) string {
		return fmt.Sprintf("package p\n\ntype %[1]s struct{}\n\nfunc (%[1]s) Area(%[2]s int) int { return %[2]s }\n", owner, param)
	}
	shapes := map[string]string{
		"go.mod": mod, "lib.go": area("Shape", "a"), "box.go": area("Box", "b"),
		"use.go": "package p\n\nfunc Use(n int, all map[string]Box) int {\n\tm := 0\n\tfor _, x := range all {\n\t\tm = x.Area(n)\n\t}\n\treturn m\n}\n",
	}
	const boxed = "repo/use.go::Use#param:n -arg_of-> repo/box.go::Box.Area#param:b"
	cases := map[string]struct {
		files       map[string]string
		saved, want string // saved is lib.go after the save, "" when it is deleted
	}{
		"function written later": {
			files: map[string]string{"go.mod": mod, "use.go": "package p\n\nfunc Use(n int) int {\n\tm := One(n)\n\treturn m\n}\n"},
			saved: "package p\n\nfunc One(x int) int { return x }\n",
			want:  "repo/use.go::Use#param:n -arg_of-> repo/lib.go::One#param:x",
		},
		"other method gone":        {files: shapes, saved: "package p\n\ntype Shape struct{}\n", want: boxed},
		"other method's file gone": {files: shapes, want: boxed},
	}
	ways := map[string]func(r *linkRepo, path string) error{
		"batch": func(r *linkRepo, path string) error {
			_, err := r.mi.IncrementalReindexRepo("repo", []string{path})
			return err
		},
		"watched": func(r *linkRepo, path string) error {
			_, err := r.mi.GetIndexer("repo").incrementalPointWatcherPath(r.root, path)
			return err
		},
		"watched alone": func(r *linkRepo, path string) error {
			registry := parser.NewRegistry()
			registry.Register(languages.NewGoExtractor())
			idx := New(r.store, registry, config.Default().Index, zap.NewNop())
			defer idx.Close()
			idx.SetRepoPrefix("repo")
			idx.SetWorkspaceID("repo")
			idx.SetProjectID("repo")
			idx.SetRootPath(r.root)
			idx.SetFileMtimes(r.mi.GetIndexer("repo").FileMtimes())
			_, err := idx.incrementalPointWatcherPath(r.root, path)
			return err
		},
	}
	for name, tc := range cases {
		for way, save := range ways {
			t.Run(name+"/"+way, func(t *testing.T) {
				r := newLinkRepo(t, tc.files)
				if tc.saved == "" {
					delete(r.files, "lib.go")
				} else {
					r.files["lib.go"] = tc.saved
				}
				r.write("lib.go")
				require.NoError(t, save(r, filepath.Join(r.root, "lib.go")))
				r.requireEdge(tc.want)
				if way != "watched alone" {
					r.requireFresh()
				}
			})
		}
	}
}
