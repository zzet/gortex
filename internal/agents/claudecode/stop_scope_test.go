package claudecode

import (
	"bytes"
	"encoding/json"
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

func applyScope(t *testing.T, env agents.Env, mode agents.Mode) *agents.Result {
	t.Helper()
	env.Mode = mode
	res, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true})
	if err != nil {
		t.Fatalf("apply (%v): %v", mode, err)
	}
	return res
}

func stderrOf(env agents.Env) string {
	return env.Stderr.(interface{ String() string }).String()
}

// writeStop writes a settings file with one Stop entry containing the commands.
func writeStop(t *testing.T, path string, commands ...string) {
	t.Helper()
	hooks := make([]map[string]string, 0, len(commands))
	for _, command := range commands {
		hooks = append(hooks, map[string]string{"type": "command", "command": command})
	}
	encoded, err := json.Marshal(hooks)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"hooks":{"Stop":[{"hooks":` + string(encoded) + `}]}}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A bare "gortex hook" is a live declaration wherever the test runs; an
// absolute path under the temp dir would read as ephemeral.
const liveStopCommand = "gortex hook"

func missingStopCommand(t *testing.T) string {
	t.Helper()
	missing := filepath.ToSlash(filepath.Join(t.TempDir(), "missing bin", "gortex"))
	return shellSafeHookBinary(missing) + " hook"
}

func localSettings(env agents.Env) string {
	return filepath.Join(env.Root, ".claude", "settings.local.json")
}

func TestStopHookGlobalThenProjectWarnsAndKeepsBoth(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	applyScope(t, env, agents.ModeGlobal)
	buf.Reset()
	res := applyScope(t, env, agents.ModeProject)

	user := userSettingsPath(env.Home)
	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %v, want the duplicate-Stop warning", res.Warnings)
	}
	for _, want := range []string{user, localSettings(env), "remove the Gortex Stop entry"} {
		if !strings.Contains(res.Warnings[0], want) {
			t.Errorf("warning does not mention %q: %s", want, res.Warnings[0])
		}
	}
	if strings.Contains(buf.String(), "Stop hook is declared in both") {
		t.Errorf("warning duplicated on stderr:\n%s", buf.String())
	}
	if got := stopCount(env); got != 2 {
		t.Fatalf("Stop hooks across scopes = %d, want 2 (warn, never remove)", got)
	}
	if c, _, _ := countSettingsHooks(user); c["Stop"] != 1 {
		t.Errorf("user Stop = %d, want it untouched", c["Stop"])
	}
	if c, _, _ := countSettingsHooks(localSettings(env)); c["Stop"] != 1 || c["PreToolUse"] == 0 {
		t.Errorf("project hooks = %+v, want Stop and PreToolUse installed", c)
	}
}

func TestStopHookProjectThenGlobalWarnsAndKeepsBoth(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	applyScope(t, env, agents.ModeProject)
	res := applyScope(t, env, agents.ModeGlobal)

	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %v, want the duplicate-Stop warning", res.Warnings)
	}
	for _, want := range []string{userSettingsPath(env.Home), localSettings(env), "remove the Gortex Stop entry"} {
		if !strings.Contains(res.Warnings[0], want) {
			t.Errorf("warning does not mention %q: %s", want, res.Warnings[0])
		}
	}
	if got := stopCount(env); got != 2 {
		t.Fatalf("Stop hooks across scopes = %d, want 2", got)
	}
}

// Re-running init over a repo that already has both keeps installing Stop,
// warns again, and deletes nothing.
func TestStopHookInitRerunWithBothScopes(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	applyScope(t, env, agents.ModeGlobal)
	applyScope(t, env, agents.ModeProject)
	buf.Reset()
	res := applyScope(t, env, agents.ModeProject)

	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], userSettingsPath(env.Home)) {
		t.Errorf("re-run did not warn about the user-scope Stop: %v", res.Warnings)
	}
	if got := stopCount(env); got != 2 {
		t.Fatalf("Stop hooks across scopes = %d, want 2 after re-run", got)
	}
}

func TestInstallProjectHookInstallsStopAndWarnsForUserScope(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home, root := t.TempDir(), t.TempDir()
	writeStop(t, userSettingsPath(home), liveStopCommand)
	var buf bytes.Buffer
	if _, err := InstallProjectHook(&buf, root, home, "", agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(root, ".claude", "settings.local.json")
	if c, _, _ := countSettingsHooks(local); c["Stop"] != 1 || c["PreToolUse"] == 0 {
		t.Fatalf("counts = %v, want Stop and PreToolUse", c)
	}
	for _, want := range []string{userSettingsPath(home), local} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("warning does not mention %q:\n%s", want, buf.String())
		}
	}
}

func TestInstallProjectHookWarnsForSharedProjectSettings(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home, root := t.TempDir(), t.TempDir()
	shared := filepath.Join(root, ".claude", "settings.json")
	writeStop(t, shared, liveStopCommand)
	var buf bytes.Buffer
	if _, err := InstallProjectHook(&buf, root, home, "", agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := countSettingsHooks(filepath.Join(root, ".claude", "settings.local.json")); c["Stop"] != 1 {
		t.Fatalf("local Stop = %d, want installed", c["Stop"])
	}
	if !strings.Contains(buf.String(), shared) {
		t.Errorf("warning does not name the shared settings file:\n%s", buf.String())
	}
	if c, _, _ := countSettingsHooks(shared); c["Stop"] != 1 {
		t.Errorf("shared Stop = %d, want it untouched", c["Stop"])
	}
}

// A Stop that cannot run does not count as already declared: no warning in
// either direction.
func TestBrokenStopInOtherScopeIsNotADeclaration(t *testing.T) {
	cases := map[string]string{
		"missing binary":  missingStopCommand(t),
		"not gortex hook": "echo gortex",
		"gortex no hook":  "gortex serve",
	}
	for name, command := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			home, root := t.TempDir(), t.TempDir()
			writeStop(t, userSettingsPath(home), command)
			var buf bytes.Buffer
			if _, err := InstallProjectHook(&buf, root, home, "", agents.ApplyOpts{}); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(buf.String(), "Stop hook is declared in both") {
				t.Errorf("init warned about a broken user Stop:\n%s", buf.String())
			}
			if c, _, _ := countSettingsHooks(filepath.Join(root, ".claude", "settings.local.json")); c["Stop"] != 1 {
				t.Errorf("project Stop = %d, want installed", c["Stop"])
			}
			if user, project := StopScopes(home, root); len(user) != 0 || len(project) != 1 {
				t.Errorf("StopScopes = %v / %v, want only the project Stop", user, project)
			}
		})
	}

	t.Run("install over broken project stop", func(t *testing.T) {
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		env, buf := agentstest.NewEnv(t)
		env.Stderr = buf
		writeStop(t, localSettings(env), missingStopCommand(t))
		res := applyScope(t, env, agents.ModeGlobal)
		if len(res.Warnings) != 0 {
			t.Fatalf("warned about a broken project Stop: %v", res.Warnings)
		}
	})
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
	user, project := StopScopes(env.Home, env.Root)
	if len(user) != 1 || len(project) != 1 {
		t.Fatalf("StopScopes = %v / %v, want one file per scope", user, project)
	}
}

func TestStopHookRootIsHome(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	env.Root = env.Home
	res := applyScope(t, env, agents.ModeGlobal)
	if len(res.Warnings) != 0 {
		t.Fatalf("false duplicate warning for the file just written: %v", res.Warnings)
	}
	sources := HookSources(env.Home, env.Root)
	if len(sources) != 1 || sources[0].Hooks["Stop"] != 1 {
		t.Fatalf("HookSources from $HOME = %+v, want one file with one Stop", sources)
	}
}

func TestUserSettingsLocalStopIsNotUserScope(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, buf := agentstest.NewEnv(t)
	env.Stderr = buf
	// Claude Code never loads ~/.claude/settings.local.json at user scope.
	writeStop(t, userSettingsLocalPath(env.Home), liveStopCommand)
	applyScope(t, env, agents.ModeProject)
	if strings.Contains(stderrOf(env), "Stop hook is declared in both") {
		t.Errorf("warned about a file Claude Code does not load:\n%s", stderrOf(env))
	}
	if c, _, _ := countSettingsHooks(localSettings(env)); c["Stop"] != 1 {
		t.Fatalf("project Stop = %d, want 1", c["Stop"])
	}
}

// A dry run changes nothing, so it reports no duplicate-Stop warning either.
func TestStopScopeWarningSkippedOnDryRun(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, _ := agentstest.NewEnv(t)
	writeStop(t, filepath.Join(env.Root, ".claude", "settings.local.json"), liveStopCommand)
	writeStop(t, userSettingsPath(env.Home), liveStopCommand)
	for _, mode := range []agents.Mode{agents.ModeGlobal, agents.ModeProject} {
		env.Mode = mode
		res, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true, DryRun: true})
		if err != nil {
			t.Fatalf("apply (%v): %v", mode, err)
		}
		if len(res.Warnings) != 0 {
			t.Errorf("mode %v: dry run warnings = %v, want none", mode, res.Warnings)
		}
	}
}

// One Stop entry holding a broken Gortex command before a live one is still
// a single, live declaration.
func TestScanSettingsHooksMixedStopEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeStop(t, path, missingStopCommand(t), liveStopCommand)
	scan := scanSettingsHooks(path)
	if scan.counts["Stop"] != 1 || scan.liveStop != 1 {
		t.Fatalf("counts=%v liveStop=%d, want one entry and one live Stop", scan.counts, scan.liveStop)
	}
}
