package openclaw

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func TestOpenClawLeavesUnexpectedContainers(t *testing.T) {
	for _, tc := range []struct{ before string }{
		{`{"mcp":["existing"]}`},
		{`{"mcp":{"servers":["existing"]}}`},
	} {
		t.Run(tc.before, func(t *testing.T) {
			env, _ := agentstest.NewEnv(t)
			path := filepath.Join(env.Home, ".openclaw", "openclaw.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.before), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := New().Apply(env, agents.ApplyOpts{}); err == nil {
				t.Fatal("expected error for non-object container")
			}
			if after, _ := os.ReadFile(path); string(after) != tc.before {
				t.Fatalf("file changed: %s", after)
			}
		})
	}
}

// TestOpenClawKeepsCommentedConfig: OpenClaw reads its config with comments.
func TestOpenClawKeepsCommentedConfig(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	agentstest.AssertCommentedConfigKept(t, New(), env, filepath.Join(env.Home, ".openclaw", "openclaw.json"), "mcp", "servers")
}

// TestOpenClawLeavesOtherJSON5Alone: a file with unquoted keys is valid for
// OpenClaw but not readable here, so it stays and the user gets the entry.
func TestOpenClawLeavesOtherJSON5Alone(t *testing.T) {
	const config = "// my settings\n{\n  agents: { defaults: { workspace: \"~/work\" } },\n}\n"
	env, _ := agentstest.NewEnv(t)
	dir := filepath.Join(env.Home, ".openclaw")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "openclaw.json")
	if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := New().Apply(env, agents.ApplyOpts{Force: true})
	if err == nil || !strings.Contains(err.Error(), `"gortex": {"command": "gortex", "args": ["mcp"]}`) {
		t.Errorf("the error must name the entry to add by hand, got %v", err)
	}
	if res.Configured {
		t.Error("OpenClaw counts as set up although nothing was written")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != config {
		t.Errorf("the file was changed: %s (err=%v)", got, err)
	}
	if files, _ := os.ReadDir(dir); len(files) != 1 {
		t.Errorf("only the config belongs here, got %v", files)
	}
}
