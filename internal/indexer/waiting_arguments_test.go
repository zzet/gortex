//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/semantic"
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

// A function may call errs.Error() next to err.Error(). Saves keep the two
// apart, on one line as well, and when the package call goes, gets another
// import or becomes a call of the own package. A right link that the Go check
// confirmed stays confirmed, also for a package that has another name than its
// folder, and for a type, which is written without its package.
func TestSavesKeepPackageCallsApartFromMembers(t *testing.T) {
	const (
		mail = "repo/go-mail/mail.go::Send"
		kind = "repo/other/other.go::Kind"
		use  = `package use

import (
	errs "example.test/use/errs"
	"example.test/use/go-mail"
	"example.test/use/other"
)

func Use(err error) error {
	show(err.Error())
	return errs.Error(1, err)
}

func Line(err error) error {
	_ = other.Error(1, err)
	return errs.Error(2, show(err.Error()))
}

func Other(err error) error { return errs.Error(3, err) }

func Mail() { mail.Send() }

func Typed() any { return other.Kind{} }

func Value() { run(errs.Error) }

func run(f func(int, error) error) {}

func show(s string) error { return nil }
`
		gone = "package use\n\nimport \"example.test/use/errs\"\n\nfunc Gone(err error) string {\n\t_ = errs.Error(1, err)\n\treturn err.Error()\n}\n"
	)
	files := map[string]string{
		"go.mod": "module example.test/use\n\ngo 1.24\n", "use.go": use, "gone.go": gone,
		"own.go":          "package use\n\nfunc Error(code int, err error) error { return err }\n",
		"errs/errs.go":    "package errs\n\nfunc Error(code int, err error) error { return err }\n",
		"other/other.go":  "package other\n\ntype Kind struct{}\n\nfunc Error(code int, err error) error { return err }\n",
		"go-mail/mail.go": "package mail\n\nfunc Send() {}\n",
	}
	saves := []struct{ name, file, old, new string }{
		{"comment", "use.go", "\nfunc run", "\n// note\nfunc run"},
		{"second comment", "use.go", "\nfunc run", "\n// again\nfunc run"},
		{"line in the body", "use.go", "error {\n\tshow(", "error {\n\tshow(\"\")\n\tshow("},
		{"package call gone", "use.go", "return errs.Error(1, err)", "return nil"},
		{"call of another package", "use.go", "errs.Error(3", "other.Error(3"},
		{"call of the own package", "use.go", "other.Error(3", "Error(3"},
		{"another import under the name", "use.go", `errs "example.test/use/errs"`, `errs "example.test/use/other"`},
		{"comment in the other file", "gone.go", "\nfunc", "\n// note\nfunc"},
		{"package call and import gone", "gone.go", "import \"example.test/use/errs\"\n\n// note\nfunc Gone(err error) string {\n\t_ = errs.Error(1, err)\n", "func Gone(err error) string {\n"},
	}
	calls := func(r *linkRepo) (out []string) {
		for _, e := range r.edges() {
			for _, from := range []string{"Use -calls", "Line -calls", "Other -calls", "Value -references", "Typed -instantiates"} {
				if strings.HasPrefix(e, "repo/use.go::"+from+"-> ") {
					out = append(out, e)
				}
			}
			if strings.HasPrefix(e, "repo/gone.go::Gone -calls-> ") {
				out = append(out, e)
			}
		}
		return out
	}
	want := map[string][]string{}
	for way, save := range map[string]func(r *linkRepo, path string) error{
		"batch": func(r *linkRepo, path string) error {
			_, err := r.mi.IncrementalReindexRepo("repo", []string{path})
			return err
		},
		"watched": func(r *linkRepo, path string) error {
			_, err := r.mi.GetIndexer("repo").incrementalPointWatcherPath(r.root, path)
			return err
		},
		"single file": func(r *linkRepo, path string) error { return r.mi.GetIndexer("repo").IndexFile(path) },
	} {
		t.Run(way, func(t *testing.T) {
			r := newLinkRepo(t, files)
			var confirmed []graph.EdgeReindex
			for _, e := range r.store.AllEdges() {
				oldTo := e.To
				if e.Kind == graph.EdgeCalls && e.From == "repo/use.go::Mail" {
					e.To = mail
				}
				if e.Kind == graph.EdgeCalls && (e.To == mail || !graph.IsUnresolvedTarget(e.To) && strings.HasSuffix(e.To, "::Error")) {
					semantic.ConfirmEdge(e, "go-types")
					confirmed = append(confirmed, graph.EdgeReindex{Edge: e, OldTo: oldTo})
				}
				if e.From == "repo/use.go::Typed" && e.To == kind {
					semantic.ConfirmEdge(e, "go-types")
					e.Meta["go_selector"] = "example.test/use/other::Kind"
					confirmed = append(confirmed, graph.EdgeReindex{Edge: e, OldTo: oldTo})
				}
			}
			require.Len(t, confirmed, 7)
			r.store.ReindexEdges(confirmed)
			requireConfirmed := func(from, to, selector string) {
				t.Helper()
				for _, e := range r.store.GetOutEdges(from) {
					if e.To == to {
						require.Equal(t, graph.OriginLSPResolved, e.Origin)
						require.Equal(t, selector, stringMeta(e.Meta, "go_selector"))
						return
					}
				}
				t.Fatalf("%s has no link to %s", from, to)
			}
			for i, s := range saves {
				require.Contains(t, r.files[s.file], s.old, s.name)
				r.files[s.file] = strings.Replace(r.files[s.file], s.old, s.new, 1)
				r.write(s.file)
				require.NoError(t, save(r, filepath.Join(r.root, s.file)), s.name)
				if want[s.name] == nil {
					want[s.name] = calls(newLinkRepo(t, r.files))
				}
				require.Equal(t, want[s.name], calls(r), s.name)
				requireConfirmed("repo/use.go::Mail", mail, "")
				requireConfirmed("repo/use.go::Typed", kind, "example.test/use/other::Kind")
				if i < 3 {
					requireConfirmed("repo/use.go::Use", "repo/errs/errs.go::Error", "example.test/use/errs::Error")
				}
			}
			r.requireEdge("repo/use.go::Use -calls-> unresolved::*.Error")
			r.requireEdge("repo/use.go::Line -calls-> unresolved::*.Error")
			r.requireEdge("repo/use.go::Other -calls-> repo/own.go::Error")
			r.requireEdge("repo/gone.go::Gone -calls-> unresolved::*.Error")
		})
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
