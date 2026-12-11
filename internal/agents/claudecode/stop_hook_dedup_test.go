package claudecode

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

// TestStopHookDedupGlobalThenProject verifies that installing project hooks
// while a user-level Gortex Stop hook already exists skips the project Stop
// hook, leaving exactly one effective Stop hook across both settings files.
func TestStopHookDedupGlobalThenProject(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	SetConfigDirOverride("")
	env, _ := agentstest.NewEnv(t)
	env.InstallHooks = true
	a := New()

	// 1. Install globally first.
	globalEnv := env
	globalEnv.Mode = agents.ModeGlobal
	if _, err := a.Apply(globalEnv, agents.ApplyOpts{}); err != nil {
		t.Fatalf("global apply: %v", err)
	}
	userPath := userSettingsPath(env.Home)
	if !settingsFileHasGortexHook(userPath, "Stop") {
		t.Fatalf("expected global Stop hook in %s", userPath)
	}

	// 2. Install into the project second.
	var stderr bytes.Buffer
	projectEnv := env
	projectEnv.Mode = agents.ModeProject
	projectEnv.Stderr = &stderr
	if _, err := a.Apply(projectEnv, agents.ApplyOpts{}); err != nil {
		t.Fatalf("project apply: %v", err)
	}

	projectPath := filepath.Join(env.Root, ".claude", "settings.local.json")
	if settingsFileHasGortexHook(projectPath, "Stop") {
		t.Errorf("project settings %s should skip Stop hook when user settings %s already declares one", projectPath, userPath)
	}
	if !settingsFileHasGortexHook(projectPath, "PreToolUse") {
		t.Errorf("project settings %s should still install non-Stop hooks", projectPath)
	}
	if !strings.Contains(stderr.String(), "skipping Stop hook") {
		t.Errorf("expected clear skip notice on stderr, got: %q", stderr.String())
	}

	state := InspectWithProject(env.Home, env.Root)
	if got := state.Hooks["Stop"]; got != 1 {
		t.Errorf("effective Stop hook count = %d, want 1 (sources=%+v)", got, state.HookSources)
	}

	// Re-running project install stays idempotent and keeps Stop absent.
	action, err := InstallProjectHookWithMode(&stderr, env.Home, projectPath, env.HookMode, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("idempotent project hook install: %v", err)
	}
	if action.Action != agents.ActionSkip {
		t.Errorf("re-run action = %v, want %v", action.Action, agents.ActionSkip)
	}
	if settingsFileHasGortexHook(projectPath, "Stop") {
		t.Errorf("re-run unexpectedly added Stop hook to %s", projectPath)
	}
}

// TestStopHookDedupProjectThenGlobal verifies the reverse installation order:
// installing globally when a project settings file already declares a Gortex
// Stop hook emits a clear warning naming both files, and InspectWithProject
// surfaces both sources so `gortex doctor` flags the duplicate.
func TestStopHookDedupProjectThenGlobal(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	SetConfigDirOverride("")
	env, _ := agentstest.NewEnv(t)
	env.InstallHooks = true
	a := New()

	// 1. Install into the project first.
	projectEnv := env
	projectEnv.Mode = agents.ModeProject
	if _, err := a.Apply(projectEnv, agents.ApplyOpts{}); err != nil {
		t.Fatalf("project apply: %v", err)
	}
	projectPath := filepath.Join(env.Root, ".claude", "settings.local.json")
	if !settingsFileHasGortexHook(projectPath, "Stop") {
		t.Fatalf("expected project Stop hook in %s", projectPath)
	}

	// 2. Install globally second.
	var stderr bytes.Buffer
	globalEnv := env
	globalEnv.Mode = agents.ModeGlobal
	globalEnv.Stderr = &stderr
	if _, err := a.Apply(globalEnv, agents.ApplyOpts{}); err != nil {
		t.Fatalf("global apply: %v", err)
	}

	userPath := userSettingsPath(env.Home)
	if !settingsFileHasGortexHook(userPath, "Stop") {
		t.Fatalf("expected global Stop hook in %s", userPath)
	}
	warn := stderr.String()
	for _, want := range []string{"Stop hook", projectPath, userPath} {
		if !strings.Contains(warn, want) {
			t.Errorf("global apply warning missing %q: %q", want, warn)
		}
	}

	state := InspectWithProject(env.Home, env.Root)
	if got := state.Hooks["Stop"]; got != 2 {
		t.Errorf("effective Stop hook count = %d, want 2 across global and project (sources=%+v)", got, state.HookSources)
	}
	if len(state.HookSources) != 2 {
		t.Errorf("HookSources len = %d, want 2: %+v", len(state.HookSources), state.HookSources)
	}
}

// TestInspectWithProjectDoesNotDoubleCountSameFile guards against double
// counting when a user runs doctor from their home directory.
func TestInspectWithProjectDoesNotDoubleCountSameFile(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	SetConfigDirOverride("")
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("global apply: %v", err)
	}

	state := InspectWithProject(env.Home, env.Home)
	if got := state.Hooks["Stop"]; got != 1 {
		t.Errorf("Stop hooks when projectRoot == home = %d, want 1", got)
	}
	if len(state.HookSources) != 1 {
		t.Errorf("HookSources len = %d, want 1: %+v", len(state.HookSources), state.HookSources)
	}
}
