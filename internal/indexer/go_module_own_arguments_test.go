//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

const ownArgumentsMain = `package main

import (
	"fmt"

	"example.com/app/gen"
	"example.com/app/have"
	"example.com/lib"
	"example.com/other"
)

func main() {}

func useField(b box) {
	have.Take(b.N)
	have.Hook(b.N)
	gen.Make(b.N)
	lib.Do(b.N)
	other.Do(b.N)
	fmt.Sprint(b.N)
}

func useCall() {
	have.Take(size())
	have.Hook(size())
	gen.Make(size())
	lib.Do(size())
	other.Do(size())
	fmt.Sprint(size())
}

func useParam(p int) {
	have.Take(p)
	have.Hook(p)
	gen.Make(p)
	lib.Do(p)
	other.Do(p)
	fmt.Sprint(p)
}
`

// A field or a call result passed as an argument has no node yet when its link
// resolves. Into the caller's own module such a link must end like one whose
// argument is a parameter: at the called function's parameter, or at the
// external name when that function is not indexed or is a variable.
func TestGoArgumentsIntoTheOwnModuleResolveOnTracking(t *testing.T) {
	repos := map[string]map[string]string{
		"app": {
			"go.mod":       "module example.com/app\n\ngo 1.21\n\nrequire (\n\texample.com/lib v0.0.0\n\texample.com/other v0.0.0\n)\n",
			".gitignore":   "gen/\n",
			"have/have.go": "package have\n\nfunc Take(x int) {}\n\nvar Hook = func(x int) {}\n",
			"gen/gen.go":   "package gen\n\nfunc Make(x int) {}\n",
			"box.go":       "package main\n\ntype box struct{ N int }\n\nfunc size() int { return 1 }\n",
			"main.go":      ownArgumentsMain,
		},
		"lib": {
			"go.mod": "module example.com/lib\n\ngo 1.21\n",
			"lib.go": "package lib\n\nfunc Do(x int) {}\n",
		},
	}
	targets := map[string]string{
		"have.Take":  "app/have/have.go::Take#param:x",
		"have.Hook":  "dep::example.com/app/have::Hook",
		"gen.Make":   "dep::example.com/app/gen::Make",
		"lib.Do":     "dep::example.com/lib::Do",
		"other.Do":   "dep::example.com/other::Do",
		"fmt.Sprint": "app::stdlib::fmt::Sprint",
	}
	sources := map[string]string{
		"b.N":    "app/box.go::box.N",
		"size()": "app/box.go::size",
		"p":      "app/main.go::useParam#param:p",
	}
	for _, order := range [][]string{{"app"}, {"app", "lib"}, {"lib", "app"}} {
		t.Run(strings.Join(order, " then "), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			cm := newTestConfigManager(t)
			cm.Global().ReplaceRepos(nil)
			mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			for _, name := range order {
				dir := t.TempDir()
				for rel, content := range repos[name] {
					path := filepath.Join(dir, filepath.FromSlash(rel))
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					writeFile(t, path, content)
				}
				_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: dir, Name: name})
				require.NoError(t, err)
			}
			require.Nil(t, store.GetNode("app/gen/gen.go::Make"), "the package is ignored")

			links := make(map[int][]string)
			for edge := range store.EdgesByKind(graph.EdgeArgOf) {
				if edge.FilePath == "app/main.go" {
					links[edge.Line] = append(links[edge.Line], edge.From+" -> "+edge.To)
				}
			}
			for i, line := range strings.Split(ownArgumentsMain, "\n") {
				callee, argument, call := strings.Cut(strings.TrimSpace(line), "(")
				argument = strings.TrimSuffix(argument, ")")
				if targets[callee] == "" || !call {
					continue
				}
				want := targets[callee]
				if callee == "lib.Do" && order[0] == "lib" && argument != "p" {
					// Another tracked repository's module is still put aside for
					// the pass over the whole store, which misses these.
					want = "unresolved::extern::example.com/lib::Do"
				}
				assert.Equal(t, []string{sources[argument] + " -> " + want}, links[i+1], "line %d: %s", i+1, strings.TrimSpace(line))
			}
		})
	}
}
