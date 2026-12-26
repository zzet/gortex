package openclaw

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func TestOpenClawMergeKeepsCommentedConfig(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	if err := os.MkdirAll(filepath.Join(env.Home, ".openclaw"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.Home, ".openclaw", "openclaw.json")
	original := `{
  // user's OpenClaw config
  "gateway": { "mode": "local" },
  "mcp": {
    "servers": {
      "other": { "command": "other-server" },
    },
  },
}`
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	cfg := agentstest.ReadJSON(t, path)
	if cfg["gateway"] == nil {
		t.Fatalf("commented config was clobbered: %v", cfg)
	}
	mcp := cfg["mcp"].(map[string]any)
	servers := mcp["servers"].(map[string]any)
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

func TestOpenClawLeavesJSON5UnquotedKeysUntouched(t *testing.T) {
	env, buf := agentstest.NewEnv(t)
	if err := os.MkdirAll(filepath.Join(env.Home, ".openclaw"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.Home, ".openclaw", "openclaw.json")
	original := "{\n  mcp: {\n    servers: {\n      other: { command: 'other-server' },\n    },\n  },\n}\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("JSON5 file was rewritten:\n%s", got)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("JSON5 file must not be backed up as malformed (stat err %v)", err)
	}
	log := buf.String()
	if !strings.Contains(log, path) || !strings.Contains(log, "mcp.servers") || !strings.Contains(log, `"gortex"`) {
		t.Fatalf("log should tell the user which entry to add, got %q", log)
	}
}

func TestOpenClawStillBacksUpBrokenConfig(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	if err := os.MkdirAll(filepath.Join(env.Home, ".openclaw"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.Home, ".openclaw", "openclaw.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("a broken config should be backed up: %v", err)
	}
	cfg := agentstest.ReadJSON(t, path)
	mcp := cfg["mcp"].(map[string]any)
	servers := mcp["servers"].(map[string]any)
	if _, ok := servers["gortex"]; !ok {
		t.Fatalf("gortex missing after replacing broken config: %v", servers)
	}
}
