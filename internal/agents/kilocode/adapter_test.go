package kilocode

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestKiloCodeLeavesWrongTypeMCPServersUntouched(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	path := filepath.Join(env.Root, ".kilocode", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	original := `{"mcpServers": ["mine"], "other": "x"}`
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{}); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "mcpServers") {
		t.Fatalf("want error naming file and mcpServers, got %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != original {
		t.Fatalf("file changed after refusal: %q (err=%v)", got, err)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("refusal must not create a backup: %v", err)
	}
}
