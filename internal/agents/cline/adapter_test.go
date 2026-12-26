package cline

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

func TestClineLeavesWrongTypeMCPServersUntouched(t *testing.T) {
	env, logs := agentstest.NewEnv(t)
	path := settingsPaths(env.Home)[1]
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	original := `{"mcpServers": ["mine"], "other": "x"}`
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != original {
		t.Fatalf("file changed after refusal: %q (err=%v)", got, err)
	}
	if msg := logs.String(); !strings.Contains(msg, path) || !strings.Contains(msg, "mcpServers") {
		t.Fatalf("warning does not name file and setting: %s", msg)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("refusal must not create a backup: %v", err)
	}
}
