//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// A save that declares a name once more leaves the calls alone that the type
// check has linked to another one. A guess is looked up again, and so is a call
// that may mean the new one.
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
		guessed  = "package p\n\ntype Mine struct{}\n\nfunc Use() {\n\tvar m Mine\n\tm.Close()\n}\n"

		file  = "8 repo/p.go::file.Close lsp_resolved"
		inner = "10 repo/p.go::Inner.Close lsp_resolved"
		upper = "6 ext::go:strings::ToUpper lsp_resolved"
		guess = "7 repo/other.go::Other.Close ast_inferred"
	)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0") // check the types of a project this small too
	// What other.go has before and after the save, if the project has it.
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
		{"called twice on one line, in another module", twice, twice + "\ntype late struct{}\n\nfunc (late) ToUpper() {}\n", nil,
			upper, []string{upper}},
		{"called in the same function", asserted, asserted[:len(asserted)-2] + "\tw.(*late).Close()\n}\n" + late, stays,
			file, []string{"8 unresolved::*.Close ", "9 unresolved::*.Close "}},
		{"the type's own in place of an embedded one", named, named + own, nil,
			inner, []string{"10 repo/p.go::Outer.Close ast_resolved"}},
		// Not what the code means any more: nothing here names the receiver. The
		// next type check adds the right link, but does not take this one away.
		{"the same where nothing names the type", unnamed, unnamed + own, nil, inner, []string{inner}},
		{"the one a guess stood for", guessed, guessed + "\nfunc (Mine) Close() {}\n", stays,
			guess, []string{"7 repo/p.go::Mine.Close ast_resolved"}},
	} {
		for _, entry := range []string{"batch", "file"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, "p.go")
				write := func(name, body string) {
					require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0o600))
				}
				write("go.mod", module)
				if tc.other != nil {
					write("other.go", tc.other[0])
				}
				write("p.go", tc.body)
				cm := newTestConfigManager(t)
				cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
				store := openTestSqlite(t)
				mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
				mi.SetSemanticManager(goTypesManager(t))
				_, err := mi.IndexAll()
				require.NoError(t, err)
				mi.ResetBatch()
				calls := func() (out []string) {
					for _, edge := range store.GetOutEdges("repo/p.go::Use") {
						if edge.Kind == graph.EdgeCalls {
							out = append(out, fmt.Sprintf("%d %s %s", edge.Line, edge.To, edge.Origin))
						}
					}
					slices.Sort(out)
					return out
				}
				require.Contains(t, calls(), tc.before)
				for _, body := range []string{tc.edited, tc.edited + "\n// saved again\n"} {
					write("p.go", body)
					paths := []string{path}
					if tc.other != nil && tc.other[1] != tc.other[0] {
						write("other.go", tc.other[1])
						paths = append(paths, filepath.Join(root, "other.go"))
					}
					if entry == "batch" {
						_, err = mi.IncrementalReindexRepo("repo", paths)
						require.NoError(t, err)
					} else {
						for _, p := range paths {
							require.NoError(t, mi.GetIndexer("repo").IndexFile(p))
						}
					}
					require.Equal(t, tc.after, calls())
				}
			})
		}
	}
}
