package opencode

import (
	"os"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func adapterForVersion(major int) *Adapter {
	return &Adapter{majorVersion: func() int { return major }}
}

func TestOpenCode2MCP(t *testing.T) {
	project, _ := agentstest.NewEnv(t)
	if _, err := adapterForVersion(2).Apply(project, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatal(err)
	}
	root := readOpenCodeConfig(t, projectConfigPath(project.Root))
	mcp := root["mcp"].(map[string]any)
	entry, _ := mcp["gortex"].(map[string]any)
	if entry["type"] != "local" || entry["enabled"] != true || entry["codemode"] != nil || mcp["servers"] != nil {
		t.Errorf("unexpected project registration: %v", mcp)
	}

	env, _ := globalEnv(t)
	path := GlobalConfigPath(env.Home)
	if _, err := adapterForVersion(2).Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatal(err)
	}
	root = readOpenCodeConfig(t, path)
	mcp = root["mcp"].(map[string]any)
	servers, _ := mcp["servers"].(map[string]any)
	entry, _ = servers["gortex"].(map[string]any)
	if entry["type"] != "local" || entry["codemode"] != false || mcp["gortex"] != nil {
		t.Fatalf("unexpected global registration: %v", mcp)
	}
}

func TestOpenCodeKeepsNestedProjectServer(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	path := projectConfigPath(env.Root)
	const data = `{"mcp":{"servers":{"gortex":{"type":"local","command":["custom"],"disabled":true}}}}`
	writeOpenCodeFile(t, path, data)
	for _, force := range []bool{false, true} {
		if _, err := adapterForVersion(2).Apply(env, agents.ApplyOpts{ForceDetect: true, Force: force}); err != nil {
			t.Fatalf("force=%t: %v", force, err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != data {
			t.Fatalf("force=%t: nested registration changed: %s, %v", force, got, err)
		}
	}
}

func TestOpenCodeForceReplacesOnlyFlatProjectServer(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	path := projectConfigPath(env.Root)
	writeOpenCodeFile(t, path, `{"mcp":{
        "gortex":{"type":"local","command":["old"]},
        "servers":{"gortex":{"type":"local","command":["custom"],"disabled":true}}}}`)
	if _, err := adapterForVersion(2).Apply(env, agents.ApplyOpts{ForceDetect: true, Force: true}); err != nil {
		t.Fatal(err)
	}
	mcp := readOpenCodeConfig(t, path)["mcp"].(map[string]any)
	flat := mcp["gortex"].(map[string]any)
	nested := mcp["servers"].(map[string]any)["gortex"].(map[string]any)
	if flat["command"].([]any)[0] != "gortex" || nested["command"].([]any)[0] != "custom" || nested["disabled"] != true {
		t.Fatalf("unexpected forced project registration: %v", mcp)
	}
}

func TestOpenCode2MigratesGlobalServer(t *testing.T) {
	env, _ := globalEnv(t)
	path := GlobalConfigPath(env.Home)
	writeOpenCodeFile(t, path, `{
		// OpenCode accepts comments even in opencode.json.
		"theme":"dark","mcp":{
		"gortex":{"type":"local","command":["custom"],"enabled":false,"environment":{"NAME":"value"}},
		"servers":{"other":{"type":"local","command":["other"]}}}}`)
	if _, err := adapterForVersion(2).Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatal(err)
	}
	root := readOpenCodeConfig(t, path)
	mcp := root["mcp"].(map[string]any)
	servers := mcp["servers"].(map[string]any)
	entry, _ := servers["gortex"].(map[string]any)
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
	if _, err := adapterForVersion(0).Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := adapterForVersion(2).Apply(env, agents.ApplyOpts{ForceDetect: true}); err == nil {
		t.Fatal("expected a conflict instead of nesting gortex in another server")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != data {
		t.Fatalf("legacy server changed: %s, %v", got, err)
	}
}

func TestOpenCodeKeepsEnabledOnlyOverrides(t *testing.T) {
	for _, mode := range []agents.Mode{agents.ModeProject, agents.ModeGlobal} {
		env, _ := agentstest.NewEnv(t)
		env.Mode = mode
		path := projectConfigPath(env.Root)
		if mode == agents.ModeGlobal {
			path = GlobalConfigPath(env.Home)
		}
		const toggle = `{"mcp":{"gortex":{"enabled":false}}}`
		writeOpenCodeFile(t, path, toggle)
		if _, err := adapterForVersion(2).Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != toggle {
			t.Errorf("override changed for %v: %s, %v", mode, got, err)
		}
	}
}
