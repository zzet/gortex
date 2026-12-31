//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// goFieldReadForms are the places a field is read from.
var goFieldReadForms = []string{
	"need := b.Size; _ = need",
	"var need int; need = b.Size; _ = need",
	"var need = b.Size; _ = need",
	"var need int = b.Size; _ = need",
	"x, y := b.Size, b.Name; _, _ = x, y",
	"_ = b.Size + 1",
	"need := 1; _ = need + b.Size",
	"if n := b.Size; n > 0 { _ = n }",
	"if b.Size > 0 { _ = 1 }",
	"_ = b.Size < c.Size",
	"_ = c.Size < b.Size",
	"for i := 0; i < b.Size; i++ { _ = i }",
	"for i := range b.Size { _ = i }",
	"switch b.Size { case 1: }",
	"arr := []int{1}; _ = arr[b.Size]",
	"p := &b.Size; _ = p",
	"print(b.Size)",
	"_ = []int{b.Size}",
	"if c != nil { return b.Size }",
	"_ = int64(b.Size)",
	"_ = struct{ N int }{N: b.Size}",
}

// goFieldWriteForms are the places a field is changed at.
var goFieldWriteForms = []string{"b.Size = 1", "b.Size++", "b.Size += 2"}

// goFieldReadSources returns the files of a project that reads the fields in
// every form, in a function, in a method of the type, in a method of another
// type and in another package, and the callers that must be listed.
func goFieldReadSources() (files map[string]string, size, crate []string) {
	var shapes, other strings.Builder
	shapes.WriteString("package shapes\n\ntype Box struct {\n\tSize int\n\tName string\n}\n\ntype Crate struct{ Size int }\n\ntype Shelf struct{}\n")
	other.WriteString("package store\n\nimport \"example.com/p/shapes\"\n")
	for i, form := range goFieldReadForms {
		fmt.Fprintf(&shapes, "\nfunc Func%d(b *Box, c *Crate) int {\n\t%s\n\treturn 0\n}\n", i, form)
		fmt.Fprintf(&shapes, "\nfunc (b *Box) Own%d(c *Crate) int {\n\t%s\n\treturn 0\n}\n", i, form)
		fmt.Fprintf(&shapes, "\nfunc (s *Shelf) Other%d(b *Box, c *Crate) int {\n\t%s\n\treturn 0\n}\n", i, form)
		fmt.Fprintf(&other, "\nfunc Far%d(b *shapes.Box, c *shapes.Crate) int {\n\t%s\n\treturn 0\n}\n", i, form)
		callers := []string{
			fmt.Sprintf("repo/shapes/shapes.go::Func%d", i), fmt.Sprintf("repo/shapes/shapes.go::Box.Own%d", i),
			fmt.Sprintf("repo/shapes/shapes.go::Shelf.Other%d", i), fmt.Sprintf("repo/store/store.go::Far%d", i),
		}
		size = append(size, callers...)
		if strings.Contains(form, "c.Size") {
			crate = append(crate, callers...)
		}
	}
	slices.Sort(size)
	slices.Sort(crate)
	return map[string]string{"shapes/shapes.go": shapes.String(), "store/store.go": other.String()}, size, crate
}

// Every use of a Go field is listed once, in a new index and after a save, with
// and without the type check.
func TestGoFieldReadFormsAreListed(t *testing.T) {
	files, size, crate := goFieldReadSources()
	for name, managers := range map[string]func() []*semantic.Manager{
		"without types": func() []*semantic.Manager { return nil },
		"with types":    func() []*semantic.Manager { return []*semantic.Manager{goTypesManager(t)} },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
			for path, body := range files {
				writeFileMk(t, filepath.Join(root, filepath.FromSlash(path)), body)
			}
			mi, store := fnValueSQLiteMultiIndexer(t, root, managers()...)
			check := func(when string) {
				t.Helper()
				require.Equal(t, size, goFieldReaders(store, "repo/shapes/shapes.go::Box.Size"), "Box.Size: %s", when)
				require.Equal(t, crate, goFieldReaders(store, "repo/shapes/shapes.go::Crate.Size"), "Crate.Size: %s", when)
			}
			check("new index")
			for _, path := range []string{"store/store.go", "shapes/shapes.go", "store/store.go"} {
				abs := filepath.Join(root, filepath.FromSlash(path))
				writeFile(t, abs, "// saved\n"+files[path])
				_, err := mi.IncrementalReindexRepo("repo", []string{abs})
				require.NoError(t, err)
				check("after a save of " + path)
			}
		})
	}
}

// The two fields of `b.Size < c.Size` do not depend on each other: a type that
// gains its field later, or loses it, leaves the link of the other alone.
func TestGoFieldReadsOfOneLineFollowTheirOwnType(t *testing.T) {
	const (
		box     = "package p\n\ntype Box struct{ Size int }\n"
		crate   = "package p\n\ntype Crate struct{ Size int }\n"
		without = "package p\n\ntype Crate struct{ Width int }\n"
		use     = "package p\n\nfunc less(c *Crate, b *Box) bool { return c.Size < b.Size }\n"
	)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
	writeFile(t, filepath.Join(root, "box.go"), box)
	writeFile(t, filepath.Join(root, "crate.go"), without)
	writeFile(t, filepath.Join(root, "use.go"), use)
	mi, store := fnValueSQLiteMultiIndexer(t, root)
	reader := []string{"repo/use.go::less"}
	require.Equal(t, reader, goFieldReaders(store, "repo/box.go::Box.Size"), "new index")
	for i, save := range []struct {
		file, body string
		crate      []string
	}{
		{"use.go", "// saved\n" + use, nil},
		{"box.go", "// saved\n" + box, nil},
		{"crate.go", crate, reader},
		{"box.go", box, reader},
		{"use.go", use, reader},
		{"crate.go", without, nil},
		{"box.go", "// saved\n" + box, nil},
		{"crate.go", crate, reader},
	} {
		path := filepath.Join(root, save.file)
		writeFile(t, path, save.body)
		_, err := mi.IncrementalReindexRepo("repo", []string{path})
		require.NoError(t, err)
		require.Equal(t, reader, goFieldReaders(store, "repo/box.go::Box.Size"), "Box.Size: save %d", i)
		require.Equal(t, save.crate, goFieldReaders(store, "repo/crate.go::Crate.Size"), "Crate.Size: save %d", i)
	}
}

// A read of a field that is not in the index stays open. It is no use of a
// method of that name in a package that the file does not import.
func TestGoFieldReadIsNoGuessAtAMethod(t *testing.T) {
	const (
		method = "repo/names/names.go::Builtin.Names"
		body   = "package p\n\nimport \"example.com/elsewhere\"\n\nfunc use() bool {\n\trow := elsewhere.Row()\n\treturn row.Names != nil\n}\n"
	)
	root := t.TempDir()
	path := filepath.Join(root, "p.go")
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
	writeFileMk(t, filepath.Join(root, "names", "names.go"), "package names\n\ntype Builtin struct{}\n\nfunc (Builtin) Names() []string { return nil }\n")
	writeFile(t, path, body)
	mi, store := fnValueSQLiteMultiIndexer(t, root)
	links := func() []string {
		return slices.DeleteFunc(goFieldReaders(store, method), func(from string) bool { return from != "repo/p.go::use" })
	}
	require.NotNil(t, store.GetNode(method))
	require.Empty(t, links(), "new index")
	writeFile(t, path, "// saved\n"+body)
	_, err := mi.IncrementalReindexRepo("repo", []string{path})
	require.NoError(t, err)
	require.Empty(t, links(), "after a save")
}

// A change of a Go field is listed once as a write, and not as a read, with and
// without the type check.
func TestGoFieldWritesStayWrites(t *testing.T) {
	const field = "repo/box.go::Box.Size"
	var body strings.Builder
	body.WriteString("package p\n\ntype Box struct{ Size int }\n")
	want := make([]string, 0, len(goFieldWriteForms))
	for i, form := range goFieldWriteForms {
		fmt.Fprintf(&body, "\nfunc set%d(b *Box) {\n\t%s\n}\n", i, form)
		want = append(want, fmt.Sprintf("repo/box.go::set%d", i))
	}
	for name, managers := range map[string]func() []*semantic.Manager{
		"without types": func() []*semantic.Manager { return nil },
		"with types":    func() []*semantic.Manager { return []*semantic.Manager{goTypesManager(t)} },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "box.go")
			writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
			writeFile(t, path, body.String())
			mi, store := fnValueSQLiteMultiIndexer(t, root, managers()...)
			check := func(when string) {
				t.Helper()
				var writers []string
				for _, edge := range store.GetInEdges(field) {
					if edge.Kind == graph.EdgeWrites {
						writers = append(writers, edge.From)
					}
				}
				slices.Sort(writers)
				require.Equal(t, want, writers, "writes: %s", when)
				require.Empty(t, goFieldReaders(store, field), "reads: %s", when)
			}
			check("new index")
			writeFile(t, path, "// saved\n"+body.String())
			_, err := mi.IncrementalReindexRepo("repo", []string{path})
			require.NoError(t, err)
			check("after a save")
		})
	}
}

// goFieldReaders returns the caller of every read of the field, one entry a link.
func goFieldReaders(store graph.Store, field string) (from []string) {
	for _, edge := range store.GetInEdges(field) {
		if edge.Kind == graph.EdgeReads || edge.Kind == graph.EdgeReferences {
			from = append(from, edge.From)
		}
	}
	slices.Sort(from)
	return from
}
