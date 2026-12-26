package gemini

import (
	"os"
	"path/filepath"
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

func TestGeminiMergeKeepsCommentedSettings(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	if err := os.MkdirAll(filepath.Join(env.Root, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.Root, ".gemini", "settings.json")
	original := `{
  // user settings
  "theme": "dark",
  "mcpServers": {
    "other": { "command": "other-server", },
  },
}`
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	cfg := agentstest.ReadJSON(t, path)
	if cfg["theme"] != "dark" {
		t.Fatalf("commented settings were lost: %v", cfg)
	}
	servers := cfg["mcpServers"].(map[string]any)
	if _, ok := servers["other"]; !ok {
		t.Fatalf("existing server was lost: %v", servers)
	}
	if _, ok := servers["gortex"]; !ok {
		t.Fatalf("gortex missing: %v", servers)
	}
	if b, err := os.ReadFile(path + ".bak"); err != nil || string(b) != original {
		t.Fatalf("original comments should be saved next to the file: %q (err %v)", b, err)
	}
}
