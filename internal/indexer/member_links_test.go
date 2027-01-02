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
	registry.Register(languages.NewJavaScriptExtractor())
	registry.Register(languages.NewPythonExtractor())
	registry.Register(languages.NewCSharpExtractor())
	registry.Register(languages.NewRustExtractor())
	registry.Register(languages.NewSwiftExtractor())
	registry.Register(languages.NewJavaExtractor())
	registry.Register(languages.NewPHPExtractor())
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

// movedFieldForms are packages that use a field of Box in other files than the
// one that declares it, by what else has the field's name. A method as the only
// one is missing: a use in a call or a return then loses its type.
func movedFieldForms() map[string]map[string]string {
	form := func(extra map[string]string) map[string]string {
		files := map[string]string{
			"go.mod":                "module example.test/shapes\n\ngo 1.24\n",
			"pkg/shapes/box.go":     movedFieldType,
			"pkg/shapes/methods.go": movedFieldMethods,
			"pkg/shapes/use.go":     "package shapes\n\nfunc Use(b *Box) int { return b.Size }\n",
			"app/app.go":            "package app\n\nimport \"example.test/shapes/pkg/shapes\"\n\nfunc Run(b *shapes.Box) int { return b.Size }\n",
		}
		maps.Copy(files, extra)
		return files
	}
	forms := map[string]map[string]string{
		"a field of the package": form(map[string]string{
			"pkg/shapes/crate.go": "package shapes\n\ntype Crate struct{ Size int }\n\nfunc (c Crate) Holds(b *Box) int { return b.Size }\n\nfunc (c Crate) Room() int { return c.Size }\n",
			"pkg/shapes/print.go": "package shapes\n\nimport \"fmt\"\n\nfunc Print(b *Box) { fmt.Println(b.Size) }\n",
		}),
		"a field of an equally named type": form(map[string]string{
			"lib/boxes/box.go": "package boxes\n\ntype Box struct{ Size int }\n\nfunc Width(b *Box) int { return b.Size }\n",
			"web/web.go":       "package web\n\nimport \"example.test/shapes/lib/boxes\"\n\nfunc Show(b *boxes.Box) int { return b.Size }\n",
		}),
		"a field of an equally named type and package": form(map[string]string{
			"lib/shapes/box.go": "package shapes\n\ntype Box struct{ Size int }\n\nfunc Width(b *Box) int { return b.Size }\n",
		}),
	}
	method := maps.Clone(forms["a field of the package"])
	method["pkg/shapes/ring.go"] = "package shapes\n\ntype Ring struct{}\n\nfunc (r Ring) Size() int { return 0 }\n"
	forms["a field and a method of the package"] = method
	return forms
}

const (
	movedFieldType    = "package shapes\n\ntype Box struct{ Size int }\n\nfunc NewBox() *Box { return &Box{Size: 1} }\n"
	movedFieldMethods = "package shapes\n\nfunc (b *Box) Area() int { return b.Size }\n\nfunc (b *Box) Grow() { b.Size = 2 }\n"
	movedFieldFrom    = "pkg/shapes/box.go"
	movedFieldTo      = "pkg/shapes/moved.go"
)

// movedFieldSaves are the ways to take the type out of its file in one save and
// to declare it in a later one, with a save of its users, a save of another
// field of that name or a restart (nil) in between.
func movedFieldSaves() map[string][]map[string]string {
	gone, there := map[string]string{movedFieldFrom: linkOther}, map[string]string{movedFieldTo: movedFieldType}
	users := map[string]string{
		"pkg/shapes/methods.go": movedFieldMethods + linkNote,
		"app/app.go":            "package app\n\nimport \"example.test/shapes/pkg/shapes\"\n\nfunc Run(b *shapes.Box) int { return b.Size }\n" + linkNote,
	}
	return map[string][]map[string]string{
		"old file first":          {gone, there},
		"renamed, old name first": {{movedFieldFrom: ""}, there},
		"back to its file":        {gone, {movedFieldFrom: movedFieldType}},
		"users saved in between":  {gone, users, there},
		"another field between":   {gone, {"pkg/shapes/disc.go": "package shapes\n\ntype Disc struct{ Size int }\n"}, there},
		"restart in between":      {gone, nil, there},
	}
}

// The uses of a field in other files find it again when their type is declared
// in a later save than the one that took it away. Links of other uses of that
// name stay.
func TestFieldUsesFindATypeDeclaredInALaterSave(t *testing.T) {
	uses := func(r *linkRepo, form, name string) []string {
		return slices.DeleteFunc(r.edges(), func(e string) bool {
			// Here the use in app stays open while the type is missing: its package
			// has no field of that name, and no other type is called Box. A save that
			// links an open use doesn't derive its accesses_field row, whichever file
			// declares the field.
			if form == "a field of the package" && strings.HasPrefix(e, "repo/app/app.go::Run -accesses_field-> ") {
				return true
			}
			// Here the use in app is one row with the function value of its line while
			// the type is missing, and the value's row stays. Only a save that reads the
			// file again brings the use back.
			if form == "a field and a method of the package" && name != "renamed, old name first" && name != "users saved in between" &&
				strings.HasPrefix(e, "repo/app/app.go::Run -") && !strings.Contains(e, " -references-> ") {
				return true
			}
			return !strings.Contains(e, ".Size @") || !slices.ContainsFunc([]string{"reads", "writes", "references", "accesses_field"}, func(kind string) bool {
				return strings.Contains(e, " -"+kind+"-> ")
			})
		})
	}
	for form, files := range movedFieldForms() {
		for name, saves := range movedFieldSaves() {
			for _, way := range []string{"batch", "watched"} {
				t.Run(form+"/"+name+"/"+way, func(t *testing.T) {
					r := newLinkRepo(t, files)
					for _, changed := range saves {
						switch {
						case changed == nil:
							prior := r.mi.GetIndexer("repo").FileMtimes()
							r.open()
							_, err := r.mi.ReconcileRepoCtx(t.Context(), r.entry(), prior)
							require.NoError(t, err)
						case way == "batch":
							r.save(changed)
						default:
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
					}
					require.Equal(t, uses(newLinkRepo(t, r.files), form, name), uses(r, form, name))
					to := " repo/" + slices.Sorted(maps.Keys(saves[len(saves)-1]))[0] + "::Box.Size"
					for _, use := range []string{"methods.go::Box.Area -reads->", "methods.go::Box.Grow -writes->", "use.go::Use -reads->"} {
						r.requireEdge("repo/pkg/shapes/" + use + to)
					}
				})
			}
		}
	}
}

// When a type moves in two saves (old file first), a field use in another
// package that declares its own struct with the same field name must move back
// to the relocated type's field, while the local struct's own use and a third
// package's equally named type stay put.
func TestMovedFieldUsesInAnotherPackageWithOwnStruct(t *testing.T) {
	fieldUses := func(repo *linkRepo) []string {
		return slices.DeleteFunc(repo.edges(), func(e string) bool {
			return !slices.ContainsFunc([]string{" -reads-> ", " -writes-> ", " -references-> "}, func(k string) bool {
				return strings.Contains(e, k)
			})
		})
	}
	t.Run("other package with own struct", func(t *testing.T) {
		files := map[string]string{
			"go.mod":                "module example.test/shapes\n\ngo 1.24\n",
			"pkg/shapes/box.go":     movedFieldType,
			"pkg/shapes/methods.go": movedFieldMethods,
			"pkg/shapes/use.go":     "package shapes\n\nfunc Use(b *Box) int { return b.Size }\n",
			"app/crate.go":          "package app\n\ntype Crate struct{ Size int }\n\nfunc Room(c Crate) int { return c.Size }\n",
			"app/app.go":            "package app\n\nimport \"example.test/shapes/pkg/shapes\"\n\nfunc Run(b *shapes.Box) int { return b.Size }\n",
		}
		r := newLinkRepo(t, files)
		r.save(map[string]string{movedFieldFrom: linkOther})
		r.save(map[string]string{movedFieldTo: movedFieldType})
		r.requireEdge("repo/app/app.go::Run -reads-> repo/pkg/shapes/moved.go::Box.Size")
		r.requireEdge("repo/app/crate.go::Room -reads-> repo/app/crate.go::Crate.Size")
		r.requireEdge("repo/pkg/shapes/methods.go::Box.Area -reads-> repo/pkg/shapes/moved.go::Box.Size")
		r.requireEdge("repo/pkg/shapes/use.go::Use -reads-> repo/pkg/shapes/moved.go::Box.Size")
		require.Equal(t, fieldUses(newLinkRepo(t, r.files)), fieldUses(r))
	})
	t.Run("third package keeps its own equally named type", func(t *testing.T) {
		files := map[string]string{
			"go.mod":                "module example.test/shapes\n\ngo 1.24\n",
			"pkg/shapes/box.go":     movedFieldType,
			"pkg/shapes/methods.go": movedFieldMethods,
			"pkg/shapes/use.go":     "package shapes\n\nfunc Use(b *Box) int { return b.Size }\n",
			"lib/boxes/box.go":      "package boxes\n\ntype Box struct{ Size int }\n\nfunc Width(b *Box) int { return b.Size }\n",
		}
		r := newLinkRepo(t, files)
		r.save(map[string]string{movedFieldFrom: linkOther})
		r.save(map[string]string{movedFieldTo: movedFieldType})
		r.requireEdge("repo/lib/boxes/box.go::Width -reads-> repo/lib/boxes/box.go::Box.Size")
		r.requireEdge("repo/pkg/shapes/methods.go::Box.Area -reads-> repo/pkg/shapes/moved.go::Box.Size")
		r.requireEdge("repo/pkg/shapes/use.go::Use -reads-> repo/pkg/shapes/moved.go::Box.Size")
		require.Equal(t, fieldUses(newLinkRepo(t, r.files)), fieldUses(r))
	})
}

// Even when {"", "", name} widens the candidate set to same-named fields in
// other packages, usesOfAddedFields orders candidates by ascending in-degree
// and drops any field whose incoming links would push total reads past
// maxAddedFieldLinks.
func TestAddedFieldRespectsLinkBudgetForCommonName(t *testing.T) {
	g := graph.New()
	added := &graph.Node{
		ID: "repo/pkg/shapes/moved.go::Box.Name", Name: "Name", Kind: graph.KindField,
		Language: "go", RepoPrefix: "repo", FilePath: "repo/pkg/shapes/moved.go",
		Meta: map[string]any{"receiver": "Box"},
	}
	local := &graph.Node{
		ID: "repo/app/crate.go::Crate.Name", Name: "Name", Kind: graph.KindField,
		Language: "go", RepoPrefix: "repo", FilePath: "repo/app/crate.go",
		Meta: map[string]any{"receiver": "Crate"},
	}
	noisy := &graph.Node{
		ID: "repo/noise/item.go::Item.Name", Name: "Name", Kind: graph.KindField,
		Language: "go", RepoPrefix: "repo", FilePath: "repo/noise/item.go",
		Meta: map[string]any{"receiver": "Item"},
	}
	g.AddNode(added)
	g.AddNode(local)
	g.AddNode(noisy)
	g.AddEdge(&graph.Edge{
		From: "repo/app/app.go::Run", To: local.ID, Kind: graph.EdgeReads,
		FilePath: "repo/app/app.go", Line: 5, Meta: map[string]any{"receiver_type": "Box"},
	})
	for i := range maxAddedFieldLinks {
		g.AddEdge(&graph.Edge{
			From: fmt.Sprintf("repo/noise/use_%d.go::F", i), To: noisy.ID, Kind: graph.EdgeReads,
			FilePath: fmt.Sprintf("repo/noise/use_%d.go", i), Line: 3, Meta: map[string]any{"receiver_type": "Box"},
		})
	}
	moves := usesOfAddedFields(g, map[string]struct{}{}, []*graph.Node{added}, func(*graph.Edge) bool { return true })
	require.Len(t, moves, 1, "low-degree local candidate must be moved while noisy field exceeding maxAddedFieldLinks is dropped")
	require.Equal(t, local.ID, moves[0].OldTo)
}

// A use that the type check confirmed stays with its target when a save adds a
// field that it may mean as well.
func TestAddedFieldLeavesConfirmedUses(t *testing.T) {
	r := newLinkRepo(t, movedFieldForms()["a field of the package"])
	r.save(map[string]string{movedFieldFrom: linkOther})
	const crate = "repo/pkg/shapes/crate.go::Crate.Size"
	confirmed := false
	for _, e := range r.store.GetInEdges(crate) {
		if e.From == "repo/pkg/shapes/use.go::Use" && e.Kind == graph.EdgeReads {
			confirmed = r.store.SetEdgeProvenance(e, graph.OriginLSPResolved)
		}
	}
	require.True(t, confirmed)
	r.save(map[string]string{movedFieldTo: movedFieldType})
	r.requireEdge("repo/pkg/shapes/use.go::Use -reads-> " + crate)
	r.requireEdge("repo/pkg/shapes/crate.go::Crate.Holds -reads-> repo/" + movedFieldTo + "::Box.Size")
}

// All fields a save adds share what it may read to look up their uses. Those
// that no longer fit are skipped, in the order of their IDs.
func TestAddedFieldsShareABudget(t *testing.T) {
	const many = "type T%d struct{ Many int }"
	names := "type First struct {\n"
	for i := range 256 { // maxAddedFieldNames
		names += fmt.Sprintf("\tF%d int\n", i)
	}
	for name, c := range map[string]struct{ common, file, with, target string }{
		"its name is common":                {"type T%d struct{ Size int }", "", "", "crate.go::Crate.Size"},
		"its type's name is common":         {"func F%d(Box int) int { return Box }", "", "", "crate.go::Crate.Size"},
		"its New function's name is common": {"func F%d(NewBox int) int { return NewBox }", "", "", "crate.go::Crate.Size"},
		"a common name before it":           {many, "pkg/shapes/first.go", "type First struct{ Many int }\n", "crate.go::Crate.Size"},
		"a common name after it":            {many, "pkg/shapes/second.go", "type Second struct{ Many int }\n", "moved.go::Box.Size"},
		"many names before it":              {many, "pkg/shapes/first.go", names + "}\n", "crate.go::Crate.Size"},
	} {
		t.Run(name, func(t *testing.T) {
			files := movedFieldForms()["a field of the package"]
			var b strings.Builder
			b.WriteString("package many\n")
			for i := range 3_073 { // maxAddedFieldNodes + 1
				fmt.Fprintf(&b, "\n"+c.common+"\n", i)
			}
			files["many/many.go"] = b.String()
			r := newLinkRepo(t, files)
			saves := movedFieldSaves()["old file first"]
			r.save(saves[0])
			r.requireEdge("repo/pkg/shapes/use.go::Use -reads-> repo/pkg/shapes/crate.go::Crate.Size")
			if c.file != "" {
				saves[1][c.file] = "package shapes\n\n" + c.with
			}
			r.save(saves[1])
			r.requireEdge("repo/pkg/shapes/use.go::Use -reads-> repo/pkg/shapes/" + c.target)
		})
	}
}

// A package gets a type with the name and the field of another package's. Its
// files that use the other one keep their links, however they come by the type.
func TestAddedFieldLeavesUsesOfAnotherPackagesType(t *testing.T) {
	const (
		lib   = "import \"example.test/shapes/lib\"\n\n"
		field = "::Config.Name"
	)
	for name, c := range map[string]struct{ target, use, more string }{
		"a parameter":                     {"lib/config.go", lib + "func Use(c *lib.Config) string { return c.Name }\n", ""},
		"a call argument":                 {"lib/config.go", "import (\n\t\"fmt\"\n\n\t\"example.test/shapes/lib\"\n)\n\nfunc Use(c *lib.Config) { fmt.Println(c.Name) }\n", ""},
		"a function of the other package": {"lib/config.go", lib + "func Use() string {\n\tc := lib.NewConfig()\n\treturn c.Name\n}\n", ""},
		"a function of its own package":   {"lib/config.go", "func Use() string {\n\tc := NewConfig()\n\treturn c.Name\n}\n", lib + "func NewConfig() *lib.Config { return lib.NewConfig() }\n"},
		"a method":                        {"lib/config.go", "func Use(m maker) string {\n\tc := m.NewConfig()\n\treturn c.Name\n}\n", lib + "type maker struct{}\n\nfunc (maker) NewConfig() *lib.Config { return lib.NewConfig() }\n"},
		"the root package":                {"config.go", "import \"example.test/shapes\"\n\nfunc Use(c *shapes.Config) string { return c.Name }\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			pkg := "lib"
			if c.target == "config.go" {
				pkg = "shapes"
			}
			r := newLinkRepo(t, map[string]string{
				"go.mod":         "module example.test/shapes\n\ngo 1.24\n",
				c.target:         "package " + pkg + "\n\ntype Config struct{ Name string }\n\nfunc NewConfig() *Config { return &Config{} }\n",
				"server/use.go":  "package server\n\n" + c.use,
				"server/more.go": "package server\n\n" + c.more,
			})
			link := "repo/server/use.go::Use -reads-> repo/" + c.target + field
			r.requireEdge(link)
			r.save(map[string]string{"server/config.go": "package server\n\ntype Config struct{ Name string }\n"})
			r.requireEdge(link)
		})
	}
}

// TestFieldUsesFindATypeDeclaredInALaterSave in a linked worktree, whose saves
// write layers over the shared index. The wrong links lie in a lower layer.
func TestWorktreeFieldUsesFindATypeDeclaredInALaterSave(t *testing.T) {
	uses := func(r graph.Reader) (out []string) {
		rows := collectKindParityRows(r).edges
		for _, kind := range []graph.EdgeKind{graph.EdgeReads, graph.EdgeWrites, graph.EdgeReferences, graph.EdgeAccessesField} {
			for _, id := range rows[string(kind)] {
				if strings.Contains(id, ".Size|") {
					out = append(out, string(kind)+" "+id)
				}
			}
		}
		return out
	}
	for form, files := range movedFieldForms() {
		for _, name := range []string{"old file first", "users saved in between"} {
			t.Run(form+"/"+name, func(t *testing.T) {
				f, _, l := mcpChainFixture(t, files, false)
				shared := collectKindParityRows(f.store)
				for _, changed := range movedFieldSaves()[name] {
					mcpEdit(t, l, f, func() {
						for path, content := range changed {
							builderWriteFile(t, f.worktree, path, content)
						}
					})
				}
				view := chainMaterialize(t, f)
				got := uses(view.Reader)
				view.Close()
				require.Equal(t, uses(kindParityClean(t, "moved-field", f.worktree, builderIndex)), got)
				for _, use := range []string{"reads %s/pkg/shapes/use.go::Use", "writes %s/pkg/shapes/methods.go::Box.Grow"} {
					want := fmt.Sprintf(use+">%[1]s/"+movedFieldTo+"::Box.Size|", builderRepoPrefix)
					require.True(t, slices.ContainsFunc(got, func(row string) bool { return strings.HasPrefix(row, want) }), "no link %s in %v", want, got)
				}
				require.Equal(t, shared, collectKindParityRows(f.store), "the shared index changed")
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
