package muse

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func museTestEnv(t *testing.T) agents.Env {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", "")
	env, _ := agentstest.NewEnv(t)
	// Detect keys off the config directory, so materialise it: this
	// keeps the tests hermetic whether or not the `muse` binary is on
	// PATH.
	if err := os.MkdirAll(ConfigDir(env.Home), 0o755); err != nil {
		t.Fatal(err)
	}
	return env
}

func readMCPServer(t *testing.T, path string) map[string]any {
	t.Helper()
	cfg := agentstest.ReadJSON(t, path)
	servers, ok := cfg["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("missing mcpServers in %s: %#v", path, cfg)
	}
	entry, ok := servers["gortex"].(map[string]any)
	if !ok {
		t.Fatalf("missing gortex entry in %s: %#v", path, cfg)
	}
	return entry
}

func TestMuseProjectWritesMCPRoutingAndSkill(t *testing.T) {
	env := museTestEnv(t)
	a := New()

	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	// .mcp.json + AGENTS.md block + one generated skill.
	agentstest.AssertCountsByAction(t, res, map[agents.ActionKind]int{agents.ActionCreate: 3})

	entry := readMCPServer(t, projectMCPPath(env.Root))
	if entry["command"] != "gortex" {
		t.Fatalf("command = %#v, want gortex", entry["command"])
	}
	if entry["type"] != "stdio" {
		t.Fatalf("type = %#v, want stdio", entry["type"])
	}

	if _, err := os.Stat(filepath.Join(ConfigDir(env.Home), "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("project mode should not write user settings.json, stat err=%v", err)
	}

	agentstest.AssertIdempotent(t, a, env)
}

func TestMuseProjectPreservesOtherServers(t *testing.T) {
	env := museTestEnv(t)
	path := projectMCPPath(env.Root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `{"mcpServers":{"other":{"command":"other","args":[]}}}`
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := New().Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	agentstest.AssertCountsByAction(t, res, map[agents.ActionKind]int{agents.ActionCreate: 2, agents.ActionMerge: 1})

	cfg := agentstest.ReadJSON(t, path)
	if _, ok := cfg["mcpServers"].(map[string]any)["other"]; !ok {
		t.Fatalf("other server was not preserved: %#v", cfg)
	}
}

func TestMuseProjectHealsTypelessAuthoredEntry(t *testing.T) {
	env := museTestEnv(t)
	path := projectMCPPath(env.Root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `{"mcpServers":{"gortex":{"command":"gortex","args":["mcp"],"env":{"GORTEX_EXTRA":"1"}}}}`
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	entry := readMCPServer(t, path)
	if entry["type"] != "stdio" {
		t.Fatalf("type = %#v, want healed stdio", entry["type"])
	}
	if envMap, ok := entry["env"].(map[string]any); !ok || envMap["GORTEX_EXTRA"] != "1" {
		t.Fatalf("user extras were not preserved: %#v", entry)
	}
}

func TestMuseProjectLeavesUserOwnedEntryAlone(t *testing.T) {
	env := museTestEnv(t)
	path := projectMCPPath(env.Root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `{"mcpServers":{"gortex":{"command":"other-server","args":[]}}}`
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	entry := readMCPServer(t, path)
	if entry["command"] != "other-server" {
		t.Fatalf("user-owned entry was clobbered: %#v", entry)
	}
}

func TestMuseGlobalWritesSettingsAndCuratedSkills(t *testing.T) {
	env := museTestEnv(t)
	env.Mode = agents.ModeGlobal
	a := New()

	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}

	entry := readMCPServer(t, SettingsPath(env.Home))
	if entry["type"] != "stdio" {
		t.Fatalf("type = %#v, want stdio", entry["type"])
	}

	// settings.json plus one file per curated skill.
	want := map[agents.ActionKind]int{agents.ActionCreate: 1 + len(CuratedSkillNames())}
	agentstest.AssertCountsByAction(t, res, want)

	agentstest.AssertIdempotent(t, a, env)
}

func TestMuseGlobalPreservesSettingsKeys(t *testing.T) {
	env := museTestEnv(t)
	env.Mode = agents.ModeGlobal
	path := SettingsPath(env.Home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `{"schema_version":1,"model":"muse-spark-1.3"}`
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	cfg := agentstest.ReadJSON(t, path)
	if cfg["model"] != "muse-spark-1.3" {
		t.Fatalf("user settings keys were not preserved: %#v", cfg)
	}
}

func TestMuseDetectRequiresBinaryOrConfigDir(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	a := New()

	// PATH may or may not carry a muse binary in CI; the config-dir
	// half must hold either way.
	if _, err := os.Stat(ConfigDir(env.Home)); !os.IsNotExist(err) {
		t.Fatalf("fresh test home should not carry a muse config dir")
	}
	if err := os.MkdirAll(ConfigDir(env.Home), 0o755); err != nil {
		t.Fatal(err)
	}
	if detected, _ := a.Detect(env); !detected {
		t.Fatalf("config dir present but not detected")
	}
}

func TestMusePlanCoversGlobalAndProject(t *testing.T) {
	env := museTestEnv(t)
	a := New()

	project, err := a.Plan(env)
	if err != nil {
		t.Fatalf("project plan: %v", err)
	}
	if len(project.Files) != 3 {
		t.Fatalf("project plan files = %d, want .mcp.json + AGENTS.md + 1 skill", len(project.Files))
	}

	env.Mode = agents.ModeGlobal
	global, err := a.Plan(env)
	if err != nil {
		t.Fatalf("global plan: %v", err)
	}
	if len(global.Files) != 1+len(CuratedSkillNames()) {
		t.Fatalf("global plan files = %d, want settings.json + curated skills", len(global.Files))
	}
}
