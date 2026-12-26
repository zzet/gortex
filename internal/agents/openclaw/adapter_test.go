package openclaw

import (
	"os"
	"path/filepath"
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
