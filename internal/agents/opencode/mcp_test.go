package opencode

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func stubOpenCode2(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX version stub")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte("#!/bin/sh\necho 'opencode v2.6.7'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

func TestOpenCode2MCP(t *testing.T) {
	stubOpenCode2(t)
	project, _ := agentstest.NewEnv(t)
	if _, err := New().Apply(project, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	root := readOpenCodeConfig(t, projectConfigPath(project.Root))
	mcp := root["mcp"].(map[string]any)
	servers, _ := mcp["servers"].(map[string]any)
	entry, _ := servers["gortex"].(map[string]any)
	if entry["type"] != "local" || entry["codemode"] != false || mcp["gortex"] != nil {
		t.Errorf("unexpected project registration: %v", mcp)
	}

	env, _ := globalEnv(t)
	path := GlobalConfigPath(env.Home)
	writeOpenCodeFile(t, path, `{
		// OpenCode accepts comments even in opencode.json.
		"theme":"dark","mcp":{
		"gortex":{"type":"local","command":["custom"],"enabled":false,"environment":{"NAME":"value"}},
		"servers":{"other":{"type":"local","command":["other"]}}}}`)
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	root = readOpenCodeConfig(t, path)
	mcp = root["mcp"].(map[string]any)
	servers = mcp["servers"].(map[string]any)
	entry, _ = servers["gortex"].(map[string]any)
	if mcp["gortex"] != nil || entry["disabled"] != true || entry["enabled"] != nil ||
		entry["command"].([]any)[0] != "custom" || entry["environment"].(map[string]any)["NAME"] != "value" {
		t.Fatalf("migration lost settings: %v", mcp)
	}
	if !Inspect(env.Home).MCPServer || !hasGortexMCPServer(path) {
		t.Fatal("doctor and uninstall preview should recognize the nested entry")
	}
	if n, errs := removeGlobalMCPServer(env, agents.ApplyOpts{}); n != 1 || len(errs) != 0 {
		t.Fatalf("remove: %d, %v", n, errs)
	}
	root = readOpenCodeConfig(t, path)
	servers = root["mcp"].(map[string]any)["servers"].(map[string]any)
	if root["theme"] != "dark" || servers["other"] == nil || servers["gortex"] != nil {
		t.Fatalf("removal changed unrelated settings or left gortex behind: %v", root)
	}
}

func TestOpenCodeLegacyServerNamedServers(t *testing.T) {
	env, _ := globalEnv(t)
	path := GlobalConfigPath(env.Home)
	const data = `{"mcp":{"servers":{"type":"local","command":["other"]},"gortex":{"type":"local","command":["custom"]}}}`
	writeOpenCodeFile(t, path, data)
	t.Setenv("PATH", t.TempDir())
	if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatal(err)
	}
	stubOpenCode2(t)
	if _, err := New().Apply(env, agents.ApplyOpts{}); err == nil {
		t.Fatal("expected a conflict instead of nesting gortex in another server")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != data {
		t.Fatalf("legacy server changed: %s, %v", got, err)
	}
}
