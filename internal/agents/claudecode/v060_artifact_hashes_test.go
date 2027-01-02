package claudecode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
	"github.com/zzet/gortex/internal/profiles"
)

func TestV060ArtifactHashCatalogCoversShippedArtifacts(t *testing.T) {
	for name := range GlobalSkills {
		if v060GlobalSkillHashes[name] == "" {
			t.Errorf("missing v0.60.0 skill fingerprint for %s", name)
		}
	}
	for name := range SlashCommands {
		if v060SlashCommandHashes[name] == "" {
			t.Errorf("missing v0.60.0 command fingerprint for %s", name)
		}
	}
	for name := range SubAgents {
		if v060SubAgentHashes[name] == "" {
			t.Errorf("missing v0.60.0 sub-agent fingerprint for %s", name)
		}
	}
}

func TestPreWorktreeArtifactHashCatalogMatchesShippedBodies(t *testing.T) {
	policy := "\n## Worktree and branch routing\n\n" + profiles.WorktreeBranchRoutingPolicy
	check := func(kind string, current, hashes map[string]string) {
		t.Helper()
		if len(current) != len(hashes) {
			t.Errorf("%s hashes = %d, want %d", kind, len(hashes), len(current))
		}
		for name, body := range current {
			historical := agentstest.BeforeTransientGuidance(body)
			old := strings.Replace(historical, policy, "", 1)
			if old == historical {
				t.Errorf("%s/%s: policy block absent", kind, name)
				continue
			}
			if got := artifactHash([]byte(old)); hashes[name] != got {
				t.Errorf("%s/%s hash = %q, want %q", kind, name, hashes[name], got)
			}
		}
	}
	check("commands", SlashCommands, preWorktreeSlashCommandHashes)
	check("subagents", SubAgents, preWorktreeSubAgentHashes)
}

func TestWriteAgentArtifactMigratesRealPreWorktreeBodiesSafely(t *testing.T) {
	policy := "\n## Worktree and branch routing\n\n" + profiles.WorktreeBranchRoutingPolicy
	for _, tc := range []struct {
		name, current string
		hashes        []string
	}{
		{"command", SlashCommands["gortex-explore.md"], []string{v060SlashCommandHashes["gortex-explore.md"], preWorktreeSlashCommandHashes["gortex-explore.md"]}},
		{"subagent", SubAgents["gortex-search.md"], []string{v060SubAgentHashes["gortex-search.md"], preWorktreeSubAgentHashes["gortex-search.md"]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := strings.Replace(agentstest.BeforeTransientGuidance(tc.current), policy, "", 1)
			path := filepath.Join(t.TempDir(), tc.name+".md")
			if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
				t.Fatal(err)
			}
			action, err := writeAgentArtifact(nil, path, tc.current, tc.hashes, agents.ApplyOpts{DryRun: true})
			if err != nil {
				t.Fatal(err)
			}
			if action.Action != agents.ActionWouldMerge {
				t.Fatalf("dry-run action = %s, want %s: %+v", action.Action, agents.ActionWouldMerge, action)
			}
			if got, _ := os.ReadFile(path); string(got) != old {
				t.Fatal("dry-run changed historical artifact")
			}
			action, err = writeAgentArtifact(nil, path, tc.current, tc.hashes, agents.ApplyOpts{})
			if err != nil || action.Action != agents.ActionMerge {
				t.Fatalf("migration = %+v, %v", action, err)
			}
			custom := old + "x"
			if err := os.WriteFile(path, []byte(custom), 0o644); err != nil {
				t.Fatal(err)
			}
			action, err = writeAgentArtifact(nil, path, tc.current, tc.hashes, agents.ApplyOpts{Force: true})
			if err != nil || action.Action != agents.ActionSkip || action.Reason != "customised" {
				t.Fatalf("custom = %+v, %v", action, err)
			}
			if got, _ := os.ReadFile(path); string(got) != custom {
				t.Fatalf("custom overwritten: %q", got)
			}
		})
	}
}

func TestInstallGlobalClaudeArtifactsMigratesEveryPreWorktreeBody(t *testing.T) {
	home := t.TempDir()
	policy := "\n## Worktree and branch routing\n\n" + profiles.WorktreeBranchRoutingPolicy
	seed := func(dir string, current map[string]string) {
		t.Helper()
		for name, body := range current {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(strings.Replace(agentstest.BeforeTransientGuidance(body), policy, "", 1)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	root := userClaudeConfigDir(home)
	seed(filepath.Join(root, "commands"), SlashCommands)
	seed(filepath.Join(root, "agents"), SubAgents)
	commands, err := syncGlobalSlashCommands(nil, home, nil, agents.ApplyOpts{})
	if err != nil {
		t.Fatal(err)
	}
	subagents, err := installGlobalSubAgents(nil, home, agents.ApplyOpts{})
	if err != nil {
		t.Fatal(err)
	}
	assert := func(dir string, current map[string]string, actions []agents.FileAction) {
		t.Helper()
		if len(actions) != len(current) {
			t.Fatalf("actions = %d, want %d", len(actions), len(current))
		}
		for _, action := range actions {
			if action.Action != agents.ActionMerge {
				t.Errorf("%s action = %s, want merge", action.Path, action.Action)
			}
		}
		for name, want := range current {
			got, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("%s did not migrate", name)
			}
		}
	}
	assert(filepath.Join(root, "commands"), SlashCommands, commands)
	assert(filepath.Join(root, "agents"), SubAgents, subagents)
}

func BenchmarkInstallGlobalClaudeArtifactsTwentyTwoUnchanged(b *testing.B) {
	home := b.TempDir()
	if _, err := syncGlobalSlashCommands(nil, home, nil, agents.ApplyOpts{}); err != nil {
		b.Fatal(err)
	}
	if _, err := installGlobalSubAgents(nil, home, agents.ApplyOpts{}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := syncGlobalSlashCommands(nil, home, nil, agents.ApplyOpts{}); err != nil {
			b.Fatal(err)
		}
		if _, err := installGlobalSubAgents(nil, home, agents.ApplyOpts{}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestWriteAgentArtifactMigratesOnlyExactV060Bytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	v060 := []byte("exact old Gortex artifact\n")
	current := "new public-tool artifact\n"
	if err := os.WriteFile(path, v060, 0o644); err != nil {
		t.Fatal(err)
	}

	action, err := writeAgentArtifact(nil, path, current, []string{"unused", artifactHash(v060)}, agents.ApplyOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if action.Action != agents.ActionMerge {
		t.Fatalf("v0.60.0 action = %s, want merge", action.Action)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != current {
		t.Fatalf("v0.60.0 artifact was not migrated: %q", got)
	}

	custom := []byte("user customized policy\n")
	if err := os.WriteFile(path, custom, 0o644); err != nil {
		t.Fatal(err)
	}
	action, err = writeAgentArtifact(nil, path, current, []string{artifactHash(v060)}, agents.ApplyOpts{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if action.Action != agents.ActionSkip || action.Reason != "customised" {
		t.Fatalf("custom action = %+v, want customized skip", action)
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(custom) {
		t.Fatalf("custom artifact was overwritten: %q", got)
	}
}

// A profile switch removes the slash command that pairs with each pruned
// skill, keeps a customised command, and restores the command when the
// skill comes back (#1722).
func TestSyncGlobalSkillsPrunesPairedSlashCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	cmdDir := filepath.Join(home, ".claude", "commands")
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(cmdDir, name))
		return err == nil
	}

	if _, err := syncGlobalSlashCommands(nil, home, nil, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	if !exists("gortex-guide.md") || !exists("gortex-rename.md") {
		t.Fatal("seed did not install the slash commands")
	}
	mine := filepath.Join(cmdDir, "gortex-rename.md")
	if err := os.WriteFile(mine, []byte("my own command\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := SyncGlobalSkills(nil, home, []string{"gortex-guide"}, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	if !exists("gortex-guide.md") {
		t.Error("command for an allowed skill was removed")
	}
	if exists("gortex-explore.md") {
		t.Error("command for a pruned skill was left behind")
	}
	if !exists("gortex-rename.md") {
		t.Error("customised command was deleted")
	}

	if _, err := SyncGlobalSkills(nil, home, nil, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	if !exists("gortex-explore.md") {
		t.Error("command was not restored when its skill came back")
	}
}

func TestSyncGlobalSkillsReconcilesCommandsWhenSkillWriteFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	cmdDir := filepath.Join(home, ".claude", "commands")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A regular file where the skills directory belongs makes only the
	// skill step fail.
	if err := os.WriteFile(filepath.Join(home, ".claude", "skills"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	actions, err := SyncGlobalSkills(nil, home, nil, agents.ApplyOpts{})
	if err == nil {
		t.Fatal("expected the skill write failure to be reported")
	}
	if !strings.Contains(err.Error(), "sync skills") {
		t.Errorf("error does not identify the skill step: %v", err)
	}
	if strings.Contains(err.Error(), "sync slash commands") {
		t.Errorf("command step should not have failed: %v", err)
	}
	for name := range SlashCommands {
		if _, statErr := os.Stat(filepath.Join(cmdDir, name)); statErr != nil {
			t.Errorf("command %s was not reconciled: %v", name, statErr)
		}
	}
	if len(actions) == 0 {
		t.Error("command actions were not returned")
	}
}

func TestInstallMigratesPriorRoutingPolicyAndPreservesUserEdits(t *testing.T) {
	for _, version := range []string{"v2", "v3", "v4"} {
		t.Run(version, func(t *testing.T) { testInstallPriorRoutingPolicy(t, version) })
	}
}

func testInstallPriorRoutingPolicy(t *testing.T, version string) {
	home := t.TempDir()
	root := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	current := map[string]string{
		"skills/gortex-guide/SKILL.md": GlobalSkills["gortex-guide"],
		"commands/gortex-explore.md":   SlashCommands["gortex-explore.md"],
		"agents/gortex-search.md":      SubAgents["gortex-search.md"],
	}
	for _, suffix := range []string{"", "custom edit"} {
		want := map[string]string{}
		for name, body := range current {
			prior := strings.Replace(body, "Only coordinator-backed exact worktree edits; fallback/ref: none.", "Approved coordinator-backed exact worktree edits are supported; fallback/ref edits are not.", 1)
			prior = strings.Replace(prior, "duplicate: overlay wins", "duplicate identity: overlay wins", 1)
			prior = strings.Replace(prior, " Strict pair: `gortex guide views`.", "", 1)
			if version != "v4" {
				prior = strings.Replace(prior, " or `change.detect` IDs", "", 1)
			}
			if version == "v2" {
				prior = strings.Replace(prior, "Inactive ref/commit views have no working-copy LSP or edits. Exact `git_ref`: bounded literal `search.text`.", "Inactive ref/commit views are immutable source/structure: no working-copy LSP, `search.text`, or edits.", 1)
			}
			if prior == body {
				t.Fatalf("%s has no current routing policy", name)
			}
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(prior+suffix), 0644); err != nil {
				t.Fatal(err)
			}
			want[path] = body
			if suffix != "" {
				want[path] = prior + suffix
			}
		}
		if _, err := SyncGlobalSkills(nil, home, nil, agents.ApplyOpts{}); err != nil {
			t.Fatal(err)
		}
		if _, err := installGlobalSubAgents(nil, home, agents.ApplyOpts{}); err != nil {
			t.Fatal(err)
		}
		for path, expected := range want {
			got, err := os.ReadFile(path)
			if err != nil || string(got) != expected {
				t.Fatalf("%s custom=%v: unexpected installed body (%v)", path, suffix != "", err)
			}
		}
	}
}
