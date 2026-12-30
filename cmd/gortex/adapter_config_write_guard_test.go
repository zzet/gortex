package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// adapterInstructionFiles are the project files adapters write that hold only
// text for an agent to read, or ignore patterns. They run nothing and add no
// tools, so agent sessions may write them.
var adapterInstructionFiles = map[string]bool{
	"AGENTS.md":                             true,
	"CLAUDE.md":                             true,
	"CONVENTIONS.md":                        true,
	"GEMINI.md":                             true,
	".aiderignore":                          true,
	".clinerules/gortex-communities.md":     true,
	".continue/rules/gortex-communities.md": true,
	".cursor/rules/gortex-communities.mdc":  true,
	".cursor/rules/gortex-workflow.mdc":     true,
	".github/copilot-instructions.md":       true,
	".kilocoderules":                        true,
	".rules":                                true,
	".windsurfrules":                        true,
}

// TestAgentWritesRefuseEveryAdapterProjectConfig keeps the agent write guard
// in step with the integrations: every project file an adapter plans to write
// is either refused for agent sessions or a known instruction file. A new
// adapter, or a new config file in an existing one, fails here until the guard
// (agentConfigFiles in internal/mcp) covers it.
func TestAgentWritesRefuseEveryAdapterProjectConfig(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	home := t.TempDir()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: root, Name: "repo"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	_, err = mi.TrackRepoCtx(t.Context(), gc.Repos[0])
	require.NoError(t, err)
	srv := gortexmcp.NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, gortexmcp.MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	tool := srv.MCPServer().GetTool("write_file")
	require.NotNil(t, tool)
	ctx := gortexmcp.WithSessionCWD(context.Background(), root)

	checked := 0
	for _, adapter := range buildRegistry().All() {
		plan, err := adapter.Plan(agents.Env{
			Root: root, Home: home, Mode: agents.ModeProject, InstallHooks: true,
			HookCommand: "gortex hook", SkillsRouting: "routing",
			GeneratedSkills: []agents.GeneratedSkill{{DirName: "gortex-x"}},
		})
		require.NoError(t, err, adapter.Name())
		for _, file := range plan.Files {
			rel, err := filepath.Rel(root, file.Path)
			require.NoError(t, err)
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "../") || adapterInstructionFiles[rel] || strings.HasPrefix(rel, ".kiro/steering/") {
				continue
			}
			checked++
			req := mcpgo.CallToolRequest{}
			req.Params.Name = "write_file"
			req.Params.Arguments = map[string]any{"path": rel, "content": "{}\n"}
			res, err := tool.Handler(ctx, req)
			require.NoError(t, err)
			text := ""
			if len(res.Content) > 0 {
				if tc, ok := res.Content[0].(mcpgo.TextContent); ok {
					text = tc.Text
				}
			}
			if !res.IsError || !strings.Contains(text, "does not write agent or editor configuration") {
				t.Errorf("%s: an agent session can write %s: %s", adapter.Name(), rel, text)
			}
		}
	}
	require.Greater(t, checked, 10, "the adapters should plan project config files")
}
