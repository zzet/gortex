package claudecode

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

// TestRemoveGlobalKeepsCustomisedAndAddedFiles pins issue #3157: uninstall
// --global may only delete a skill, command or sub-agent whose bytes are
// still one Gortex shipped. Changed files and files the user added to a
// skill folder must survive, and the preview + dry run must agree.
func TestRemoveGlobalKeepsCustomisedAndAddedFiles(t *testing.T) {
	env, stderr := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = true
	a := New()
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	configDir := filepath.Join(env.Home, ".claude")

	// Customised skill, command and sub-agent, all from the issue repro.
	skillDir := filepath.Join(configDir, "skills", "gortex-add-test")
	skillPath := filepath.Join(skillDir, "SKILL.md")
	skillBody := GlobalSkills["gortex-add-test"] + "\n<!-- my local note -->\n"
	if err := os.WriteFile(skillPath, []byte(skillBody), 0o644); err != nil {
		t.Fatal(err)
	}
	extraPath := filepath.Join(skillDir, "my-notes.md")
	if err := os.WriteFile(extraPath, []byte("my notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmdPath := filepath.Join(configDir, "commands", "gortex-add-test.md")
	cmdBody := SlashCommands["gortex-add-test.md"] + "\n<!-- local -->\n"
	if err := os.WriteFile(cmdPath, []byte(cmdBody), 0o644); err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(configDir, "agents", "gortex-impact.md")
	agentBody := SubAgents["gortex-impact.md"] + "\n<!-- local -->\n"
	if err := os.WriteFile(agentPath, []byte(agentBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// An untouched shipped skill: its SKILL.md goes and the empty folder is
	// pruned. A second one carries a user-added sibling file: the folder
	// stays because it is not empty.
	plainDir := filepath.Join(configDir, "skills", "gortex-guide")
	plainPath := filepath.Join(plainDir, "SKILL.md")
	sharedDir := filepath.Join(configDir, "skills", "gortex-explore")
	sharedPath := filepath.Join(sharedDir, "SKILL.md")
	sharedExtra := filepath.Join(sharedDir, "user-file.md")
	if err := os.WriteFile(sharedExtra, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	preview := GlobalArtifacts(env.Home)
	for _, kept := range []string{skillPath, cmdPath, agentPath} {
		if slices.Contains(preview, kept) {
			t.Errorf("preview promises to delete customised file %s", kept)
		}
	}
	for _, toRemove := range []string{plainPath, sharedPath} {
		if !slices.Contains(preview, toRemove) {
			t.Errorf("preview misses shipped file %s: %v", toRemove, preview)
		}
	}

	// Dry run counts the same removals and touches nothing.
	dryRemoved, dryFailures := a.RemoveGlobal(env, agents.ApplyOpts{DryRun: true})
	if len(dryFailures) != 0 {
		t.Fatalf("dry-run RemoveGlobal failures: %v", dryFailures)
	}
	if dryRemoved == 0 {
		t.Fatal("dry run should count what it would remove")
	}
	for _, p := range []string{skillPath, extraPath, cmdPath, agentPath, plainPath, sharedPath, sharedExtra} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("dry run removed %s: %v", p, err)
		}
	}

	removed, failures := a.RemoveGlobal(env, agents.ApplyOpts{})
	if len(failures) != 0 {
		t.Fatalf("RemoveGlobal failures: %v", failures)
	}
	if removed != dryRemoved {
		t.Errorf("dry run counted %d removals, real run removed %d", dryRemoved, removed)
	}

	// Customised files survive byte-for-byte.
	for path, want := range map[string]string{
		skillPath:   skillBody,
		extraPath:   "my notes\n",
		cmdPath:     cmdBody,
		agentPath:   agentBody,
		sharedExtra: "keep me\n",
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("customised file was deleted: %s: %v", path, err)
			continue
		}
		if string(got) != want {
			t.Errorf("customised file %s changed:\n%s", path, got)
		}
	}
	if _, err := os.Stat(plainPath); !os.IsNotExist(err) {
		t.Errorf("shipped skill %s survived removal (err=%v)", plainPath, err)
	}
	if _, err := os.Stat(plainDir); !os.IsNotExist(err) {
		t.Errorf("emptied skill folder %s was not pruned (err=%v)", plainDir, err)
	}
	if _, err := os.Stat(sharedPath); !os.IsNotExist(err) {
		t.Errorf("shipped SKILL.md %s survived removal (err=%v)", sharedPath, err)
	}
	if _, err := os.Stat(sharedDir); err != nil {
		t.Errorf("skill folder with a user file was pruned: %v", err)
	}

	log := stderr.String()
	for _, kept := range []string{skillPath, cmdPath, agentPath} {
		if !strings.Contains(log, "keeping customised") || !strings.Contains(log, kept) {
			t.Errorf("expected a 'keeping customised' warning mentioning %s in log:\n%s", kept, log)
		}
	}

	if got := GlobalArtifacts(env.Home); len(got) != 0 {
		t.Errorf("GlobalArtifacts should be empty after RemoveGlobal, got %v", got)
	}
}
