//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// A save that declares a name once more leaves the calls alone that the type
// check has linked to another one. A guess is looked up again, and so is a call
// that may mean the new one. What a save links is what a new index links, but
// it may leave a call open, because it does not check the types again.
func TestAddedDeclarationKeepsConfirmedCalls(t *testing.T) {
	const (
		module = "module example.com/p\n\ngo 1.22\n"
		other  = "package p\n\ntype Other struct{}\n\nfunc (Other) Close() error { return nil }\n"

		asserted = "package p\n\ntype file struct{}\n\nfunc (*file) Close() error { return nil }\n\n" +
			"func Use(w any) {\n\tdefer w.(*file).Close()\n}\n"
		late     = "\ntype late struct{}\n\nfunc (*late) Close() error { return nil }\n"
		embedded = "package p\n\ntype Inner struct{}\n\nfunc (Inner) Close() error { return nil }\n\ntype Outer struct{ Inner }\n\n"
		own      = "\nfunc (Outer) Close() error { return nil }\n"
		named    = embedded + "func Use(o Outer) error {\n\treturn o.Close()\n}\n"
		unnamed  = embedded + "func Use(w any) error {\n\treturn w.(Outer).Close()\n}\n"
		twice    = "package p\n\nimport \"strings\"\n\nfunc Use(a, b string) string {\n\treturn strings.ToUpper(a) + strings.ToUpper(b)\n}\n"
		// Two ways to reach what an embedded type gained: the receiver embeds the
		// type that embeds the method's own, and the type that gained it is
		// embedded next to a deeper one.
		types     = "package p\n\ntype Inner struct{}\n\nfunc (Inner) Close() error { return nil }\n\ntype Outer struct{ Inner }\n"
		elsewhere = "package p\n\nfunc Use(w any) error {\n\treturn w.(Outer).Close()\n}\n"
		levels    = types + "\ntype Big struct{ Outer }\n\nfunc Use(b Big) error {\n\treturn b.Close()\n}\n"
		beside    = types + "\ntype Late struct{}\n\ntype Big struct {\n\tOuter\n\tLate\n}\n\nfunc Use(b Big) error {\n\treturn b.Close()\n}\n"
		wrapper   = "\ntype late struct{}\n\ntype wrapper struct{ late }\n"
		below     = "package p\n\ntype Inner struct{}\n\ntype Outer struct{ Inner }\n\nfunc (Outer) Close() error { return nil }\n\nfunc Use(w any) error {\n\treturn w.(Outer).Close()\n}\n"
		outside   = "package p\n\nimport \"os\"\n\ntype logFile struct{ *os.File }\n\nfunc Use(w any) error {\n\treturn w.(*logFile).Close()\n}\n"
		guessed   = "package p\n\ntype Mine struct{}\n\nfunc Use() {\n\tvar m Mine\n\tm.Close()\n}\n"
		// Two types of one name, in two packages.
		packageB  = "package b\n\ntype File struct{}\n\nfunc (*File) Close() error { return nil }\n"
		importing = "package p\n\nimport \"example.com/p/b\"\n\ntype File struct{}\n\nfunc Use(w any) error {\n\treturn w.(*b.File).Close()\n}\n"
		embedding = "package p\n\nimport \"example.com/p/b\"\n\ntype File struct{ b.File }\n\nfunc Use(w any) error {\n\treturn w.(*File).Close()\n}\n"
		plainB    = "package b\n\ntype File struct{}\n"
		besideB   = "package p\n\nimport (\n\t\"os\"\n\n\t\"example.com/p/b\"\n)\n\ntype logFile struct{ *os.File }\n\ntype late struct{ b.File }\n\nfunc Use(w any) error {\n\treturn w.(*logFile).Close()\n}\n"
		usesLog   = "package p\n\nfunc Use(w any) error {\n\treturn w.(*logFile).Close()\n}\n"
		declares  = "package p\n\nimport \"os\"\n\ntype File struct{}\n\ntype logFile struct{ *os.File }\n"
		ownFile   = "\nfunc (*File) Close() error { return nil }\n"

		file   = "8 repo/p.go::file.Close lsp_resolved"
		inner  = "10 repo/p.go::Inner.Close lsp_resolved"
		upper  = "6 ext::go:strings::ToUpper lsp_resolved"
		osFile = "8 ext::go:os::File.Close lsp_resolved"
		fileB  = "8 repo/b/other.go::File.Close lsp_resolved"
		guess  = "7 repo/other.go::Other.Close ast_inferred"
	)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0") // check the types of a project this small too
	// What other.go has before and after the save, if the project has it. It is
	// in the directory b if it belongs to that package.
	stays, grows := []string{other, other}, []string{other, other + late}
	for _, tc := range []struct {
		name, body, edited string
		other              []string
		// the line of a call, what it leads to, and how that was found
		before string
		after  []string
	}{
		{"another type", asserted, asserted + late, stays, file, []string{file}},
		{"a function", asserted, asserted + "\nfunc Close() {}\n", stays, file, []string{file}},
		{"a field", asserted, asserted + "\ntype late struct{ Close int }\n", stays, file, []string{file}},
		{"another type in another file", asserted, asserted + "\nfunc More() {}\n", grows, file, []string{file}},
		{"another type that another file declares", asserted, asserted + "\nfunc (*late) Close() error { return nil }\n",
			[]string{other + "\ntype late struct{}\n", other + "\ntype late struct{}\n"}, file, []string{file}},
		{"a type of the same name in another package", asserted, asserted + "\nfunc More() {}\n",
			[]string{"package b\n\ntype file struct{}\n", "package b\n\ntype file struct{}\n\nfunc (*file) Close() error { return nil }\n"},
			file, []string{file}},
		{"a type of the same name as the one of another package", importing, importing + ownFile, []string{packageB, packageB},
			fileB, []string{fileB}},
		{"the type's own in place of an embedded one of the same name", embedding, embedding + ownFile, []string{packageB, packageB},
			fileB, []string{"8 unresolved::*.Close "}},
		{"called twice on one line, in another module", twice, twice + "\ntype late struct{}\n\nfunc (late) ToUpper() {}\n", nil,
			upper, []string{upper}},
		{"called in the same function", asserted, asserted[:len(asserted)-2] + "\tw.(*late).Close()\n}\n" + late, stays,
			file, []string{"8 unresolved::*.Close ", "9 unresolved::*.Close "}},
		{"the type's own in place of an embedded one", named, named + own, nil,
			inner, []string{"10 repo/p.go::Outer.Close ast_resolved"}},
		{"the same where nothing names the type", unnamed, unnamed + own, nil, inner, []string{"10 unresolved::*.Close "}},
		{"the same with a type that embeds nothing any more", unnamed, strings.Replace(unnamed, "{ Inner }", "{ in Inner }", 1) + own, nil,
			inner, []string{"10 unresolved::*.Close "}},
		{"the same where another file declares the types", elsewhere, elsewhere + own, []string{types, types},
			"4 repo/other.go::Inner.Close lsp_resolved", []string{"4 unresolved::*.Close "}},
		{"an embedded type's own", levels, levels + own, nil,
			"12 repo/p.go::Inner.Close lsp_resolved", []string{"12 repo/p.go::Outer.Close ast_resolved"}},
		{"a type's that is embedded next to a deeper one", beside, beside + "\nfunc (Late) Close() error { return nil }\n", nil,
			"17 repo/p.go::Inner.Close lsp_resolved", []string{"17 repo/p.go::Late.Close ast_resolved"}},
		{"an unrelated type's that embeds another", asserted, asserted + wrapper + "\nfunc (wrapper) Close() error { return nil }\n", stays, file, []string{file}},
		{"an unrelated type's that is embedded", asserted, asserted + wrapper + "\nfunc (*late) Close() error { return nil }\n", stays, file, []string{file}},
		{"an unrelated type's next to an embedded one", unnamed, unnamed + wrapper + "\nfunc (wrapper) Close() error { return nil }\n", nil, inner, []string{inner}},
		{"a type's below the one that is meant", below, below + "\nfunc (Inner) Close() error { return nil }\n", nil,
			"10 repo/p.go::Outer.Close lsp_resolved", []string{"10 repo/p.go::Outer.Close lsp_resolved"}},
		{"a type's that embeds one outside the repository", outside, outside + "\nfunc (logFile) Close() error { return nil }\n", nil,
			osFile, []string{"8 repo/p.go::logFile.Close ast_inferred"}},
		{"the same where the repository has a type of that name too", outside, outside + "\nfunc (logFile) Close() error { return nil }\n",
			[]string{plainB, plainB}, osFile, []string{"8 repo/p.go::logFile.Close ast_inferred"}},
		{"the same where another file declares both", usesLog, usesLog + "\nfunc (logFile) Close() error { return nil }\n",
			[]string{declares, declares}, "4 ext::go:os::File.Close lsp_resolved", []string{"4 repo/p.go::logFile.Close ast_inferred"}},
		{"a type's that embeds one of another package of the repository", besideB, besideB + "\nfunc (late) Close() error { return nil }\n",
			[]string{plainB, plainB}, "14 ext::go:os::File.Close lsp_resolved", []string{"14 ext::go:os::File.Close lsp_resolved"}},
		{"a type's that embeds none outside the repository", outside, outside + late, nil, osFile, []string{osFile}},
		{"the one a guess stood for", guessed, guessed + "\nfunc (Mine) Close() {}\n", stays,
			guess, []string{"7 repo/p.go::Mine.Close ast_resolved"}},
	} {
		for _, entry := range []string{"batch", "file"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, "p.go")
				write := func(name, body string) {
					file := filepath.Join(root, name)
					require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
					require.NoError(t, os.WriteFile(file, []byte(body), 0o600))
				}
				otherFile := "other.go"
				if tc.other != nil && strings.HasPrefix(tc.other[0], "package b\n") {
					otherFile = "b/other.go"
				}
				write("go.mod", module)
				if tc.other != nil {
					write(otherFile, tc.other[0])
				}
				write("p.go", tc.body)
				index := func() (*MultiIndexer, graph.Store) {
					cm := newTestConfigManager(t)
					cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
					store := openTestSqlite(t)
					mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
					mi.SetSemanticManager(goTypesManager(t))
					_, err := mi.IndexAll()
					require.NoError(t, err)
					mi.ResetBatch()
					return mi, store
				}
				calls := func(store graph.Store) (out []string) {
					for _, edge := range store.GetOutEdges("repo/p.go::Use") {
						if edge.Kind == graph.EdgeCalls {
							out = append(out, fmt.Sprintf("%d %s %s", edge.Line, edge.To, edge.Origin))
						}
					}
					slices.Sort(out)
					return out
				}
				mi, store := index()
				require.Contains(t, calls(store), tc.before)
				for _, body := range []string{tc.edited, tc.edited + "\n// saved again\n"} {
					write("p.go", body)
					paths := []string{path}
					if tc.other != nil && tc.other[1] != tc.other[0] {
						write(otherFile, tc.other[1])
						paths = append(paths, filepath.Join(root, otherFile))
					}
					if entry == "batch" {
						_, err := mi.IncrementalReindexRepo("repo", paths)
						require.NoError(t, err)
					} else {
						for _, p := range paths {
							require.NoError(t, mi.GetIndexer("repo").IndexFile(p))
						}
					}
					require.Equal(t, tc.after, calls(store))
				}
				_, fresh := index()
				// Next to a link that the type check adds, a new index keeps the
				// open call or the guess it started from.
				links, confirmed := calls(fresh), map[string]bool{}
				for _, link := range links {
					if strings.HasSuffix(link, " lsp_resolved") {
						confirmed[strings.Fields(link)[0]] = true
					}
				}
				links = slices.DeleteFunc(links, func(link string) bool {
					return confirmed[strings.Fields(link)[0]] && !strings.HasSuffix(link, " lsp_resolved")
				})
				require.Len(t, links, len(tc.after))
				for i, link := range links {
					want, saved := strings.Fields(link), strings.Fields(tc.after[i])
					require.NotContains(t, want[1], "unresolved::")
					if strings.HasPrefix(saved[1], "unresolved::") {
						want[1] = saved[1] // left open
					}
					require.Equal(t, want[:2], saved[:2], "a new index has %s", link)
				}
			})
		}
	}
}

// Other languages have ways to mean an added declaration that nothing here
// looks for, such as overloads: there the resolver decides again.
func TestAddedDeclarationKeepsConfirmedCallsOnlyInGo(t *testing.T) {
	for file, kept := range map[string]bool{"p.go": true, "p.ts": false, "p.py": false} {
		reuse := make(map[reuseKey]*reuseVal)
		target := &graph.Node{ID: "repo/" + file + "::Base.start", Kind: graph.KindMethod, Name: "start", FilePath: "repo/" + file, Meta: map[string]any{"receiver": "Base"}}
		call := &graph.Edge{From: "repo/" + file + "::Child.run", To: target.ID, Kind: graph.EdgeCalls, FilePath: target.FilePath, Origin: graph.OriginLSPResolved}
		recordReuseEdge(reuse, call, target, false)
		require.Len(t, reuse, 1)
		added := newAddedDeclarations(graph.New(), "repo", noGoModules)
		added.addFile("repo/other/"+file, nil, []*graph.Node{{ID: "start", Kind: graph.KindFunction, Name: "start"}}, nil)
		added.dropReuse(reuse)
		for _, bind := range reuse {
			require.Equal(t, kept, bind != nil, file)
		}
	}
}

// A save asks the resolver for the module path and does not read go.mod itself.
func TestAddedDeclarationUsesModuleLookupOfResolver(t *testing.T) {
	const (
		embedded = "package b\n\ntype File struct{}\n"
		body     = "package p\n\nimport (\n\t\"os\"\n\n\t\"example.com/p/b\"\n)\n\ntype logFile struct{ *os.File }\n\ntype late struct{ b.File }\n\nfunc Use(w any) error {\n\treturn w.(*logFile).Close()\n}\n"
	)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, entry := range []string{"batch", "file"} {
		t.Run(entry, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "p.go")
			require.NoError(t, os.Mkdir(filepath.Join(root, "b"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/p\n\ngo 1.22\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "b", "b.go"), []byte(embedded), 0o600))
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			cm := newTestConfigManager(t)
			cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
			store := openTestSqlite(t)
			mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
			mi.SetSemanticManager(goTypesManager(t))
			_, err := mi.IndexAll()
			require.NoError(t, err)
			mi.ResetBatch()
			linked := func() bool {
				return slices.ContainsFunc(store.GetOutEdges("repo/p.go::Use"), func(e *graph.Edge) bool {
					return e.Kind == graph.EdgeCalls && e.To == "ext::go:os::File.Close" && e.Origin == graph.OriginLSPResolved
				})
			}
			require.True(t, linked())

			// Only the lookup knows the module now. Without it, b.File would
			// count as a type outside the repository, so late could be what the
			// call means, and the link would be decided again.
			idx := mi.GetIndexer("repo")
			idx.resolver.SetGoModuleLookup(func() map[string]string { return map[string]string{"repo": "example.com/p"} })
			require.NoError(t, os.Remove(filepath.Join(root, "go.mod")))
			require.NoError(t, os.WriteFile(path, []byte(body+"\nfunc (late) Close() error { return nil }\n"), 0o600))
			if entry == "batch" {
				_, err = mi.IncrementalReindexRepo("repo", []string{path})
			} else {
				err = idx.IndexFile(path)
			}
			require.NoError(t, err)
			require.True(t, linked())
		})
	}
}

// A resolve pass holds the resolver lock until it ends. A save that needs the
// module path commits without waiting for it.
func TestAddedDeclarationDoesNotWaitForResolvePass(t *testing.T) {
	const body = "package p\n\nimport (\n\t\"os\"\n\n\t\"example.com/p/b\"\n)\n\ntype logFile struct{ *os.File }\n\ntype late struct{ b.File }\n\nfunc Use(w any) error {\n\treturn w.(*logFile).Close()\n}\n"
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, entry := range []string{"batch", "file"} {
		t.Run(entry, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "p.go")
			require.NoError(t, os.Mkdir(filepath.Join(root, "b"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/p\n\ngo 1.22\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "b", "b.go"), []byte("package b\n\ntype File struct{}\n"), 0o600))
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			cm := newTestConfigManager(t)
			cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
			store := openTestSqlite(t)
			mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
			mi.SetSemanticManager(goTypesManager(t))
			_, err := mi.IndexAll()
			require.NoError(t, err)
			mi.ResetBatch()
			idx := mi.GetIndexer("repo")
			require.Equal(t, "example.com/p", idx.resolver.GoModules()["repo"])
			require.NoError(t, os.WriteFile(path, []byte(body+"\nfunc (late) Close() error { return nil }\n"), 0o600))

			lock := store.ResolveMutex()
			lock.Lock()
			saved := make(chan error, 1)
			go func() {
				if entry == "batch" {
					_, err := mi.IncrementalReindexRepo("repo", []string{path})
					saved <- err
					return
				}
				saved <- idx.IndexFile(path)
			}()
			committed := assert.Eventually(t, func() bool {
				return store.GetNode("repo/p.go::late.Close") != nil
			}, 20*time.Second, 10*time.Millisecond)
			lock.Unlock()
			require.NoError(t, <-saved)
			require.True(t, committed)
		})
	}
}

func noGoModules() map[string]string { return nil }

// countingStore counts the reads that goEmbeddings makes. It hides the optional
// interfaces of the store, so there are no others.
type countingStore struct {
	graph.Store
	reads int
	names []string
}

func (s *countingStore) FindNodesByNames(names []string) map[string][]*graph.Node {
	s.reads++
	s.names = append(s.names, names...)
	return s.Store.FindNodesByNames(names)
}

func (s *countingStore) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.reads++
	return s.Store.GetNodesByIDs(ids)
}

func (s *countingStore) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.reads++
	return s.Store.GetInEdgesByNodeIDs(ids)
}

func (s *countingStore) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.reads++
	return s.Store.GetOutEdgesByNodeIDs(ids)
}

// embeddingProject has the types Inner, Outer that embeds it, and Other.
func embeddingProject() *countingStore {
	store := graph.New()
	for _, name := range []string{"Inner", "Outer", "Other"} {
		store.AddNode(&graph.Node{ID: "repo/p.go::" + name, Kind: graph.KindType, Name: name, FilePath: "repo/p.go", Language: "go", RepoPrefix: "repo"})
	}
	store.AddEdge(&graph.Edge{From: "repo/p.go::Outer", To: "repo/p.go::Inner", Kind: graph.EdgeComposes, FilePath: "repo/p.go", Origin: graph.OriginLSPResolved})
	return &countingStore{Store: store}
}

// keepsConfirmedClose reports whether a confirmed call to target.Close stays when
// the save that added describes gives another type a Close.
func keepsConfirmedClose(added *addedDeclarations, receiver string, target *graph.Node) bool {
	key := reuseKey{from: "repo/use.go::Use", kind: graph.EdgeCalls, recv: receiver, name: "Close"}
	reuse := map[reuseKey]*reuseVal{key: {to: target.ID, target: target, origin: graph.OriginLSPResolved, lines: 1}}
	added.dropReuse(reuse)
	return reuse[key] != nil
}

func addedClose(store graph.Store, owner string) *addedDeclarations {
	added := newAddedDeclarations(store, "repo", noGoModules)
	added.addFile("repo/new.go", nil, []*graph.Node{{ID: "new.go::" + owner + ".Close", Kind: graph.KindMethod, Name: "Close", Meta: map[string]any{"receiver": owner}}}, nil)
	return added
}

// The receiver of a call is a name that the parser may have guessed. It counts
// only if a type of that name has the member that the type check found.
func TestAddedDeclarationWithGuessedReceiver(t *testing.T) {
	inner := &graph.Node{ID: "repo/p.go::Inner.Close", Kind: graph.KindMethod, Name: "Close", FilePath: "repo/p.go", RepoPrefix: "repo", Meta: map[string]any{"receiver": "Inner"}}
	for receiver, kept := range map[string]bool{
		"Inner": true,  // Outer's Close is not one of Inner's
		"Outer": false, // its own Close is closer now
		"Other": false, // has no Inner.Close, so the call may be on an Outer
		"":      false,
	} {
		require.Equal(t, kept, keepsConfirmedClose(addedClose(embeddingProject(), "Outer"), receiver, inner), "receiver %q", receiver)
	}
}

// A save that adds a common name compares it with many confirmed targets. What
// the store says about a type is read once.
func TestAddedDeclarationReadsEmbeddingsOnce(t *testing.T) {
	store := embeddingProject()
	added := addedClose(store, "Outer")
	for i, pkg := range []string{"os", "net", "io"} {
		target := &graph.Node{ID: "ext::go:" + pkg + "::Closer.Close", Kind: graph.KindMethod, Name: "Close"}
		require.True(t, keepsConfirmedClose(added, "", target))
		if i == 0 {
			require.Positive(t, store.reads)
			store.reads = 0
		}
		require.Zero(t, store.reads, pkg)
	}
	for _, owner := range []string{"Inner", "Other"} {
		target := &graph.Node{ID: "repo/p.go::" + owner + ".Close", Kind: graph.KindMethod, Name: "Close", FilePath: "repo/p.go", RepoPrefix: "repo", Meta: map[string]any{"receiver": owner}}
		require.Equal(t, owner == "Other", keepsConfirmedClose(added, "", target))
	}
	slices.Sort(store.names)
	require.Equal(t, []string{"Inner", "Other", "Outer"}, store.names)
}
