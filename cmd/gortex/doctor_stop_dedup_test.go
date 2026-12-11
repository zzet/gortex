package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/claudecode"
	"github.com/zzet/gortex/internal/doctor"
	"github.com/zzet/gortex/internal/hooks"
	"github.com/zzet/gortex/internal/testenv"
)

func claudeRuntime(t *testing.T, runtime doctorRuntime) doctorAgentRuntime {
	t.Helper()
	for _, a := range runtime.Agents {
		if a.Agent == hooks.AgentClaudeCode {
			return a
		}
	}
	t.Fatal("doctor reported nothing for claude-code")
	return doctorAgentRuntime{}
}

// TestDoctorWarnsAboutDuplicateClaudeStopHook verifies that `gortex doctor`
// detects a Gortex Stop hook declared in both user-level and project-level
// Claude Code settings files, and stays silent about Stop when global-then-
// project installation skips the project Stop hook.
func TestDoctorWarnsAboutDuplicateClaudeStopHook(t *testing.T) {
	t.Run("duplicate Stop in user and project settings is reported", func(t *testing.T) {
		home := t.TempDir()
		projectRoot := t.TempDir()
		testenv.SandboxAt(t, home)
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		claudecode.SetConfigDirOverride("")

		userSettings := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(userSettings), 0o755); err != nil {
			t.Fatal(err)
		}
		stopOnly := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/tmp/test-gortex hook"}]}]}}`
		if err := os.WriteFile(userSettings, []byte(stopOnly), 0o644); err != nil {
			t.Fatal(err)
		}

		projectSettings := filepath.Join(projectRoot, ".claude", "settings.local.json")
		if err := os.MkdirAll(filepath.Dir(projectSettings), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(projectSettings, []byte(stopOnly), 0o644); err != nil {
			t.Fatal(err)
		}

		got := claudeRuntime(t, collectRuntimeWithRoot(home, projectRoot, 7))
		if got.Install.Hooks["Stop"] != 2 {
			t.Fatalf("Stop count = %d, want 2 (sources=%+v)", got.Install.Hooks["Stop"], got.Install.HookSources)
		}

		found := doctorFinding(t, got, "in both")
		if found.Severity != doctor.SeverityWarn {
			t.Errorf("severity = %s, want %s", found.Severity, doctor.SeverityWarn)
		}
		for _, want := range []string{"Stop", userSettings, projectSettings, "once per declaration"} {
			if !strings.Contains(found.Summary, want) {
				t.Errorf("summary should name %q, got %q", want, found.Summary)
			}
		}
		if !strings.Contains(found.Remedy, "one Gortex declaration of Stop") {
			t.Errorf("remedy should guide removing duplicate Stop declaration, got %q", found.Remedy)
		}
	})

	t.Run("global-then-project install leaves one Stop hook", func(t *testing.T) {
		home := t.TempDir()
		projectRoot := t.TempDir()
		testenv.SandboxAt(t, home)
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		claudecode.SetConfigDirOverride("")

		a := claudecode.New()
		globalEnv := agents.Env{
			Root:         projectRoot,
			Home:         home,
			HookCommand:  "/tmp/test-gortex hook",
			Mode:         agents.ModeGlobal,
			InstallHooks: true,
		}
		if _, err := a.Apply(globalEnv, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("global apply: %v", err)
		}
		projectEnv := globalEnv
		projectEnv.Mode = agents.ModeProject
		if _, err := a.Apply(projectEnv, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("project apply: %v", err)
		}

		got := claudeRuntime(t, collectRuntimeWithRoot(home, projectRoot, 7))
		if got.Install.Hooks["Stop"] != 1 {
			t.Fatalf("Stop count = %d, want 1 (sources=%+v)", got.Install.Hooks["Stop"], got.Install.HookSources)
		}
		for _, f := range got.Findings {
			if strings.Contains(f.Summary, "in both") && strings.Contains(f.Summary, "Stop") {
				t.Errorf("Stop should not be flagged as duplicated after global-then-project install: %+v", f)
			}
		}
	})
}
