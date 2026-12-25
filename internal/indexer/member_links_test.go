//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/semantic"
)

type linkRepo struct {
	t     *testing.T
	cm    *config.ConfigManager
	mi    *MultiIndexer
	store *store_sqlite.Store
	root  string
	files map[string]string
}

func newLinkRepo(t *testing.T, files map[string]string) *linkRepo {
	t.Helper()
	r := &linkRepo{t: t, root: t.TempDir(), files: maps.Clone(files)}
	for name := range files {
		r.write(name)
	}
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "links.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	r.cm = newTestConfigManager(t)
	r.cm.Global().ReplaceRepos([]config.RepoEntry{r.entry()})
	r.store = store
	r.open()
	_, err = r.mi.IndexAll()
	require.NoError(t, err)
	r.mi.ResetBatch()
	return r
}

func (r *linkRepo) entry() config.RepoEntry { return config.RepoEntry{Path: r.root, Name: "repo"} }

func (r *linkRepo) open() {
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	registry.Register(languages.NewTypeScriptExtractor())
	registry.Register(languages.NewCSharpExtractor())
	r.mi = NewMultiIndexer(r.store, registry, search.NewNull(), r.cm, zap.NewNop())
}

func (r *linkRepo) write(name string) {
	r.t.Helper()
	path := filepath.Join(r.root, name)
	content, kept := r.files[name]
	if !kept {
		require.NoError(r.t, os.Remove(path))
		return
	}
	require.NoError(r.t, os.MkdirAll(filepath.Dir(path), 0o755))
	writeFile(r.t, path, content)
}

// save writes the changed files ("" removes one) and indexes them in one batch.
func (r *linkRepo) save(changed map[string]string) {
	r.t.Helper()
	var paths []string
	for name, content := range changed {
		if content == "" {
			delete(r.files, name)
		} else {
			r.files[name] = content
		}
		r.write(name)
		paths = append(paths, filepath.Join(r.root, name))
	}
	slices.Sort(paths)
	_, err := r.mi.IncrementalReindexRepo("repo", paths)
	require.NoError(r.t, err)
}

func (r *linkRepo) edges() []string {
	var out []string
	for _, e := range r.store.AllEdges() {
		via, _ := e.Meta["via"].(string)
		out = append(out, fmt.Sprintf("%s -%s-> %s @%s:%d %s", e.From, e.Kind, e.To, e.FilePath, e.Line, via))
	}
	slices.Sort(out)
	return out
}

func (r *linkRepo) requireFresh() {
	r.t.Helper()
	require.Equal(r.t, newLinkRepo(r.t, r.files).edges(), r.edges())
}

func (r *linkRepo) requireEdge(want string) {
	r.t.Helper()
	require.True(r.t, slices.ContainsFunc(r.edges(), func(e string) bool { return strings.HasPrefix(e, want+" @") }), "no edge %s", want)
}

const (
	linkType  = "package shapes\n\ntype Box struct{ n int }\n\nfunc NewBox() *Box { return &Box{n: 1} }\n"
	linkOther = "package shapes\n\nfunc helper() int { return 1 }\n"
	linkNote  = "\n// note\n"
)

// noted is content with a comment above its last function, or below its first
// line when it has none.
func noted(content string) string {
	at := strings.LastIndex(content, "\nfunc ")
	if at < 0 {
		at = strings.Index(content, "\n")
	}
	return content[:at] + "\n// note" + content[at:]
}

// linkFiles is a type, its methods and an interface they satisfy in three
// files of one package, with a caller, a test and a goroutine launch.
func linkFiles(dir string) map[string]string {
	return map[string]string{
		"go.mod":              "module example.test/shapes\n\ngo 1.24\n",
		dir + "box.go":        linkType,
		dir + "methods.go":    "package shapes\n\nfunc (b *Box) Area() int { return b.n }\n\nfunc (b *Box) Double() int { return 2 * b.Area() }\n",
		dir + "shape.go":      "package shapes\n\ntype Shape interface {\n\tArea() int\n\tDouble() int\n}\n",
		dir + "work.go":       "package shapes\n\nfunc work() {}\n",
		dir + "use.go":        "package shapes\n\nfunc Use() int {\n\tgo work()\n\treturn NewBox().Double()\n}\n",
		dir + "shape_test.go": "package shapes\n\nimport \"testing\"\n\nfunc TestUse(t *testing.T) {\n\tif Use() != 2 || NewBox() == nil {\n\t\tt.Fatal()\n\t}\n}\n",
	}
}

// Saving a file with only a comment added leaves every link as a whole index
// of the tree has it, whichever file of the type, its methods and its
// interface is saved, alone or after the others.
func TestSaveKeepsTheLinksBetweenATypeAndItsMethods(t *testing.T) {
	for _, dir := range []string{"", "pkg/shapes/"} {
		saved := []string{"box.go", "methods.go", "shape.go", "work.go", "use.go", "shape_test.go"}
		for _, name := range saved {
			t.Run(dir+name, func(t *testing.T) {
				r := newLinkRepo(t, linkFiles(dir))
				r.requireEdge("repo/" + dir + "methods.go::Box.Area -member_of-> repo/" + dir + "box.go::Box")
				r.requireEdge("repo/" + dir + "box.go::Box -implements-> repo/" + dir + "shape.go::Shape")
				r.requireEdge("repo/" + dir + "use.go::Use -spawns-> repo/" + dir + "work.go::work")
				r.requireEdge("repo/" + dir + "shape_test.go::TestUse -tests-> repo/" + dir + "use.go::Use")
				r.save(map[string]string{dir + name: noted(r.files[dir+name])})
				r.requireFresh()
			})
		}
		t.Run(dir+"single file", func(t *testing.T) {
			r := newLinkRepo(t, linkFiles(dir))
			for _, name := range saved {
				r.files[dir+name] = noted(r.files[dir+name])
				r.write(dir + name)
				require.NoError(t, r.mi.GetIndexer("repo").IndexFile(filepath.Join(r.root, dir+name)))
			}
			r.requireFresh()
		})
		t.Run(dir+"in succession", func(t *testing.T) {
			r := newLinkRepo(t, linkFiles(dir))
			for _, name := range saved {
				r.save(map[string]string{dir + name: noted(r.files[dir+name])})
				r.save(map[string]string{dir + name: r.files[dir+name] + linkNote})
			}
			r.requireFresh()
		})
	}
}

// Edits that change the type, its methods or the file the type is in.
func TestEditsKeepTheLinksBetweenATypeAndItsMethods(t *testing.T) {
	for name, saves := range map[string][]map[string]string{
		"call added below the type":      {{"box.go": strings.NewReplacer("type", "// note\ntype", "{ return", "{ work(); return").Replace(linkType)}},
		"method added next to the type":  {{"box.go": linkType + "\nfunc (b *Box) Half() int { return b.n / 2 }\n"}},
		"method added away from it":      {{"half.go": "package shapes\n\nfunc (b *Box) Half() int { return 0 }\n"}},
		"method in a file without links": {{"half.go": linkOther}, {"half.go": linkOther + "\nfunc (b *Box) Half() {}\n"}},
		"type moved in one save":         {{"box.go": linkOther, "moved.go": linkType}},
		"type moved, new file first":     {{"moved.go": linkType}, {"box.go": linkOther}},
		"type moved, old file first":     {{"box.go": linkOther}, {"moved.go": linkType}},
		"type's file renamed":            {{"box.go": "", "moved.go": linkType}},
		"type gone":                      {{"box.go": linkOther}},
		"type's file renamed in steps":   {{"moved.go": linkType}, {"box.go": ""}},
		"type's file gone":               {{"box.go": ""}},
		"type gone and back":             {{"box.go": linkOther}, {"box.go": linkType}},
		"goroutine renamed":              {{"work.go": "package shapes\n\nfunc other() {}\n"}},
		"goroutine renamed and back":     {{"work.go": "package shapes\n\nfunc other() {}\n"}, {"work.go": "package shapes\n\nfunc work() {}\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			files := linkFiles("")
			files["methods.go"] = "package shapes\n\nfunc (b *Box) Area() int { return 1 }\n\nfunc (b *Box) Double() int { return 2 * b.Area() }\n"
			r := newLinkRepo(t, files)
			for _, changed := range saves {
				r.save(changed)
			}
			r.requireFresh()
		})
	}
}

// movedFieldFiles is a type whose field is read and written by its methods in
// another file, by a function of its package and by one of another package. With
// others, the package has a second field and a method of the same name.
func movedFieldFiles(others bool) map[string]string {
	files := map[string]string{
		"go.mod":                "module example.test/shapes\n\ngo 1.24\n",
		"pkg/shapes/box.go":     movedFieldType,
		"pkg/shapes/methods.go": movedFieldMethods,
		"pkg/shapes/use.go":     "package shapes\n\nfunc Use(b *Box) int { return b.Size }\n",
		"app/app.go":            "package app\n\nimport \"example.test/shapes/pkg/shapes\"\n\nfunc Run(b *shapes.Box) int { return b.Size }\n",
	}
	if others {
		files["pkg/shapes/crate.go"] = "package shapes\n\ntype Crate struct{ Size int }\n\ntype Ring struct{}\n\nfunc (r Ring) Size() int { return 0 }\n"
	}
	return files
}

const (
	movedFieldType    = "package shapes\n\ntype Box struct{ Size int }\n\nfunc NewBox() *Box { return &Box{Size: 1} }\n"
	movedFieldMethods = "package shapes\n\nfunc (b *Box) Area() int { return b.Size }\n\nfunc (b *Box) Grow() { b.Size = 2 }\n"
)

// movedFieldSaves are the ways a move of the type can be split into saves. The
// last save of each changes the file of the methods.
func movedFieldSaves() map[string][]map[string]string {
	const from, to = "pkg/shapes/box.go", "pkg/shapes/moved.go"
	ways := map[string][]map[string]string{
		"in one save":             {{from: linkOther, to: movedFieldType}},
		"new file first":          {{to: movedFieldType}, {from: linkOther}},
		"old file first":          {{from: linkOther}, {to: movedFieldType}},
		"file renamed":            {{from: "", to: movedFieldType}},
		"renamed, new name first": {{to: movedFieldType}, {from: ""}},
		"renamed, old name first": {{from: ""}, {to: movedFieldType}},
	}
	for name := range ways {
		ways[name] = append(ways[name], map[string]string{"pkg/shapes/methods.go": movedFieldMethods + "\nfunc (b *Box) Half() int { return b.Size / 2 }\n"})
	}
	return ways
}

// The uses of a field in other files follow its type when that moves to another
// file, and after every save on the way they are those of a new index.
func TestFieldUsesFollowATypeToAnotherFile(t *testing.T) {
	ofField := func(edges []string) []string {
		return slices.DeleteFunc(slices.Clone(edges), func(e string) bool { return !strings.Contains(e, "Size @") })
	}
	for name, saves := range movedFieldSaves() {
		for _, others := range []bool{false, true} {
			for _, way := range []string{"batch", "watched"} {
				t.Run(fmt.Sprintf("%s/others=%t/%s", name, others, way), func(t *testing.T) {
					r := newLinkRepo(t, movedFieldFiles(others))
					users := []string{"methods.go::Box.Area -reads", "methods.go::Box.Grow -writes", "use.go::Use -reads"}
					for _, user := range users {
						r.requireEdge("repo/pkg/shapes/" + user + "-> repo/pkg/shapes/box.go::Box.Size")
					}
					for i, changed := range saves {
						if way == "batch" {
							r.save(changed)
						} else {
							for path, content := range changed {
								if r.files[path] = content; content == "" {
									delete(r.files, path)
								}
								r.write(path)
							}
							for _, path := range slices.Sorted(maps.Keys(changed)) {
								_, err := r.mi.GetIndexer("repo").incrementalPointWatcherPath(r.root, filepath.Join(r.root, path))
								require.NoError(t, err)
							}
						}
						fresh, got := newLinkRepo(t, r.files).edges(), r.edges()
						t.Logf("after save %d of %d:\n%s", i+1, len(saves), strings.Join(ofField(got), "\n"))
						assert.Equal(t, ofField(fresh), ofField(got), "links of the field after save %d of %d", i+1, len(saves))
						assert.Equal(t, fresh, got, "all links after save %d of %d", i+1, len(saves))
					}
					for _, user := range users {
						r.requireEdge("repo/pkg/shapes/" + user + "-> repo/pkg/shapes/moved.go::Box.Size")
					}
				})
			}
		}
	}
}

// The same in a linked worktree, whose saves write layers over the shared index.
func TestWorktreeFieldUsesFollowATypeToAnotherFile(t *testing.T) {
	rows := func(r graph.Reader) (field, all []string) {
		for kind, ids := range collectKindParityRows(r).edges {
			for _, id := range ids {
				all = append(all, kind+" "+id)
				if strings.Contains(id, "Size|") {
					field = append(field, kind+" "+id)
				}
			}
		}
		slices.Sort(field)
		slices.Sort(all)
		return field, all
	}
	for name, saves := range movedFieldSaves() {
		for _, others := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/others=%t", name, others), func(t *testing.T) {
				f, _, l := mcpChainFixture(t, movedFieldFiles(others), false)
				var field []string
				for i, changed := range append([]map[string]string{nil}, saves...) {
					if changed != nil {
						mcpEdit(t, l, f, func() {
							for path, content := range changed {
								if content == "" {
									require.NoError(t, os.Remove(filepath.Join(f.worktree, path)))
								} else {
									builderWriteFile(t, f.worktree, path, content)
								}
							}
						})
					}
					view := chainMaterialize(t, f)
					var all []string
					field, all = rows(view.Reader)
					view.Close()
					freshField, freshAll := rows(kindParityClean(t, fmt.Sprintf("moved-field-%d", i), f.worktree, builderIndex))
					t.Logf("after save %d of %d:\n%s", i, len(saves), strings.Join(field, "\n"))
					assert.Equal(t, freshField, field, "links of the field after save %d of %d", i, len(saves))
					assert.Equal(t, freshAll, all, "all links after save %d of %d", i, len(saves))
				}
				for _, user := range []string{"reads methods.go::Box.Area", "writes methods.go::Box.Grow", "reads use.go::Use"} {
					kind, from, _ := strings.Cut(user, " ")
					want := fmt.Sprintf("%s %s/pkg/shapes/%s>%s/pkg/shapes/moved.go::Box.Size|", kind, builderRepoPrefix, from, builderRepoPrefix)
					require.True(t, slices.ContainsFunc(field, func(row string) bool { return strings.HasPrefix(row, want) }), "no link %s", want)
				}
			})
		}
	}
}

// A type stops satisfying an interface when a save takes away one of its
// methods or adds one to the interface, though its own file is not read again.
func TestSaveDropsWhatATypeNoLongerImplements(t *testing.T) {
	const (
		pkg    = "package shapes\n"
		area   = "\nfunc (b *Box) Area() int { return 1 }\n"
		double = "\nfunc (b *Box) Double() int { return 2 }\n"
		base   = "\ntype Base struct{}\n\nfunc (Base) Double() int { return 0 }\n"
		shape  = "\ntype Shape interface {\n\tArea() int\n\tDouble() int\n}\n"
	)
	for name, saves := range map[string][]map[string]string{
		"one method removed":           {{"methods.go": pkg + double}},
		"both methods removed":         {{"methods.go": pkg}},
		"method renamed":               {{"methods.go": pkg + strings.Replace(area, "Area", "Size", 1) + double}},
		"methods' file removed":        {{"methods.go": ""}},
		"method moved to another file": {{"methods.go": pkg + double, "more.go": pkg + area}},
		"method removed and back":      {{"methods.go": pkg + double}, {"methods.go": pkg + area + double}},
		"overridden method removed":    {{"base.go": pkg + "\ntype Base struct{}\n"}},
		"method added to interface":    {{"shape.go": pkg + strings.Replace(shape, "Area() int", "Area() int\n\tTriple() int", 1)}},
		"method added and taken back":  {{"shape.go": pkg + strings.Replace(shape, "Area() int", "Area() int\n\tTriple() int", 1)}, {"shape.go": pkg + shape}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLinkRepo(t, map[string]string{
				"go.mod":     "module example.test/shapes\n\ngo 1.24\n",
				"box.go":     pkg + "\ntype Box struct{ Base }\n",
				"base.go":    pkg + base,
				"methods.go": pkg + area + double,
				"shape.go":   pkg + shape,
			})
			r.requireEdge("repo/box.go::Box -implements-> repo/shape.go::Shape")
			r.requireEdge("repo/methods.go::Box.Double -overrides-> repo/base.go::Base.Double")
			for _, changed := range saves {
				r.save(changed)
			}
			r.requireFresh()
		})
	}
}

// The same in a linked worktree, whose type and link are rows of the shared
// index: the link goes from the worktree's view and stays in the shared one.
func TestWorktreeSaveDropsWhatATypeNoLongerImplements(t *testing.T) {
	const (
		dir  = "pkg/shapes/"
		box  = builderRepoPrefix + "/" + dir + "box.go::Box"
		want = builderRepoPrefix + "/" + dir + "shape.go::Shape"
	)
	links := func(r graph.Reader) int {
		n := 0
		for _, e := range r.GetOutEdges(box) {
			if e.Kind == graph.EdgeImplements && e.To == want {
				n++
			}
		}
		return n
	}
	for name, edit := range map[string][3]string{
		"method removed":            {"methods.go", "Double() int { return 2 * b.Area() }", "Size() int { return 2 }"},
		"method added to interface": {"shape.go", "Area() int", "Area() int\n\tTriple() int"},
	} {
		t.Run(name, func(t *testing.T) {
			files := linkFiles(dir)
			f, _, l := mcpChainFixture(t, files, false)
			shared := collectKindParityRows(f.store)
			require.Equal(t, 1, links(f.store))
			view := chainMaterialize(t, f)
			require.Equal(t, 1, links(view.Reader))
			view.Close()

			path, original := dir+edit[0], files[dir+edit[0]]
			for _, content := range []string{strings.Replace(original, edit[1], edit[2], 1), original} {
				out := mcpEdit(t, l, f, func() { builderWriteFile(t, f.worktree, path, content) })
				view = chainMaterialize(t, f)
				if content == original {
					require.Equal(t, 1, links(view.Reader), "after taking the edit back")
				} else {
					require.Zero(t, links(view.Reader))
				}
				kindParityCheck(t, name, f.worktree, view.Reader, generationCovered(t, f.store, out.DirtyGenerationID), []string{path})
				view.Close()
				require.Equal(t, shared, collectKindParityRows(f.store), "the shared index changed")
			}
		})
	}
}

// The result of a call into another module, passed on to a function outside the
// repository or to a builtin, stays an argument of the same function. A save
// links the inner call first, and its target names no repository.
func TestSaveKeepsArgumentsOfOutsideFunctions(t *testing.T) {
	const use = "package use\n\nimport (\n\t\"strings\"\n\n\t\"example.org/names\"\n)\n\nfunc Use(id string) bool {\n\tif len(names.Of(id)) == 0 {\n\t\treturn false\n\t}\n\treturn strings.HasPrefix(names.Of(id), \"a\")\n}\n"
	r := newLinkRepo(t, map[string]string{"go.mod": "module example.test/use\n\ngo 1.24\n", "use.go": use})
	for _, added := range []string{"\nfunc Added() {}\n", ""} {
		r.save(map[string]string{"use.go": use + added})
		r.requireEdge("dep::example.org/names::Of -arg_of-> repo::stdlib::strings::HasPrefix")
		r.requireEdge("dep::example.org/names::Of -arg_of-> repo::builtin::go::len")
		r.requireFresh()
	}
}

// The compiler pass confirms the links of an index and takes none back. A
// type that embeds nothing cannot have the removed method; one that embeds
// something may, so its confirmed link stays.
func TestSaveDropsAConfirmedLinkOnlyWhenItIsDisproved(t *testing.T) {
	for typ, kept := range map[string]bool{"struct{}": false, "struct{ Base }": true} {
		t.Run(typ, func(t *testing.T) {
			r := newLinkRepo(t, map[string]string{
				"box.go":     "package shapes\n\ntype Box " + typ + "\n",
				"base.go":    "package shapes\n\ntype Base struct{}\n\nfunc (Base) Area() int { return 0 }\n",
				"methods.go": "package shapes\n\nfunc (b *Box) Area() int { return 1 }\n",
				"shape.go":   "package shapes\n\ntype Shape interface{ Area() int }\n",
			})
			link := func() *graph.Edge {
				for _, e := range r.store.GetOutEdges("repo/box.go::Box") {
					if e.Kind == graph.EdgeImplements && e.To == "repo/shape.go::Shape" {
						return e
					}
				}
				return nil
			}
			confirmed := link()
			require.NotNil(t, confirmed)
			semantic.ConfirmEdge(confirmed, "go-types")
			r.store.PersistEdgeAttributesBatch([]*graph.Edge{confirmed})
			require.Equal(t, graph.OriginLSPDispatch, link().Origin)
			r.save(map[string]string{"methods.go": linkOther})
			require.Equal(t, kept, link() != nil)
		})
	}
}

// The deletion of a single file, as the watcher reports it.
func TestDeletedTypeFileLeavesTheLinksToTheMovedType(t *testing.T) {
	files := linkFiles("")
	files["methods.go"] = "package shapes\n\nfunc (b *Box) Area() int { return 1 }\n\nfunc (b *Box) Double() int { return 2 }\n"
	r := newLinkRepo(t, files)
	r.save(map[string]string{"moved.go": linkType})
	delete(r.files, "box.go")
	r.write("box.go")
	_, _, err := r.mi.incrementalEvictRepoRaw("repo", "box.go")
	require.NoError(t, err)
	r.requireFresh()
}

// A component's file is saved; the file that renders it is not.
func TestSaveKeepsTheLinkToARenderedComponent(t *testing.T) {
	r := newLinkRepo(t, map[string]string{
		"button.tsx": "export function Button() {\n  return <b>ok</b>;\n}\n",
		"page.tsx":   "import { Button } from './button';\n\nexport function Page() {\n  return <Button />;\n}\n",
	})
	r.requireEdge("repo/page.tsx::Page -renders_child-> repo/button.tsx::Button")
	r.save(map[string]string{"button.tsx": noted(r.files["button.tsx"])})
	r.requireFresh()
}

// The members a fragment of a partial C# class declares belong to the class's
// first fragment, whose file is the one saved.
func TestSaveKeepsTheMembersOfAPartialClass(t *testing.T) {
	r := newLinkRepo(t, map[string]string{
		"A.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n}\n",
		"B.cs": "namespace App;\n\npublic interface IHalf { int Half(); }\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
	})
	const link = "repo/B.cs::Box.Half -member_of-> repo/A.cs::Box"
	r.requireEdge(link)
	r.save(map[string]string{"A.cs": noted(r.files["A.cs"])})
	r.requireEdge(link)
}

// Links an earlier version lost or misdirected come back when an update
// derives every Go file again, though no file changed.
func TestRestatedFilesRecoverTheLinksBetweenATypeAndItsMethods(t *testing.T) {
	r := newLinkRepo(t, linkFiles(""))
	want := r.edges()
	const area, double, box = "repo/methods.go::Box.Area", "repo/methods.go::Box.Double", "repo/box.go::Box"
	for _, e := range r.store.AllEdges() {
		switch {
		case e.Kind == graph.EdgeMemberOf && (e.From == area || e.From == double),
			e.Kind == graph.EdgeImplements, e.Kind == graph.EdgeSpawns, e.Kind == graph.EdgeTests:
			require.True(t, r.store.RemoveEdge(e.From, e.To, e.Kind))
			if e.From == double {
				wrong := *e
				wrong.To = "repo/methods.go::Box"
				r.store.AddBatch(nil, []*graph.Edge{&wrong})
			}
		}
	}
	r.requireEdge(double + " -member_of-> repo/methods.go::Box")
	require.False(t, slices.ContainsFunc(r.edges(), func(e string) bool {
		return strings.HasPrefix(e, area+" -member_of->") || strings.HasPrefix(e, box+" -implements->")
	}))

	last := extractorRestateVersions["go"]
	extractorRestateVersions["go"] = extractorVersions["go"]
	t.Cleanup(func() { extractorRestateVersions["go"] = last })
	state, found, err := r.store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
	older := extractorVersionsSnapshot()
	older["go"]--
	encoded, err := json.Marshal(older)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, r.store.SetRepoIndexState(state))

	prior := r.mi.GetIndexer("repo").FileMtimes()
	r.open()
	_, err = r.mi.ReconcileRepoCtx(t.Context(), r.entry(), prior)
	require.NoError(t, err)
	require.Equal(t, want, r.edges())
}

// Saves in a linked worktree, which write a layer over the shared index: the
// type's file, a method's file and the interface's file in turn.
func TestWorktreeSaveKeepsTheLinksBetweenATypeAndItsMethods(t *testing.T) {
	const dir = "pkg/shapes/"
	files := linkFiles(dir)
	f, _, l := mcpChainFixture(t, files, false)
	var saved []string
	for _, name := range []string{"box.go", "methods.go", "shape.go"} {
		path := dir + name
		files[path] = noted(files[path])
		out := mcpEdit(t, l, f, func() { builderWriteFile(t, f.worktree, path, files[path]) })
		saved = append(saved, path)
		view := chainMaterialize(t, f)
		var owners []string
		for _, e := range view.Reader.GetOutEdges(builderRepoPrefix + "/" + dir + "methods.go::Box.Area") {
			if e.Kind == graph.EdgeMemberOf {
				owners = append(owners, e.To)
			}
		}
		require.Equal(t, []string{builderRepoPrefix + "/" + dir + "box.go::Box"}, owners, "after saving %s", name)
		kindParityCheck(t, "member-links/"+name, f.worktree, view.Reader,
			generationCovered(t, f.store, out.DirtyGenerationID), saved)
		view.Close()
	}
}

// A test keeps its links to the functions of another module when a save changes
// a function it also calls. The calls themselves end at the package by then.
func TestSaveKeepsTestLinksIntoOtherModules(t *testing.T) {
	const lib = "package shapes\n\nfunc Size() int { return 1 }\n"
	r := newLinkRepo(t, map[string]string{
		"go.mod": "module example.test/shapes\n\ngo 1.24\n", "lib.go": lib,
		"lib_test.go": "package shapes\n\nimport (\n\t\"testing\"\n\n\t\"example.org/check\"\n)\n\nfunc TestSize(t *testing.T) {\n\tcheck.Equal(t, 1, Size())\n\tcheck.True(t, Size() > 0)\n}\n",
	})
	for _, content := range []string{lib + "\nfunc Added() {}\n", lib} {
		r.save(map[string]string{"lib.go": content})
		r.requireEdge("repo/lib_test.go::TestSize -tests-> dep::example.org/check::Equal")
		r.requireEdge("repo/lib_test.go::TestSize -tests-> dep::example.org/check::True")
		r.requireFresh()
	}
}
