//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// A Go type that only another tracked repository uses, by a composite literal
// or a type assertion, has a use: find_usages lists it and the delete is
// refused. A type of the same name from elsewhere is not that use.
func TestSafeDelete_GoTypeUsedOnlyByAnotherRepo(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		name := "declaring repository first"
		if reverse {
			name = "using repository first"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name, body string) string {
				path := filepath.Join(root, filepath.FromSlash(name))
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
				return path
			}
			write("repo-a/go.mod", "module example.com/a\n\ngo 1.22\n")
			declared := write("repo-a/a.go", `package a

type Shared struct{ N int }

type Asserted struct{ N int }

type Server struct{ N int }

type Client struct{ N int }

type Local struct{ N int }

func Use() int { return Local{N: 1}.N }
`)
			write("repo-a/sub/sub.go", "package sub\n\ntype Inner struct{ N int }\n")
			write("repo-a/cmd/main.go", `package main

import "example.com/a/sub"

func main() { _ = sub.Inner{N: 1} }
`)
			write("repo-b/go.mod", "module example.com/b\n\ngo 1.22\n")
			write("repo-b/b.go", `package b

import (
	"net/http"

	"example.com/a"
	other "example.net/untracked/a"
)

func Share() int { return a.Shared{N: 1}.N }

func Assert(x any) bool {
	_, ok := x.(a.Asserted)
	return ok
}

func Elsewhere(x any) any {
	if _, ok := x.(other.Client); ok {
		return other.Client{}
	}
	return http.Server{}
}
`)

			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			repos := []config.RepoEntry{
				{Path: filepath.Join(root, "repo-a"), Name: "repo-a", Workspace: "shared"},
				{Path: filepath.Join(root, "repo-b"), Name: "repo-b", Workspace: "shared"},
			}
			if reverse {
				repos[0], repos[1] = repos[1], repos[0]
			}
			gc := &config.GlobalConfig{Repos: repos}
			gc.SetConfigPath(cfgPath)
			require.NoError(t, gc.Save())
			cm, err := config.NewConfigManager(cfgPath)
			require.NoError(t, err)
			g := graph.New()
			mi := indexer.NewMultiIndexer(g, testRegistry(), search.NewNull(), cm, zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			for _, entry := range repos {
				_, err := mi.TrackRepoCtx(context.Background(), entry)
				require.NoError(t, err)
			}
			eng := query.NewEngine(g)
			eng.SetSearch(search.NewNull())
			s := NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{ConfigManager: cm, MultiIndexer: mi})

			usages := func(id string) map[string][]int {
				t.Helper()
				req := mcplib.CallToolRequest{}
				req.Params.Name = "find_usages"
				req.Params.Arguments = map[string]any{"id": id, "group_by": "file"}
				res, err := s.handleFindUsages(context.Background(), req)
				require.NoError(t, err)
				require.False(t, res.IsError, "%v", res.Content)
				var out struct {
					Groups []struct {
						File string `json:"file"`
						Uses []struct {
							Line int `json:"line"`
						} `json:"uses"`
					} `json:"groups"`
				}
				require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
				lines := map[string][]int{}
				for _, group := range out.Groups {
					for _, use := range group.Uses {
						lines[group.File] = append(lines[group.File], use.Line)
					}
				}
				return lines
			}
			before, err := os.ReadFile(declared)
			require.NoError(t, err)

			require.Equal(t, map[string][]int{"repo-b/b.go": {10}}, usages("repo-a/a.go::Shared"))
			require.Equal(t, map[string][]int{"repo-b/b.go": {13}}, usages("repo-a/a.go::Asserted"))
			for _, id := range []string{"repo-a/a.go::Shared", "repo-a/a.go::Asserted"} {
				out := callSafeDelete(t, s, map[string]any{"id": id, "dry_run": false})
				require.Equal(t, "rejected_has_references", out["status"], "%s: %v", id, out)
			}
			after, err := os.ReadFile(declared)
			require.NoError(t, err)
			require.Equal(t, string(before), string(after))

			require.Empty(t, usages("repo-a/a.go::Client"), "an untracked module's type is not this one")
			require.Empty(t, usages("repo-a/a.go::Server"), "net/http.Server is not this one")
			require.Equal(t, map[string][]int{"repo-a/a.go": {13}}, usages("repo-a/a.go::Local"))
			require.Equal(t, map[string][]int{"repo-a/cmd/main.go": {5}}, usages("repo-a/sub/sub.go::Inner"))
		})
	}
}
