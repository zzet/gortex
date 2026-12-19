//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/textsafe"
)

// TestPromptPreCommit_TestsToRunUsesPackageDirectory: the "Tests to Run" block
// prints a command that runs from the package's own directory, as
// get_test_targets does, when the repo is indexed under a prefix and its
// go.mod sits below the root.
func TestPromptPreCommit_TestsToRunUsesPackageDirectory(t *testing.T) {
	s, dir := newNestedModuleTestTargetsServer(t)
	initGitRepo(t, dir,
		"go/go.mod",
		"go/internal/service/service.go",
		"go/internal/service/service_test.go",
		"go/internal/service/unrelated_test.go",
	)
	service := filepath.Join(dir, "go", "internal", "service", "service.go")
	require.NoError(t, os.WriteFile(service, []byte("package service\n\nfunc Run() int { return 2 }\n"), 0o644))

	res, err := s.handlePromptPreCommit(context.Background(), mcp.GetPromptRequest{})
	require.NoError(t, err)
	out := promptText(res)

	pkgDir, ok := textsafe.ShellQuote(filepath.Join(dir, "go", "internal", "service"))
	require.True(t, ok)
	require.Contains(t, out, "### Tests to Run\n", out)
	require.Contains(t, out, "go -C "+pkgDir+" test -run 'TestService|TestServiceAgain' .", out)
}

// TestBuildVerificationCommand_NestedModule: change_contract's command runs
// from the module that holds the packages, not from the repository root.
func TestBuildVerificationCommand_NestedModule(t *testing.T) {
	s, dir := newNestedModuleTestTargetsServer(t)
	locate := s.goPackageLocator(context.Background())
	module, ok := textsafe.ShellQuote(filepath.Join(dir, "go"))
	require.True(t, ok)

	t.Run("covering tests", func(t *testing.T) {
		cmd, err := buildVerificationCommand(&prediction{
			touchedFiles: []string{"demo/go/internal/service/service.go"},
			repoPrefixes: []string{"demo"},
			impact: &analysis.ImpactResult{
				TestFiles: []string{"demo/go/internal/service/service_test.go"},
			},
		}, locate)
		require.NoError(t, err)
		require.Equal(t, "go -C "+module+" test -race ./internal/service", cmd)
	})

	t.Run("changed packages without covering tests", func(t *testing.T) {
		cmd, err := buildVerificationCommand(&prediction{
			touchedFiles: []string{"demo/go/internal/service/service.go"},
			verificationFiles: []verificationFile{{
				repoPrefix: "demo",
				path:       "go/internal/service/service.go",
			}},
		}, locate)
		require.NoError(t, err)
		require.Equal(t, "go -C "+module+" build ./internal/service/... && go -C "+module+" test -race ./internal/service/...", cmd)
	})
}
