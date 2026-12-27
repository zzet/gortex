package windsurf

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

// TestWindsurfUsesCurrentPath verifies we write to
// ~/.codeium/mcp_config.json (the 2026+ canonical path) rather than
// the legacy ~/.codeium/windsurf/mcp_config.json.
func TestWindsurfUsesCurrentPath(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	// Detection sentinel: ~/.codeium exists.
	if err := os.MkdirAll(filepath.Join(env.Home, ".codeium"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := New()

	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	// Two creates: ~/.codeium/mcp_config.json for MCP plus the
	// project-scoped .windsurfrules file the Cascade agent reads.
	agentstest.AssertCountsByAction(t, res, map[agents.ActionKind]int{agents.ActionCreate: 2})

	if _, err := os.Stat(filepath.Join(env.Home, ".codeium", "mcp_config.json")); err != nil {
		t.Fatalf("current config path not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.Home, ".codeium", "windsurf", "mcp_config.json")); err == nil {
		t.Fatal("legacy path should not be written by default")
	}

	agentstest.AssertIdempotent(t, a, env)
}

// TestWindsurfForceRemovesLegacyFile confirms --force removes the
// stale pre-2026 config file so users don't get confused state.
func TestWindsurfForceRemovesLegacyFile(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	legacy := filepath.Join(env.Home, ".codeium", "windsurf", "mcp_config.json")
	agentstest.WriteJSON(t, legacy, map[string]any{"mcpServers": map[string]any{}})

	res, err := New().Apply(env, agents.ApplyOpts{Force: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Configured {
		t.Fatal("expected Configured=true")
	}
	if _, err := os.Stat(legacy); err == nil {
		t.Fatal("--force should have removed legacy file")
	}
}

// TestWindsurfLegacyConfigKeepsUserServers covers #3104: --force deleted the
// legacy file together with every server the user had added to it.
func TestWindsurfLegacyConfigKeepsUserServers(t *testing.T) {
	const (
		mine   = `"mine": {"command": "my-server"}`
		gortex = `"gortex": {"command": "gortex", "args": ["mcp"]}`
	)
	for _, tc := range []struct {
		name, legacy string
		opts         agents.ApplyOpts
		want         string // legacy content afterwards; "" = moved to a backup
		wantLog      string
	}{
		{
			name:    "force removes only the gortex entry",
			legacy:  `{"mcpServers": {` + mine + `, ` + gortex + `}, "other": 1}`,
			opts:    agents.ApplyOpts{Force: true},
			want:    "{\n  \"mcpServers\": {\n    \"mine\": {\n      \"command\": \"my-server\"\n    }\n  },\n  \"other\": 1\n}",
			wantLog: "left everything else",
		},
		{
			name:    "force without a gortex entry",
			legacy:  `{"mcpServers": {` + mine + `}}`,
			opts:    agents.ApplyOpts{Force: true},
			want:    `{"mcpServers": {` + mine + `}}`,
			wantLog: "has no gortex entry, left unchanged",
		},
		{
			name:    "force moves a file with only the gortex entry",
			legacy:  `{"mcpServers": {` + gortex + `}}`,
			opts:    agents.ApplyOpts{Force: true},
			wantLog: "moved legacy Windsurf config",
		},
		{
			name:    "force leaves a malformed file alone",
			legacy:  `{"mcpServers": {` + mine + `},}`,
			opts:    agents.ApplyOpts{Force: true},
			want:    `{"mcpServers": {` + mine + `},}`,
			wantLog: "warning: windsurf: legacy config",
		},
		{
			name:   "dry run",
			legacy: `{"mcpServers": {` + mine + `, ` + gortex + `}}`,
			opts:   agents.ApplyOpts{Force: true, DryRun: true},
			want:   `{"mcpServers": {` + mine + `, ` + gortex + `}}`,
		},
		{
			name:    "dry run with only the gortex entry",
			legacy:  `{"mcpServers": {` + gortex + `}}`,
			opts:    agents.ApplyOpts{Force: true, DryRun: true},
			want:    `{"mcpServers": {` + gortex + `}}`,
			wantLog: "would move legacy Windsurf config",
		},
		{
			name:    "without force",
			legacy:  `{"mcpServers": {` + mine + `, ` + gortex + `}}`,
			want:    `{"mcpServers": {` + mine + `, ` + gortex + `}}`,
			wantLog: "left in place",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, logs := agentstest.NewEnv(t)
			legacy := legacyConfigPath(env.Home)
			if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(legacy, []byte(tc.legacy), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := New().Apply(env, tc.opts); err != nil {
				t.Fatalf("apply: %v", err)
			}

			kept := legacy
			want := tc.want
			if want == "" {
				if _, err := os.Stat(legacy); !os.IsNotExist(err) {
					t.Errorf("legacy file should be gone (err=%v)", err)
				}
				backups, _ := filepath.Glob(legacy + ".bak-*")
				if len(backups) != 1 {
					t.Fatalf("want one backup, got %v", backups)
				}
				kept, want = backups[0], tc.legacy
			}
			if got, err := os.ReadFile(kept); err != nil || string(got) != want {
				t.Errorf("%s = %s (err=%v), want %s", kept, got, err, want)
			}
			if !strings.Contains(logs.String(), tc.wantLog) {
				t.Errorf("log lacks %q:\n%s", tc.wantLog, logs.String())
			}
		})
	}
}

// TestWindsurfRejectsWrongTypedMCPServers keeps a wrongly typed mcpServers
// value intact and stops setup instead of replacing it (#3286).
func TestWindsurfRejectsWrongTypedMCPServers(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	agentstest.AssertRejectsWrongTypedMCPServers(t, New(), env, currentConfigPath(env.Home), agents.ApplyOpts{})
}
