package kilocode

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func TestAlwaysAllowUsesSafeCompactSurface(t *testing.T) {
	want := agents.CompactMCPAutoApproveTools()
	if !slices.Equal(alwaysAllow, want) {
		t.Fatalf("alwaysAllow=%v want safe compact tools %v", alwaysAllow, want)
	}
}

// TestKiloCodeRejectsWrongTypedMCPServers keeps a wrongly typed mcpServers
// value intact and stops setup instead of replacing it (#3286).
func TestKiloCodeRejectsWrongTypedMCPServers(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	path := filepath.Join(env.Root, ".kilocode", "mcp.json")
	agentstest.AssertRejectsWrongTypedMCPServers(t, New(), env, path, agents.ApplyOpts{})
}
