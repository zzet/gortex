//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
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

// The same in a linked worktree, whose saves write layers over the shared
// index: the save that ends the wait links the call, its argument and its
// result as a save in the main checkout and a new index do.
func TestWorktreeSaveLinksTheArgumentsOfWaitingCalls(t *testing.T) {
	const box = "package p\n\ntype Box struct{}\n\nfunc (Box) Area(b int) int { return b }\n"
	files := map[string]string{
		"go.mod": "module example.test/p\n\ngo 1.24\n", "box.go": box,
		"lib.go": "package p\n\ntype Shape struct{}\n\nfunc (Shape) Area(a int) int { return a }\n",
		"use.go": "package p\n\nfunc Use(n int, all map[string]Box) int {\n\tm := 0\n\tfor _, x := range all {\n\t\tm = x.Area(n)\n\t}\n\treturn m\n}\n",
	}
	links := func(r graph.Reader) (out []string) {
		for _, e := range r.AllEdges() {
			switch e.Kind {
			case graph.EdgeCalls, graph.EdgeArgOf, graph.EdgeReturnsTo:
				out = append(out, fmt.Sprintf("%s -%s-> %s", e.From, e.Kind, e.To))
			}
		}
		slices.Sort(out)
		return out
	}
	type save struct{ path, text string }
	ends := save{"lib.go", "package p\n\ntype Shape struct{}\n"}
	for name, saves := range map[string][]save{
		"first save":            {ends},
		"after an earlier save": {{"box.go", box + "\nfunc added() {}\n"}, ends},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCoordinatorFixtureWithTree(t, files)
			c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
			coordinatorReconcile(t, c)
			primary := newKindParityPrimary(t, f.worktree)
			for _, s := range saves {
				require.Contains(t, links(primary.store), "repo/use.go::Use -calls-> unresolved::*.Area")
				builderWriteFile(t, f.worktree, s.path, s.text)
				coordinatorReconcile(t, c)
				primary.save([]string{s.path})
			}
			view := chainMaterialize(t, f)
			defer view.Close()
			want := []string{
				"repo/box.go::Box.Area -returns_to-> repo/use.go::Use#local:m@+4",
				"repo/use.go::Use -calls-> repo/box.go::Box.Area",
				"repo/use.go::Use#param:n -arg_of-> repo/box.go::Box.Area#param:b",
			}
			require.Equal(t, want, links(primary.store), "main checkout")
			require.Equal(t, want, links(kindParityClean(t, name, f.worktree, builderIndex)), "new index")
			require.Equal(t, want, links(view.Reader), "linked worktree")
		})
	}
}

// A function may use a variable, a function or a builtin next to a member of
// that name. Saves keep the two apart: neither takes the link of the other, and
// that one stays open does not keep the other open.
func TestSavesKeepMembersApartFromBareNames(t *testing.T) {
	const use = "package use\n\nimport \"example.org/missing\"\n\nfunc Use(key string, ids []int) {\n\tx := missing.New()\n\tids = append(ids, 1)\n\tx.append(ids)\n\tshow(x.key)\n\tshow(key); show(x.key)\n}\n\nfunc show(s string) {}\n\nfunc help() {}\n"
	const edit = "\nfunc Edit(key string) {\n\tx := missing.New()\n\tx.help()\n\tshow(key)\n}\n"
	const edited = "\nfunc Edit(key string) {\n\tx := missing.New()\n\tx.help()\n\tshow(x.key)\n\thelp()\n}\n"
	const lists = "package use\n\ntype one struct{}\n\nfunc (one) help() {}\n\ntype two struct{}\n\nfunc (two) help() {}\n"
	r := newLinkRepo(t, map[string]string{"go.mod": "module example.test/use\n\ngo 1.24\n", "use.go": use + edit, "lists.go": lists})
	for _, saved := range []string{"", use + edit + "\nfunc Added() {}\n", use + edited, use + edit} {
		if saved != "" {
			r.save(map[string]string{"use.go": saved})
		}
		r.requireEdge("repo/use.go::Use -reads-> repo/use.go::Use#param:key")
		r.requireEdge("repo/use.go::Use -reads-> unresolved::*.key")
		r.requireEdge("repo/use.go::Use -calls-> repo::builtin::go::append")
		r.requireEdge("repo/use.go::Use -calls-> unresolved::*.append")
		r.requireEdge("repo/use.go::Edit -calls-> unresolved::*.help")
		if saved == use+edited {
			r.requireEdge("repo/use.go::Edit -reads-> unresolved::*.key")
			r.requireEdge("repo/use.go::Edit -calls-> repo/use.go::help")
		}
		r.requireFresh()
	}
}

// A value that another file assigns to a field can be linked to the field once
// the Go check has confirmed what the assignment refers to. A save of the
// field's file keeps that link while the field is there, whatever its type, and
// leaves the assignment open, as an index does, once the field is gone.
func TestSaveKeepsTheValuesOtherFilesAssignToAField(t *testing.T) {
	const box = "package p\n\ntype Box struct{ n int }\n\nfunc size() int { return 1 }\n"
	r := newLinkRepo(t, map[string]string{
		"go.mod": "module example.test/p\n\ngo 1.24\n", "box.go": box,
		"use.go": "package p\n\nfunc Set(b *Box, v int) {\n\tb.n = v\n\tb.n = 1 + size()\n}\n",
	})
	sources := []string{"repo/use.go::Set#param:v", "repo/box.go::size"}
	var bound []graph.EdgeReindex
	for _, e := range r.store.AllEdges() {
		if e.Kind == graph.EdgeValueFlow && e.To == "unresolved::*.n" {
			bound = append(bound, graph.EdgeReindex{Edge: e, OldTo: e.To})
			e.To = "repo/box.go::Box.n"
		}
	}
	require.Len(t, bound, len(sources))
	require.Empty(t, graph.ApplyEdgeReindexes(r.store, bound))
	for _, step := range []struct{ saved, target string }{
		{box + "\n// note\n", "repo/box.go::Box.n"},
		{"package p\n\ntype Box struct{ n int64 }\n\nfunc size() int { return 1 }\n", "repo/box.go::Box.n"},
		{"package p\n\ntype Box struct{}\n\nfunc size() int { return 1 }\n", "unresolved::*.n"},
	} {
		r.save(map[string]string{"box.go": step.saved})
		for _, source := range sources {
			r.requireEdge(source + " -value_flow-> " + step.target)
		}
	}
}
