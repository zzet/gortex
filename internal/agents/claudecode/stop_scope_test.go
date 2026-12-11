package claudecode

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

// stopCount counts Gortex Stop entries across the settings files Claude Code
// would merge for this env.
func stopCount(env agents.Env) int {
	n := 0
	for _, src := range HookSources(env.Home, env.Root) {
		n += src.Hooks["Stop"]
	}
	return n
}

func applyScope(t *testing.T, env agents.Env, mode agents.Mode) string {
	t.Helper()
	env.Mode = mode
	if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatalf("apply (%v): %v", mode, err)
	}
	return env.Stderr.(interface{ String() string }).String()
}

func TestStopHookInstalledOnceGlobalThenProject(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	applyScope(t, env, agents.ModeGlobal)
	out := applyScope(t, env, agents.ModeProject)

	if got := stopCount(env); got != 1 {
		t.Fatalf("Stop hooks across scopes = %d, want 1", got)
	}
	if !strings.Contains(out, "Stop hook already installed in "+userSettingsPath(env.Home)) {
		t.Errorf("no skip message for the second Stop hook:\n%s", out)
	}
	// Other events keep their project install.
	counts, _, present := countSettingsHooks(filepath.Join(env.Root, ".claude", "settings.local.json"))
	if !present || counts["PreToolUse"] == 0 {
		t.Errorf("project PreToolUse hook was dropped: %+v", counts)
	}
}

func TestStopHookWarnsProjectThenGlobal(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	applyScope(t, env, agents.ModeProject)
	if got := stopCount(env); got != 1 {
		t.Fatalf("project-only Stop hooks = %d, want 1", got)
	}
	env.Mode = agents.ModeGlobal
	res, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "Stop hook is also installed in") {
		t.Errorf("no duplicate warning when installing globally over a project Stop hook: %v", res.Warnings)
	}
}

func TestHookSourcesSeesBothScopes(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	applyScope(t, env, agents.ModeProject)
	// Install the user file directly so the project keeps its Stop hook.
	if _, err := InstallHook(buf, userSettingsPath(env.Home), agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	if got := stopCount(env); got != 2 {
		t.Fatalf("Stop hooks across scopes = %d, want 2 (doctor input)", got)
	}
}

func writeStop(t *testing.T, path, command string) {
	t.Helper()
	body := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + command + `"}]}]}}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStopHookGlobalWarningIsAResultWarning(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	applyScope(t, env, agents.ModeProject)
	env.Mode = agents.ModeGlobal
	res, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "Stop hook is also installed in") {
		t.Fatalf("warnings = %v, want the duplicate-Stop warning", res.Warnings)
	}
}

func TestStopHookRootIsHome(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	env.Root = env.Home
	env.Mode = agents.ModeGlobal
	res, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("false duplicate warning for the file just written: %v", res.Warnings)
	}
	sources := HookSources(env.Home, env.Root)
	if len(sources) != 1 || sources[0].Hooks["Stop"] != 1 {
		t.Fatalf("HookSources from $HOME = %+v, want one file with one Stop", sources)
	}
	if got := stopCount(env); got != 1 {
		t.Fatalf("Stop hooks = %d, want 1", got)
	}
}

func TestUserSettingsLocalStopDoesNotBlockProject(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	// Claude Code never loads ~/.claude/settings.local.json at user scope.
	writeStop(t, userSettingsLocalPath(env.Home), "/bin/gortex hook")
	applyScope(t, env, agents.ModeProject)
	counts, _, _ := countSettingsHooks(filepath.Join(env.Root, ".claude", "settings.local.json"))
	if counts["Stop"] != 1 {
		t.Fatalf("project Stop = %d, want 1", counts["Stop"])
	}
}

func TestProjectSharedSettingsStopBlocksLocal(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	writeStop(t, filepath.Join(env.Root, ".claude", "settings.json"), "/bin/gortex hook")
	applyScope(t, env, agents.ModeProject)
	if got := stopCount(env); got != 1 {
		t.Fatalf("Stop hooks = %d, want 1", got)
	}
}

func TestStopRecognizerIgnoresNonHookCommands(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	writeStop(t, userSettingsPath(env.Home), "echo gortex")
	applyScope(t, env, agents.ModeProject)
	counts, _, _ := countSettingsHooks(filepath.Join(env.Root, ".claude", "settings.local.json"))
	if counts["Stop"] != 1 {
		t.Fatalf("project Stop = %d, want the real hook installed", counts["Stop"])
	}
}

func TestInstallProjectHookSkipsStopForUserScope(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home, root := t.TempDir(), t.TempDir()
	writeStop(t, userSettingsPath(home), "/bin/gortex hook")
	var buf bytes.Buffer
	if _, err := InstallProjectHook(&buf, root, home, "", agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	counts, _, _ := countSettingsHooks(filepath.Join(root, ".claude", "settings.local.json"))
	if counts["Stop"] != 0 || counts["PreToolUse"] == 0 {
		t.Fatalf("counts = %v, want PreToolUse without Stop", counts)
	}
}
