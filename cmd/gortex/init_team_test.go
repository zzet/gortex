package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/testenv"
)

// runInitTeam runs `gortex init --team` on a fresh repository, after setup has
// adjusted the flags and seeded the repository. The package-level init flags
// are restored afterwards. It returns the repository with what init wrote to
// stderr.
func runInitTeam(t *testing.T, setup func(repo string)) (repo, stderr string, err error) {
	t.Helper()
	saved := struct {
		yes, team, skills, hooksOnly, dryRun bool
		agents, agentsSkip                   string
	}{initYes, initTeam, initSkills, initHooksOnly, initDryRun, initAgents, initAgentsSkip}
	t.Cleanup(func() {
		initYes, initTeam, initSkills, initHooksOnly, initDryRun = saved.yes, saved.team, saved.skills, saved.hooksOnly, saved.dryRun
		initAgents, initAgentsSkip = saved.agents, saved.agentsSkip
	})

	repo = t.TempDir()
	testenv.SandboxAt(t, t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	initYes, initTeam, initSkills, initHooksOnly, initDryRun = true, true, false, false, false
	initAgents, initAgentsSkip = "claude-code", ""
	if setup != nil {
		setup(repo)
	}

	var out, errOut bytes.Buffer
	initCmd.SetOut(&out)
	initCmd.SetErr(&errOut)
	t.Cleanup(func() {
		initCmd.SetOut(nil)
		initCmd.SetErr(nil)
	})
	err = runInit(initCmd, []string{repo})
	return repo, errOut.String(), err
}

// TestInitTeamNextStep: `gortex init --team` reaches the Claude Code adapter,
// and the summary sends everyone to install the plugin only when --team was
// passed and the project's shared settings enable it (#971).
func TestInitTeamNextStep(t *testing.T) {
	shared := func(body string) func(string) {
		return func(repo string) { writeClaudeSettings(t, filepath.Join(repo, ".claude", "settings.json"), body) }
	}
	for _, tc := range []struct {
		name  string
		setup func(repo string)
		step  bool
	}{
		{name: "team", step: true},
		{name: "team, dry run", setup: func(string) { initDryRun = true }},
		{name: "team, plugin kept off in the shared settings", setup: shared(`{"enabledPlugins":{"gortex@gortex":false}}`)},
		{name: "no team, plugin on in the shared settings", setup: func(repo string) {
			initTeam = false
			shared(`{"enabledPlugins":{"gortex@gortex":true}}`)(repo)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := runInitTeam(t, tc.setup)
			if err != nil {
				t.Fatalf("runInit: %v\nstderr: %s", err, stderr)
			}
			if got := strings.Contains(stderr, "claude plugin install gortex@gortex --scope project"); got != tc.step {
				t.Errorf("the summary names the install step: %v, want %v\n%s", got, tc.step, stderr)
			}
		})
	}
}

// TestInitTeamNeedsClaudeCode: --team is refused, before anything is written,
// when the run would not reach the Claude Code adapter that carries it out.
func TestInitTeamNeedsClaudeCode(t *testing.T) {
	for name, setup := range map[string]func(string){
		"claude-code skipped":    func(string) { initAgents, initAgentsSkip = "", "claude-code" },
		"claude-code not listed": func(string) { initAgents = "cursor" },
		"hooks only":             func(string) { initHooksOnly = true },
	} {
		t.Run(name, func(t *testing.T) {
			repo, _, err := runInitTeam(t, setup)
			if err == nil || !strings.Contains(err.Error(), "--team") {
				t.Errorf("runInit error = %v, want one about --team", err)
			}
			if entries, _ := os.ReadDir(repo); len(entries) != 0 {
				t.Errorf("init wrote %v before refusing", entries)
			}
		})
	}
}
