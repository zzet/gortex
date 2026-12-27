package cline

import (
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

// TestClineRejectsWrongTypedMCPServers keeps a wrongly typed mcpServers
// value intact and stops setup instead of replacing it (#3286).
func TestClineRejectsWrongTypedMCPServers(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	path := settingsPaths(env.Home)[0]
	agentstest.AssertRejectsWrongTypedMCPServers(t, New(), env, path, agents.ApplyOpts{})
}
