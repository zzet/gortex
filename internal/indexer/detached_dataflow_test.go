//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// detachedDataflowTree has a file whose dataflow edges touch no node of its
// own: a field and a function of types.go feed each other in use.go. Bump's
// argument starts at a placeholder, which is no node at all, and the save
// itself binds the start of Pass's argument.
func detachedDataflowTree() map[string]string {
	return map[string]string{
		"go.mod":     "module example.com/detached\n\ngo 1.22\n",
		"a/types.go": detachedDataflowTypes("func Prefix(id string) string {\n\treturn id\n}\n\n"),
		"a/use.go":   detachedDataflowUse(0),
		"a/other.go": "package a\n\nfunc Other(n *Node) string {\n\treturn Prefix(n.Alias)\n}\n",
	}
}

// detachedDataflowTypes is types.go with the given declaration of Prefix.
func detachedDataflowTypes(prefix string) string {
	return "package a\n\ntype Node struct {\n\tID    string\n\tAlias string\n}\n\nvar Last string\n\n" + prefix +
		"type Box struct{ n int }\n\nfunc (b *Box) Set(v int) {\n\tb.n = v\n}\n"
}

// detachedDataflowUse is use.go with its statements lines further down. Its
// functions are too short for a clone signature, which a layer does not compute.
func detachedDataflowUse(lines int) string {
	return "package a\n\nfunc Use(n *Node) {\n" + strings.Repeat("\t// moved\n", lines) +
		"\tLast = Prefix(n.ID)\n}\n\n" +
		"func Pair(n *Node) {\n\tn.ID, n.Alias = Prefix(n.ID), Prefix(n.Alias)\n}\n\n" +
		"func Again(n *Node) {\n\tn.Alias = Prefix(n.Alias)\n}\n\n" +
		"func Bump(b *Box) {\n\tb.Set(b.n + 1)\n}\n\n" +
		"func Twice(v int) int {\n\treturn v * 2\n}\n\nfunc Apply(f func(int) int) {}\n\nfunc Pass() {\n\tApply(Twice)\n}\n\n" +
		"func Local(n *Node) string {\n\tp := Prefix(n.ID)\n\t_ = len(p)\n\treturn n.ID\n}\n"
}

// detachedDataflowRows renders the dataflow edges of r, and the kinds of
// those recorded in a file that holds neither end.
func detachedDataflowRows(r graph.Reader) (rows []string, detached map[graph.EdgeKind]int) {
	detached = map[graph.EdgeKind]int{}
	inFile := func(id, path string) bool {
		n := r.GetNode(id)
		return n != nil && n.FilePath == path
	}
	for _, e := range r.AllEdges() {
		if e == nil || !graph.IsDataflowKind(e.Kind) {
			continue
		}
		rows = append(rows, builderRenderEdge(e))
		if from := r.GetNode(e.From); from != nil && !inFile(e.From, e.FilePath) && !inFile(e.To, e.FilePath) {
			detached[e.Kind]++
		}
	}
	slices.Sort(rows)
	return rows, detached
}

// A dataflow edge between two other files is recorded in the file that holds
// the call. Every save of that file must replace it, and deleting the file
// must remove it, while a row another pass records there stays.
func TestSavesReplaceDataflowEdgesBetweenOtherFiles(t *testing.T) {
	const use = "a/use.go"
	both := []string{use, "a/other.go"}
	steps := []struct {
		name  string
		paths []string // none takes the single-file fallback of a save
		use   string   // "" removes the file
	}{
		{"moved", []string{use}, detachedDataflowUse(1)},
		{"moved again", []string{use}, detachedDataflowUse(3)},
		{"fallback", nil, detachedDataflowUse(4)},
		{"batch", both, detachedDataflowUse(2)},
		{"back", []string{use}, detachedDataflowUse(0)},
		{"deleted", []string{use}, ""},
	}
	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			builderIsolateGit(t)
			dir := builderTempDir(t, "repo")
			builderWriteTree(t, dir, detachedDataflowTree())
			var store graph.Store = graph.New()
			if backend == "sqlite" {
				store = builderOpenStore(t, "saves")
			}
			idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
			defer idx.Close()
			idx.SetRepoPrefix(builderRepoPrefix)
			idx.SetWorkspaceID(builderRepoPrefix)
			idx.SetProjectID(builderRepoPrefix)
			if _, err := idx.Index(dir); err != nil {
				t.Fatal(err)
			}
			_, detached := detachedDataflowRows(store)
			for _, kind := range []graph.EdgeKind{graph.EdgeArgOf, graph.EdgeValueFlow, graph.EdgeReturnsTo} {
				if detached[kind] == 0 {
					t.Errorf("the fixture has no %s edge between other files: %v", kind, detached)
				}
			}
			if !slices.ContainsFunc(store.AllEdges(), func(e *graph.Edge) bool {
				return e.Kind == graph.EdgeArgOf && store.GetNode(e.From) == nil && strings.HasSuffix(e.To, "Box.Set#param:v")
			}) {
				t.Error("the fixture has no argument that starts at a placeholder and reaches a method's parameter")
			}
			foreign := &graph.Edge{
				From: builderGraphPath(builderRepoPrefix, "a/types.go"), To: builderGraphPath(builderRepoPrefix, "a/other.go"),
				Kind: graph.EdgeCoChange, FilePath: builderGraphPath(builderRepoPrefix, use), Origin: graph.OriginASTInferred,
			}
			store.AddEdge(foreign)
			for i, step := range steps {
				full := filepath.Join(dir, filepath.FromSlash(use))
				var err error
				if step.use == "" {
					err = os.Remove(full)
				} else {
					err = os.WriteFile(full, []byte(step.use), 0o644)
				}
				if err == nil && len(step.paths) > 1 {
					err = os.WriteFile(filepath.Join(dir, "a", "other.go"), []byte("package a\n\n// Other is moved.\nfunc Other(n *Node) string {\n\treturn Prefix(n.Alias)\n}\n"), 0o644)
				}
				if err != nil {
					t.Fatal(err)
				}
				if len(step.paths) == 0 {
					err = idx.indexFile(full, true)
				} else {
					_, err = idx.IncrementalReindexPaths(dir, step.paths)
				}
				if err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				clean := builderOpenStore(t, "clean")
				builderIndex(t, clean, dir)
				served, _ := detachedDataflowRows(store)
				whole, _ := detachedDataflowRows(clean)
				if !slices.Equal(served, whole) {
					t.Errorf("step %d %q: dataflow edges differ from a whole index\nserved:\n  %s\nwhole index:\n  %s",
						i, step.name, strings.Join(served, "\n  "), strings.Join(whole, "\n  "))
				}
				if i == 0 && !slices.ContainsFunc(store.GetOutEdges(foreign.From), func(e *graph.Edge) bool {
					return e.Kind == graph.EdgeCoChange && e.To == foreign.To && e.FilePath == foreign.FilePath
				}) {
					t.Errorf("step %d %q removed the edge another pass recorded in the file", i, step.name)
				}
			}
		})
	}
}

// A save of the file that holds both ends must move the edge with the callee's
// parameters, and leave none to a parameter or function that is gone. The edge
// lost with the function comes back when the file with the call is saved. So do
// the returns_to edges, which a changed declaration takes from its callers
// (#2776).
func TestSavingACalleeLeavesNoDataflowToALostParameter(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, detachedDataflowTree())
	store := builderOpenStore(t, "callee")
	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	defer idx.Close()
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	if _, err := idx.Index(dir); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name, prefix string
		whole        bool // the edges are those of a whole index
	}{
		{"second field of a name", "type Extra struct{ ID string }\n\nfunc Prefix(id string) string {\n\treturn id\n}\n\n", true},
		{"renamed", "func Prefix(name string) string {\n\treturn name\n}\n\n", true},
		{"second parameter", "func Prefix(first string, more ...int) string {\n\treturn first\n}\n\n", true},
		{"reordered", "func Prefix(more int, first string) string {\n\treturn first\n}\n\n", true},
		{"no parameter", "func Prefix() string {\n\treturn Last\n}\n\n", true},
		{"removed", "", false},
		{"restored", "func Prefix(id string) string {\n\treturn id\n}\n\n", false},
		{"callers saved", "", true},
	} {
		saved := map[string]string{"a/types.go": detachedDataflowTypes(step.prefix)}
		if step.name == "callers saved" {
			saved = map[string]string{
				"a/use.go":   detachedDataflowUse(1),
				"a/other.go": "package a\n\n// Other is moved.\nfunc Other(n *Node) string {\n\treturn Prefix(n.Alias)\n}\n",
			}
		}
		for path, content := range saved {
			if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(path)), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := idx.IncrementalReindexPaths(dir, []string{path}); err != nil {
				t.Fatalf("%s: %v", step.name, err)
			}
		}
		for _, e := range store.AllEdges() {
			if graph.IsDataflowKind(e.Kind) && !graph.IsUnresolvedTarget(e.To) && !graph.IsStub(e.To) && store.GetNode(e.To) == nil {
				t.Errorf("%s: an edge ends at no node: %s", step.name, builderRenderEdge(e))
			}
		}
		if !step.whole {
			continue
		}
		clean := builderOpenStore(t, "clean")
		builderIndex(t, clean, dir)
		served, _ := detachedDataflowRows(store)
		whole, _ := detachedDataflowRows(clean)
		if step.name != "callers saved" {
			returned := func(row string) bool { return strings.Contains(row, "Kind:"+string(graph.EdgeReturnsTo)+" ") }
			served, whole = slices.DeleteFunc(served, returned), slices.DeleteFunc(whole, returned)
		}
		if !slices.Equal(served, whole) {
			t.Errorf("%s: dataflow edges differ from a whole index\nserved:\n  %s\nwhole index:\n  %s",
				step.name, strings.Join(served, "\n  "), strings.Join(whole, "\n  "))
		}
	}
}

// A field that is used before it exists, then added together with a change of
// the file that uses it. The reference was unresolved before that save, so it
// binds after the file's other references. The argument that starts at it must
// start at the field and reach the parameter, without a second edge.
func TestArgumentStartsAtAFieldAddedInTheSameSave(t *testing.T) {
	const use = "package a\n\nfunc Use(n *Node) {\n\tDrop(n.ID)\n}\n"
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, map[string]string{
		"go.mod":     "module example.com/detached\n\ngo 1.22\n",
		"a/types.go": "package a\n\ntype Node struct{}\n",
		"a/keep.go":  "package a\n\nfunc Drop(id string) {}\n\nfunc Keep(id string) {}\n",
		"a/use.go":   use,
	})
	store := builderOpenStore(t, "field")
	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	defer idx.Close()
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	if _, err := idx.Index(dir); err != nil {
		t.Fatal(err)
	}
	saved := map[string]string{
		"a/types.go": "package a\n\ntype Node struct {\n\tID string\n}\n",
		"a/use.go":   strings.Replace(use, "Drop", "Keep", 1),
	}
	for path, content := range saved {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(path)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := idx.IncrementalReindexPaths(dir, []string{"a/types.go", "a/use.go"}); err != nil {
		t.Fatal(err)
	}
	clean := builderOpenStore(t, "clean")
	builderIndex(t, clean, dir)
	served, _ := detachedDataflowRows(store)
	whole, _ := detachedDataflowRows(clean)
	if !slices.ContainsFunc(clean.GetOutEdges(builderGraphPath(builderRepoPrefix, "a/types.go")+"::Node.ID"), func(e *graph.Edge) bool {
		return e.Kind == graph.EdgeArgOf && strings.HasSuffix(e.To, "Keep#param:id")
	}) {
		t.Fatalf("the fixture has no argument from the field to the parameter:\n  %s", strings.Join(whole, "\n  "))
	}
	if !slices.Equal(served, whole) {
		t.Errorf("dataflow edges differ from a whole index\nserved:\n  %s\nwhole index:\n  %s",
			strings.Join(served, "\n  "), strings.Join(whole, "\n  "))
	}
}

// Replacing those edges changes nothing for other files, so the save's receipt
// stays complete and its follow-up resolution stays exact.
func TestReplacingDetachedDataflowKeepsTheReceiptComplete(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, detachedDataflowTree())
	store := builderOpenStore(t, "receipt")
	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	defer idx.Close()
	if _, err := idx.Index(dir); err != nil {
		t.Fatal(err)
	}
	use := filepath.Join(dir, "a", "use.go")
	if err := os.WriteFile(use, []byte(detachedDataflowUse(1)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, receipt, _, err := idx.incrementalReindexPathsWithReceiptMode(dir, []string{use}, incrementalPathMode{})
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.Complete || !slices.Equal(receipt.ResolutionFiles(), []string{"a/use.go"}) {
		t.Fatalf("complete = %t (%s), resolution files %v; want a complete receipt for a/use.go",
			receipt.Complete, receipt.IncompleteReason, receipt.ResolutionFiles())
	}
}

// The same saves through working-tree layers: the served view equals a whole
// index after each.
func TestWorkingTreeLayersReplaceDataflowEdgesBetweenOtherFiles(t *testing.T) {
	f := newCoordinatorFixtureWithTree(t, detachedDataflowTree())
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	c.compaction.quiet = -1
	coordinatorReconcile(t, c)
	h := &replayHarness{f: f, c: c, sampleLimit: 40, clean: func(t *testing.T, label string) (graph.Reader, func()) {
		store := builderOpenStore(t, label)
		builderIndex(t, store, f.worktree)
		return store, nil
	}}
	o := newReplayOriginals(f.worktree)
	h.run(t, []replayStep{
		replayAddFile(o, "a/use.go", detachedDataflowUse(1)),
		replayAddFile(o, "a/use.go", detachedDataflowUse(3)),
		replayRemoveFile(o, "a/use.go"),
	})
}

func extensionOnlySources(lines int, declared bool) map[string]string {
	swift, cpp := "import Foundation\n", "#include \"base.hpp\"\n\ntemplate<class T> struct Foo {};\n"
	pad := strings.Repeat("\n", lines)
	if declared {
		swift += pad + "extension Int: P {}\n"
		cpp += pad + "template<> struct Foo<int> : Base {};\n"
	}
	return map[string]string{"a/ext.swift": swift, "a/spec.cpp": cpp}
}

func TestWorkingTreeLayersReplaceLinksOfTypesAFileOnlyExtends(t *testing.T) {
	tree := map[string]string{
		"a/ext.swift": extensionOnlySources(0, true)["a/ext.swift"],
		"a/p.swift":   "protocol P {}\n",
	}
	f := newCoordinatorFixtureWithTree(t, tree)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	c.compaction.quiet = -1
	coordinatorReconcile(t, c)
	h := &replayHarness{f: f, c: c, sampleLimit: 40, clean: func(t *testing.T, label string) (graph.Reader, func()) {
		store := builderOpenStore(t, label)
		builderIndex(t, store, f.worktree)
		return store, nil
	}}
	o := newReplayOriginals(f.worktree)
	h.run(t, []replayStep{
		replayAddFile(o, "a/ext.swift", extensionOnlySources(1, true)["a/ext.swift"]),
		replayAddFile(o, "a/ext.swift", extensionOnlySources(0, false)["a/ext.swift"]),
	})
}

func allEdgeRows(r graph.Reader) []string {
	var rows []string
	for _, e := range r.AllEdges() {
		if e != nil {
			rows = append(rows, builderRenderEdge(e))
		}
	}
	slices.Sort(rows)
	return rows
}

func TestSavesReplaceLinksOfTypesAFileOnlyExtends(t *testing.T) {
	paths := []string{"a/ext.swift", "a/spec.cpp"}
	steps := []struct {
		name     string
		lines    int
		declared bool
		suffix   string
		fallback bool
	}{
		{name: "unchanged", declared: true, fallback: true},
		{name: "edited below", declared: true, suffix: "\n// below\n"},
		{name: "moved", lines: 1, declared: true},
		{name: "moved, fallback", lines: 2, declared: true, fallback: true},
		{name: "removed"},
		{name: "restored", declared: true},
		{name: "removed, fallback", fallback: true},
	}
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	tree := extensionOnlySources(0, true)
	tree["a/p.swift"] = "protocol P {}\n"
	tree["a/base.hpp"] = "struct Base {};\n"
	builderWriteTree(t, dir, tree)
	store := builderOpenStore(t, "saves")
	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	defer idx.Close()
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	if _, err := idx.Index(dir); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"a/ext.swift::Int", "a/spec.cpp::Foo<int>"} {
		id := builderGraphPath(builderRepoPrefix, source)
		if store.GetNode(id) != nil || len(store.GetOutEdges(id)) == 0 {
			t.Errorf("the fixture has no link from a source with no symbol %s:\n  %s", id, strings.Join(allEdgeRows(store), "\n  "))
		}
	}
	for _, step := range steps {
		sources := extensionOnlySources(step.lines, step.declared)
		for _, path := range paths {
			if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(path)), []byte(sources[path]+step.suffix), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if step.fallback {
			for _, path := range paths {
				if err := idx.indexFile(filepath.Join(dir, filepath.FromSlash(path)), true); err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
			}
		} else if _, err := idx.IncrementalReindexPaths(dir, paths); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		clean := builderOpenStore(t, "clean")
		builderIndex(t, clean, dir)
		if served, whole := allEdgeRows(store), allEdgeRows(clean); !slices.Equal(served, whole) {
			t.Errorf("%s: links differ from a whole index\nonly served:\n  %s\nonly whole index:\n  %s", step.name,
				strings.Join(rowsMissingFrom(served, whole), "\n  "), strings.Join(rowsMissingFrom(whole, served), "\n  "))
		}
	}
}

func TestRemovingLinksOfAnExtendedTypeKeepsTheReceipt(t *testing.T) {
	builderIsolateGit(t)
	saves := map[string]func(*testing.T, *Indexer, string){
		"fallback save": func(t *testing.T, idx *Indexer, path string) {
			if err := os.WriteFile(path, []byte("import Foundation\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := idx.indexFile(path, true); err != nil {
				t.Fatal(err)
			}
		},
		"delete": func(t *testing.T, idx *Indexer, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			idx.EvictFile(path)
		},
	}
	for name, save := range saves {
		t.Run(name, func(t *testing.T) {
			dir := builderTempDir(t, "repo")
			builderWriteTree(t, dir, map[string]string{
				"a/ext.swift": extensionOnlySources(0, true)["a/ext.swift"],
				"a/p.swift":   "protocol P {}\n",
			})
			store := builderOpenStore(t, "receipt")
			idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
			defer idx.Close()
			idx.SetRepoPrefix(builderRepoPrefix)
			idx.SetWorkspaceID(builderRepoPrefix)
			idx.SetProjectID(builderRepoPrefix)
			if _, err := idx.Index(dir); err != nil {
				t.Fatal(err)
			}
			source := builderGraphPath(builderRepoPrefix, "a/ext.swift::Int")
			if len(store.GetOutEdges(source)) == 0 {
				t.Fatalf("the fixture has no link from %s", source)
			}
			token := store.BeginMutationReceipt()
			save(t, idx, filepath.Join(dir, "a", "ext.swift"))
			receipt := store.EndMutationReceipt(token)
			if left := store.GetOutEdges(source); len(left) != 0 {
				t.Fatalf("%d links of %s survived", len(left), source)
			}
			if !receipt.Complete {
				t.Fatalf("receipt incomplete: %s", receipt.IncompleteReason)
			}
		})
	}
}

func rowsMissingFrom(rows, other []string) []string {
	var out []string
	for _, row := range rows {
		if !slices.Contains(other, row) {
			out = append(out, row)
		}
	}
	return out
}
