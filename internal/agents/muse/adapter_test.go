package muse

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
	"github.com/zzet/gortex/internal/agents/copilotcli"
)

func museTestEnv(t *testing.T) agents.Env {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", "")
	env, _ := agentstest.NewEnv(t)
	// Detect keys off the config directory, so materialise it: this
	// keeps the tests hermetic whether or not the `muse` binary is on
	// PATH.
	if err := os.MkdirAll(configDir(env.Home), 0o755); err != nil {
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
	if _, hasType := entry["type"]; hasType {
		t.Fatalf("project entries carry no type key, got %#v", entry["type"])
	}

	if _, err := os.Stat(filepath.Join(configDir(env.Home), "settings.json")); !os.IsNotExist(err) {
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

func TestMuseProjectHealsStaleCommandKeepsTypeless(t *testing.T) {
	env := museTestEnv(t)
	path := projectMCPPath(env.Root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// Stale legacy args on a typeless entry: the launch normalises
	// but no `type` key is added — project scope never writes one.
	// (An absolute-path gortex binary is a recognised legacy form and
	// is deliberately left in place.)
	seed := `{"mcpServers":{"gortex":{"command":"gortex","args":["mcp","--index","."],"env":{"GORTEX_EXTRA":"1"}}}}`
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	entry := readMCPServer(t, path)
	if args, ok := entry["args"].([]any); !ok || len(args) != 1 || args[0] != "mcp" {
		t.Fatalf("args = %#v, want normalised [mcp]", entry["args"])
	}
	if _, hasType := entry["type"]; hasType {
		t.Fatalf("project heal must not add a type key, got %#v", entry["type"])
	}
	if envMap, ok := entry["env"].(map[string]any); !ok || envMap["GORTEX_EXTRA"] != "1" {
		t.Fatalf("user extras were not preserved: %#v", entry)
	}
}

func TestMuseProjectLeavesForeignTypeAlone(t *testing.T) {
	env := museTestEnv(t)
	path := projectMCPPath(env.Root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// The copilot-cli adapter forces "type": "local" on this same
	// entry. It does not load in Muse, but rewriting it would start a
	// back-and-forth on every init, so it stays exactly as it is.
	for _, typ := range []string{"local", "stdio"} {
		seed := `{"mcpServers":{"gortex":{"type":"` + typ + `","command":"gortex","args":["mcp"]}}}`
		if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
			t.Fatalf("apply: %v", err)
		}
		entry := readMCPServer(t, path)
		if entry["type"] != typ {
			t.Fatalf("type = %#v, want untouched %q", entry["type"], typ)
		}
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

func TestMuseGlobalSeedsSchemaVersionOnNewFile(t *testing.T) {
	env := museTestEnv(t)
	env.Mode = agents.ModeGlobal
	path := SettingsPath(env.Home)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("test setup should start without settings.json: %v", err)
	}

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// The host refuses to start on a settings file without
	// schema_version, so a file we create must carry it.
	cfg := agentstest.ReadJSON(t, path)
	if cfg["schema_version"] != float64(1) {
		t.Fatalf("schema_version = %#v, want 1", cfg["schema_version"])
	}
	entry := readMCPServer(t, path)
	if entry["type"] != "stdio" {
		t.Fatalf("type = %#v, want stdio", entry["type"])
	}
}

func TestMuseGlobalSeedsSchemaVersionOnDegenerateFile(t *testing.T) {
	for name, seed := range map[string]string{
		"empty":     ``,
		"malformed": `{not json`,
	} {
		t.Run(name, func(t *testing.T) {
			env := museTestEnv(t)
			env.Mode = agents.ModeGlobal
			path := SettingsPath(env.Home)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
				t.Fatal(err)
			}

			if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
				t.Fatalf("apply: %v", err)
			}

			// Both arrive as an empty map (a malformed file is
			// backed up to .bak first), so both must end up with
			// the schema the host requires.
			cfg := agentstest.ReadJSON(t, path)
			if cfg["schema_version"] != float64(1) {
				t.Fatalf("schema_version = %#v, want 1", cfg["schema_version"])
			}
			entry := readMCPServer(t, path)
			if entry["command"] != "gortex" {
				t.Fatalf("command = %#v, want gortex", entry["command"])
			}
		})
	}
}

func TestMuseGlobalUsesLegacyRootKey(t *testing.T) {
	env := museTestEnv(t)
	env.Mode = agents.ModeGlobal
	path := SettingsPath(env.Home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `{"schema_version":1,"mcp_servers":{"other":{"command":"other","args":[]}}}`
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// The entry lands under the legacy key the file already uses;
	// adding "mcpServers" next to "mcp_servers" would turn every
	// server in the file off.
	cfg := agentstest.ReadJSON(t, path)
	if _, exists := cfg["mcpServers"]; exists {
		t.Fatalf("must not add mcpServers next to mcp_servers: %#v", cfg)
	}
	legacy, ok := cfg["mcp_servers"].(map[string]any)
	if !ok {
		t.Fatalf("legacy root key lost: %#v", cfg)
	}
	entry, ok := legacy["gortex"].(map[string]any)
	if !ok || entry["command"] != "gortex" {
		t.Fatalf("gortex entry missing under mcp_servers: %#v", cfg)
	}
}

func TestMuseGlobalLeavesTransportEntryAlone(t *testing.T) {
	env := museTestEnv(t)
	env.Mode = agents.ModeGlobal
	path := SettingsPath(env.Home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `{"schema_version":1,"mcpServers":{"gortex":{"transport":"stdio","command":"gortex","args":["mcp"]}}}`
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// A legacy transport spelling loads as-is; adding "type" next to
	// it would mix spellings, so the entry stays untouched.
	entry := readMCPServer(t, path)
	if entry["transport"] != "stdio" {
		t.Fatalf("transport = %#v, want untouched stdio", entry["transport"])
	}
	if _, hasType := entry["type"]; hasType {
		t.Fatalf("must not add type next to transport, got %#v", entry["type"])
	}
}

func TestMuseProjectWarnsOnForeignTypeOnly(t *testing.T) {
	setup := func(t *testing.T, seed string) (agents.Env, *bytes.Buffer) {
		t.Helper()
		t.Setenv("XDG_CONFIG_HOME", "")
		env, buf := agentstest.NewEnv(t)
		if err := os.MkdirAll(configDir(env.Home), 0o755); err != nil {
			t.Fatal(err)
		}
		path := projectMCPPath(env.Root)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
			t.Fatal(err)
		}
		return env, buf
	}

	// Copilot's `local` on a Gortex-launching entry: warn, since the
	// host will not load it.
	env, buf := setup(t, `{"mcpServers":{"gortex":{"type":"local","command":"gortex","args":["mcp"]}}}`)
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !strings.Contains(buf.String(), "does not load") {
		t.Fatalf("expected foreign-type warning, got: %q", buf.String())
	}

	// A user-owned remote entry is their deliberate config: silent.
	env, buf = setup(t, `{"mcpServers":{"gortex":{"type":"http","command":"other-server","args":[]}}}`)
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if strings.Contains(buf.String(), "does not load") {
		t.Fatalf("user-owned entry must not warn, got: %q", buf.String())
	}
}

func TestMuseProjectAndCopilotConverge(t *testing.T) {
	env := museTestEnv(t)
	force := agents.ApplyOpts{ForceDetect: true}
	mcpPath := projectMCPPath(env.Root)

	fileAction := func(res *agents.Result) agents.FileAction {
		t.Helper()
		for _, f := range res.Files {
			if f.Path == mcpPath {
				return f
			}
		}
		t.Fatalf("no .mcp.json action in %#v", res.Files)
		return agents.FileAction{}
	}

	// Pass 1-2: muse creates the typeless entry, copilot reconciles its
	// own "type": "local" onto it. Passes 3-4 must then both skip the
	// file: muse leaves copilot's type alone and copilot finds its own
	// value already current.
	if _, err := New().Apply(env, force); err != nil {
		t.Fatalf("muse apply 1: %v", err)
	}
	if _, err := copilotcli.New().Apply(env, force); err != nil {
		t.Fatalf("copilot apply 1: %v", err)
	}

	res3, err := New().Apply(env, force)
	if err != nil {
		t.Fatalf("muse apply 2: %v", err)
	}
	if got := fileAction(res3); got.Action != agents.ActionSkip {
		t.Fatalf("muse second pass: .mcp.json action = %v, want skip", got.Action)
	}

	res4, err := copilotcli.New().Apply(env, force)
	if err != nil {
		t.Fatalf("copilot apply 2: %v", err)
	}
	if got := fileAction(res4); got.Action != agents.ActionSkip {
		t.Fatalf("copilot second pass: .mcp.json action = %v, want skip", got.Action)
	}
}

func TestMuseDetectRequiresBinaryOrconfigDir(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	a := New()

	// PATH may or may not carry a muse binary in CI; the config-dir
	// half must hold either way.
	if _, err := os.Stat(configDir(env.Home)); !os.IsNotExist(err) {
		t.Fatalf("fresh test home should not carry a muse config dir")
	}
	if err := os.MkdirAll(configDir(env.Home), 0o755); err != nil {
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
