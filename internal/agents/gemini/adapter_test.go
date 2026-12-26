package gemini

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func TestGeminiGlobalModeWritesUserSettings(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	if err := os.MkdirAll(filepath.Join(env.Home, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Create(filepath.Join(env.Home, ".gemini", "settings.json")); err != nil {
		t.Fatal(err)
	} else {
		_ = f.Close()
	}

	a := New()
	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Configured {
		t.Fatal("expected Configured=true")
	}
	cfg := agentstest.ReadJSON(t, filepath.Join(env.Home, ".gemini", "settings.json"))
	servers, ok := cfg["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("missing mcpServers: %v", cfg)
	}
	if _, ok := servers["gortex"]; !ok {
		t.Fatalf("gortex missing: %v", servers)
	}
}

// TestGeminiKeepsCommentedSettings: Gemini CLI reads its settings.json with
// comments, and the user's own hooks are in the same file.
func TestGeminiKeepsCommentedSettings(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	path := configPath(env)
	agentstest.AssertCommentedConfigKept(t, New(), env, path, "mcpServers")
	hooks, _ := agentstest.ReadJSON(t, path)["hooks"].(map[string]any)
	if groups, _ := hooks["SessionStart"].([]any); len(groups) != 2 {
		t.Errorf("want the user's hook and ours, got %v", groups)
	}

	env, _ = agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	agentstest.AssertBrokenConfigBackedUp(t, New(), env, configPath(env))
}

func TestGeminiLeavesWrongTypeHooksUntouched(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{name: "SessionStart", body: `{"hooks":{"SessionStart":"mine"}}`, want: "hooks.SessionStart"},
		{name: "AfterTool", body: `{"hooks":{"AfterTool":{"bad":true}}}`, want: "hooks.AfterTool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := agentstest.NewEnv(t)
			path := filepath.Join(env.Root, ".gemini", "settings.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error naming file and %s, got %v", tc.want, err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.body {
				t.Fatalf("file changed after refusal: %q (err=%v)", got, err)
			}
			if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
				t.Fatalf("refusal must not create a backup: %v", err)
			}
		})
	}
}
