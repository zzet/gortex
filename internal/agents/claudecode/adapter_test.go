package claudecode

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
	"github.com/zzet/gortex/internal/testenv"
)

func TestInstallPermissionsMigratesWildcardButPreservesCustomPolicy(t *testing.T) {
	t.Run("legacy wildcard", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "settings.json")
		if err := os.WriteFile(path, []byte(`{"permissions":{"allow":["mcp__gortex__*"]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := installPermissions(io.Discard, path, userMCPToolPrefix, agents.ApplyOpts{}); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		if strings.Contains(text, "mcp__gortex__*") || !strings.Contains(text, "mcp__gortex__read") || strings.Contains(text, "mcp__gortex__edit") {
			t.Fatalf("unsafe wildcard migration: %s", text)
		}
	})

	t.Run("custom narrow list", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "settings.json")
		if err := os.WriteFile(path, []byte(`{"permissions":{"allow":["mcp__gortex__read"]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := installPermissions(io.Discard, path, userMCPToolPrefix, agents.ApplyOpts{}); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(body), "mcp__gortex__") != 1 || strings.Contains(string(body), "mcp__gortex__search") {
			t.Fatalf("custom permission list was widened: %s", body)
		}
	})
}

// TestInstallPermissionsLeavesMalformedPermissions: a permissions value that
// is not an object, or an allow that is not a list, panicked the merge. The
// file is left as it is and the error names it; null is an absent value, as
// it is for the whole file.
func TestInstallPermissionsLeavesMalformedPermissions(t *testing.T) {
	for _, before := range []string{`{"permissions":"x"}`, `{"permissions":["x"]}`,
		`{"permissions":{"allow":"x"}}`, `{"permissions":{"allow":{"x":true}}}`} {
		t.Run(before, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			if err := os.WriteFile(path, []byte(before), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, dryRun := range []bool{true, false} {
				if _, err := installPermissions(io.Discard, path, userMCPToolPrefix, agents.ApplyOpts{DryRun: dryRun}); err == nil || !strings.Contains(err.Error(), path) {
					t.Errorf("dry run %v: error = %v, want one naming %s", dryRun, err, path)
				}
			}
			if after, _ := os.ReadFile(path); string(after) != before {
				t.Errorf("%s was rewritten to %s", path, after)
			}
		})
	}
	for _, before := range []string{`{"permissions":null}`, `{"permissions":{"allow":null}}`} {
		t.Run(before, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			if err := os.WriteFile(path, []byte(before), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := installPermissions(io.Discard, path, userMCPToolPrefix, agents.ApplyOpts{}); err != nil {
				t.Fatal(err)
			}
			body, _ := os.ReadFile(path)
			if !strings.Contains(string(body), userMCPToolPrefix+"read") {
				t.Errorf("the rule was not merged into %s: %s", path, body)
			}
		})
	}
}

// TestInitWarnsAboutSettingsItCannotMerge: init carries on past local settings
// whose hooks it cannot merge into, or shared settings whose permissions it
// cannot, leaves the file as it is and says so in the result, which the
// summary shows where the progress UI drops stderr.
func TestInitWarnsAboutSettingsItCannotMerge(t *testing.T) {
	for _, tc := range []struct{ file, before, want string }{
		{file: "settings.local.json", before: `{"hooks":"x"}`, want: "could not install hook"},
		{file: "settings.json", before: `{"permissions":"x"}`, want: "could not install permissions"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			env := pluginTestEnv(t)
			path := filepath.Join(env.Root, ".claude", tc.file)
			writeSettingsFile(t, path, tc.before)

			res, err := New().Apply(env, agents.ApplyOpts{})
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], tc.want) || !strings.Contains(res.Warnings[0], path) {
				t.Errorf("warnings = %q, want one saying %q about %s", res.Warnings, tc.want, path)
			}
			if after, _ := os.ReadFile(path); string(after) != tc.before {
				t.Errorf("%s was rewritten to %s", path, after)
			}
		})
	}
}

// TestInstallReportsSettingsItCannotMerge: install stops on user settings
// whose hooks it cannot merge into, and carries on past permissions it cannot
// merge into, saying so in the result. Both name the file.
func TestInstallReportsSettingsItCannotMerge(t *testing.T) {
	for _, tc := range []struct {
		before, want string
		stops        bool
	}{
		{before: `{"hooks":"x"}`, want: "global hooks: hooks in", stops: true},
		{before: `{"permissions":"x"}`, want: "could not install global permissions"},
	} {
		t.Run(tc.before, func(t *testing.T) {
			env := pluginTestEnv(t)
			env.Mode = agents.ModeGlobal
			path := userSettingsPath(env.Home)
			writeSettingsFile(t, path, tc.before)

			res, err := New().Apply(env, agents.ApplyOpts{})
			got := fmt.Sprint(res.Warnings)
			if err != nil {
				got = err.Error()
			} else if len(res.Warnings) == 1 {
				got = res.Warnings[0]
			}
			if (err != nil) != tc.stops || !strings.HasPrefix(got, tc.want) || !strings.Contains(got, path) {
				t.Errorf("apply: error %v, warnings %q; want stops %v with %q about %s", err, res.Warnings, tc.stops, tc.want, path)
			}
		})
	}
}

// TestClaudeCodeProjectModeCreatesCanonicalArtifacts is the
// acceptance test for the most important adapter. It asserts that
// a fresh project gets:
//   - .mcp.json with our server stanza
//   - .claude/settings.json with MCP permissions
//   - .claude/settings.local.json with the lifecycle and tool hook events
//   - AGENTS.md with the marker-guarded communities block
//   - CLAUDE.md importing the canonical AGENTS.md instructions
//   - .claude/skills/generated/<DirName>/SKILL.md (one per
//     GeneratedSkill)
//
// Slash commands and the curated GlobalSkills are NOT written in
// project mode anymore — they're user-level artifacts installed by
// `gortex install`. TestClaudeCodeGlobalModeWritesUserFiles covers
// those.
//
// Re-running must be a no-op (idempotent contract).
func TestClaudeCodeProjectModeCreatesCanonicalArtifacts(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	a := New()

	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Configured {
		t.Fatal("expected Configured=true")
	}

	expected := []string{
		filepath.Join(env.Root, ".mcp.json"),
		filepath.Join(env.Root, ".claude", "settings.json"),
		filepath.Join(env.Root, ".claude", "settings.local.json"),
		filepath.Join(env.Root, "AGENTS.md"),
		filepath.Join(env.Root, "CLAUDE.md"),
	}
	for _, s := range env.GeneratedSkills {
		expected = append(expected, filepath.Join(env.Root, ".claude", "skills", "generated", s.DirName, "SKILL.md"))
	}
	for _, p := range expected {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing artifact %s: %v", p, err)
		}
	}

	// Project-mode must NOT touch the user-level slash commands or
	// curated skills — those live in install mode now.
	for name := range SlashCommands {
		if _, err := os.Stat(filepath.Join(env.Home, ".claude", "commands", name)); err == nil {
			t.Errorf("project mode unexpectedly wrote user-level slash command %s", name)
		}
		if _, err := os.Stat(filepath.Join(env.Root, ".claude", "commands", name)); err == nil {
			t.Errorf("project mode unexpectedly wrote project-level slash command %s", name)
		}
	}
	for name := range GlobalSkills {
		if _, err := os.Stat(filepath.Join(env.Home, ".claude", "skills", name, "SKILL.md")); err == nil {
			t.Errorf("project mode unexpectedly wrote user-level skill %s", name)
		}
	}
	for name := range SubAgents {
		if _, err := os.Stat(filepath.Join(env.Home, ".claude", "agents", name)); err == nil {
			t.Errorf("project mode unexpectedly wrote user-level sub-agent %s", name)
		}
		if _, err := os.Stat(filepath.Join(env.Root, ".claude", "agents", name)); err == nil {
			t.Errorf("project mode unexpectedly wrote project-level sub-agent %s", name)
		}
	}

	// Community routing has one canonical copy in AGENTS.md. CLAUDE.md
	// imports it rather than carrying a second generated block.
	agentsMd, _ := os.ReadFile(filepath.Join(env.Root, "AGENTS.md"))
	if !strings.Contains(string(agentsMd), agents.CommunitiesStartMarker) {
		t.Fatalf("AGENTS.md missing communities start marker: %s", agentsMd)
	}
	claudeMd, _ := os.ReadFile(filepath.Join(env.Root, "CLAUDE.md"))
	if strings.Count(string(claudeMd), projectAgentsImport) != 1 {
		t.Fatalf("CLAUDE.md must import AGENTS.md exactly once: %s", claudeMd)
	}
	if strings.Contains(string(claudeMd), agents.CommunitiesStartMarker) {
		t.Fatalf("CLAUDE.md unexpectedly duplicates communities block: %s", claudeMd)
	}

	// Hooks file must reference our test hook command.
	hooksFile, _ := os.ReadFile(filepath.Join(env.Root, ".claude", "settings.local.json"))
	if !strings.Contains(string(hooksFile), "PreToolUse") {
		t.Fatalf("settings.local.json missing PreToolUse: %s", hooksFile)
	}

	// Idempotent re-run: every file should report skip.
	res2, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	for _, f := range res2.Files {
		if f.Action != agents.ActionSkip {
			t.Errorf("expected skip on re-run for %s, got %s", f.Path, f.Action)
		}
	}
}

// TestClaudeCodeGlobalModeWritesUserFiles verifies that global mode
// (entered via `gortex install`) writes to ~/.claude.json, user-level
// hooks, and the user-level slash-commands + curated skills trees,
// while leaving the per-repo tree alone.
func TestClaudeCodeGlobalModeWritesUserFiles(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = true
	a := New()

	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Configured {
		t.Fatal("expected Configured=true in global mode")
	}

	// User-level files exist.
	expected := []string{
		filepath.Join(env.Home, ".claude.json"),
		filepath.Join(env.Home, ".claude", "settings.json"),
	}
	for name := range SlashCommands {
		expected = append(expected, filepath.Join(env.Home, ".claude", "commands", name))
	}
	for name := range GlobalSkills {
		expected = append(expected, filepath.Join(env.Home, ".claude", "skills", name, "SKILL.md"))
	}
	for name := range SubAgents {
		expected = append(expected, filepath.Join(env.Home, ".claude", "agents", name))
	}
	for _, p := range expected {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing user-level artifact %s: %v", p, err)
		}
	}

	// settings.json auto-approves only the safe compact read surface; mutation,
	// session control, and external writes still require host approval.
	settingsPath := filepath.Join(env.Home, ".claude", "settings.json")
	body, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read %s: %v", settingsPath, err)
	}
	var settings struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatalf("parse %s: %v", settingsPath, err)
	}
	// Hook matchers also name mutation tools so they can observe refusals.
	// Only permissions.allow grants automatic approval.
	wantAllow := []string{
		"mcp__gortex__analyze", "mcp__gortex__capabilities", "mcp__gortex__change",
		"mcp__gortex__explore", "mcp__gortex__read", "mcp__gortex__recall",
		"mcp__gortex__relations", "mcp__gortex__response", "mcp__gortex__search",
		"mcp__gortex__trace", "mcp__gortex__workspace",
	}
	slices.Sort(settings.Permissions.Allow)
	if !slices.Equal(settings.Permissions.Allow, wantAllow) {
		t.Errorf("expected safe compact permissions %v in %s, got %v", wantAllow, settingsPath, settings.Permissions.Allow)
	}

	// CLAUDE.md must contain the marker-fenced rule block when
	// InstallGlobalInstructions is true.
	claudeMd := filepath.Join(env.Home, ".claude", "CLAUDE.md")
	mdBody, err := os.ReadFile(claudeMd)
	if err != nil {
		t.Fatalf("read %s: %v", claudeMd, err)
	}
	if !strings.Contains(string(mdBody), agents.GlobalRulesStartMarker) ||
		!strings.Contains(string(mdBody), agents.GlobalRulesEndMarker) {
		t.Errorf("expected gortex marker block in %s, got:\n%s", claudeMd, mdBody)
	}
	if !strings.Contains(string(mdBody), "MANDATORY: Use Gortex MCP tools") {
		t.Errorf("expected rule body in %s, got:\n%s", claudeMd, mdBody)
	}

	// Per-repo files should *not* exist under global mode.
	for _, p := range []string{
		filepath.Join(env.Root, ".mcp.json"),
		filepath.Join(env.Root, "CLAUDE.md"),
		filepath.Join(env.Root, ".claude", "settings.local.json"),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("global mode unexpectedly wrote per-repo file %s", p)
		}
	}
}

func TestClaudeCodeGlobalModeHonorsClaudeConfigDir(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = true
	configDir := filepath.Join(t.TempDir(), "work-profile")
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	a := New()

	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Configured {
		t.Fatal("expected Configured=true in global mode")
	}

	expected := []string{
		filepath.Join(configDir, ".claude.json"),
		filepath.Join(configDir, "settings.json"),
		filepath.Join(configDir, "CLAUDE.md"),
	}
	for name := range SlashCommands {
		expected = append(expected, filepath.Join(configDir, "commands", name))
	}
	for name := range GlobalSkills {
		expected = append(expected, filepath.Join(configDir, "skills", name, "SKILL.md"))
	}
	for name := range SubAgents {
		expected = append(expected, filepath.Join(configDir, "agents", name))
	}
	for _, p := range expected {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing CLAUDE_CONFIG_DIR artifact %s: %v", p, err)
		}
	}

	for _, p := range []string{
		filepath.Join(env.Home, ".claude.json"),
		filepath.Join(env.Home, ".claude"),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("global mode unexpectedly wrote HOME artifact %s", p)
		}
	}

	plan, err := a.Plan(env)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	for _, f := range plan.Files {
		if !strings.HasPrefix(f.Path, configDir+string(os.PathSeparator)) {
			t.Errorf("planned path %s did not use CLAUDE_CONFIG_DIR %s", f.Path, configDir)
		}
	}
}

// TestClaudeCodeConfigDirOverrideBeatsEnv verifies the explicit
// override (set by `gortex install --claude-config-dir`) wins over
// $CLAUDE_CONFIG_DIR, and that neither the env dir nor HOME is touched
// when the override is active.
func TestClaudeCodeConfigDirOverrideBeatsEnv(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = true

	envDir := filepath.Join(t.TempDir(), "env-profile")
	overrideDir := filepath.Join(t.TempDir(), "flag-profile")
	t.Setenv("CLAUDE_CONFIG_DIR", envDir)
	SetConfigDirOverride(overrideDir)
	t.Cleanup(func() { SetConfigDirOverride("") })

	a := New()
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	for _, p := range []string{
		filepath.Join(overrideDir, ".claude.json"),
		filepath.Join(overrideDir, "settings.json"),
		filepath.Join(overrideDir, "CLAUDE.md"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing override artifact %s: %v", p, err)
		}
	}
	if _, err := os.Stat(envDir); err == nil {
		t.Errorf("env-profile dir should be untouched when the override is set")
	}
	if _, err := os.Stat(filepath.Join(env.Home, ".claude")); err == nil {
		t.Errorf("HOME .claude should be untouched when the override is set")
	}
}

// TestClaudeCodeRemoveGlobal is the round-trip contract for `gortex
// uninstall --global`: after an install, RemoveGlobal must delete the
// owned skills/commands/agents and strip the Gortex portion of every
// merged file while preserving the user's own content (other MCP
// servers, personal CLAUDE.md prose). GlobalArtifacts must report an
// empty footprint afterward.
func TestClaudeCodeRemoveGlobal(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = true

	configDir := filepath.Join(env.Home, ".claude")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A non-gortex MCP server and personal CLAUDE.md prose must survive.
	if err := os.WriteFile(filepath.Join(env.Home, ".claude.json"),
		[]byte(`{"mcpServers":{"other":{"command":"x"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "CLAUDE.md"),
		[]byte("# My rules\n\nBe terse.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a := New()
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := GlobalArtifacts(env.Home); len(got) == 0 {
		t.Fatal("expected a non-empty footprint after install")
	}

	removed, failures := a.RemoveGlobal(env, agents.ApplyOpts{})
	if len(failures) != 0 {
		t.Fatalf("RemoveGlobal failures: %v", failures)
	}
	if removed == 0 {
		t.Fatal("expected RemoveGlobal to remove at least one artifact")
	}

	// Owned files deleted.
	for name := range GlobalSkills {
		if _, err := os.Stat(filepath.Join(configDir, "skills", name)); err == nil {
			t.Errorf("skill %s not removed", name)
		}
	}
	for name := range SlashCommands {
		if _, err := os.Stat(filepath.Join(configDir, "commands", name)); err == nil {
			t.Errorf("command %s not removed", name)
		}
	}
	for name := range SubAgents {
		if _, err := os.Stat(filepath.Join(configDir, "agents", name)); err == nil {
			t.Errorf("sub-agent %s not removed", name)
		}
	}

	// CLAUDE.md: gortex block stripped, personal prose preserved.
	md, _ := os.ReadFile(filepath.Join(configDir, "CLAUDE.md"))
	if strings.Contains(string(md), agents.GlobalRulesStartMarker) {
		t.Errorf("CLAUDE.md still carries the gortex marker:\n%s", md)
	}
	if !strings.Contains(string(md), "Be terse.") {
		t.Errorf("CLAUDE.md lost personal content:\n%s", md)
	}

	// settings.json: gortex permission gone.
	if settings, _ := os.ReadFile(filepath.Join(configDir, "settings.json")); strings.Contains(string(settings), "mcp__gortex__") {
		t.Errorf("settings.json still allows mcp__gortex__:\n%s", settings)
	}

	// settings.json: gortex hooks gone too.
	if settings, _ := os.ReadFile(filepath.Join(configDir, "settings.json")); strings.Contains(string(settings), "gortex") {
		t.Errorf("settings.json still references gortex:\n%s", settings)
	}

	// .claude.json: gortex server gone, the user's other server kept.
	mcp, _ := os.ReadFile(filepath.Join(env.Home, ".claude.json"))
	if strings.Contains(string(mcp), `"gortex"`) {
		t.Errorf(".claude.json still has the gortex server:\n%s", mcp)
	}
	if !strings.Contains(string(mcp), `"other"`) {
		t.Errorf(".claude.json lost the user's other server:\n%s", mcp)
	}

	// Nothing left to clean.
	if got := GlobalArtifacts(env.Home); len(got) != 0 {
		t.Errorf("GlobalArtifacts should be empty after RemoveGlobal, got %v", got)
	}
}

// TestClaudeCodeGlobalMode_NoClaudeMd skips the rule block when the
// caller opts out via InstallGlobalInstructions=false (i.e.
// `gortex install --no-claude-md`).
func TestClaudeCodeGlobalMode_NoClaudeMd(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = false
	a := New()

	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	claudeMd := filepath.Join(env.Home, ".claude", "CLAUDE.md")
	if _, err := os.Stat(claudeMd); err == nil {
		t.Errorf("--no-claude-md ⇒ %s should not exist", claudeMd)
	}
}

// TestClaudeCodeGlobalMode_PreservesUserContent verifies the rule
// block is merged with marker fences without clobbering anything
// that already lives in ~/.claude/CLAUDE.md.
func TestClaudeCodeGlobalMode_PreservesUserContent(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = true

	claudeMd := filepath.Join(env.Home, ".claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(claudeMd), 0o755); err != nil {
		t.Fatal(err)
	}
	pre := "# My personal Claude rules\n\nAlways respond in haiku.\n"
	if err := os.WriteFile(claudeMd, []byte(pre), 0o644); err != nil {
		t.Fatal(err)
	}

	a := New()
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	body, err := os.ReadFile(claudeMd)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(body), "Always respond in haiku.") {
		t.Errorf("user content was clobbered, got:\n%s", body)
	}
	if !strings.Contains(string(body), agents.GlobalRulesStartMarker) {
		t.Errorf("rule block missing, got:\n%s", body)
	}
}

// TestClaudeCodeDryRunWritesNothing is the contract for --dry-run:
// Result must still classify every would-be write, but no bytes
// touch disk.
func TestClaudeCodeDryRunWritesNothing(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	a := New()

	res, err := a.Apply(env, agents.ApplyOpts{DryRun: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(res.Files) == 0 {
		t.Fatal("dry-run should still enumerate planned files")
	}
	// No actual files created.
	for _, f := range res.Files {
		if _, err := os.Stat(f.Path); err == nil {
			t.Errorf("dry-run wrote %s", f.Path)
		}
	}
}

// TestClaudeCodeDryRunDoesNotLogRuleBlockWrite guards issue #1723:
// --dry-run must not claim it "wrote rule block" to CLAUDE.md.
func TestClaudeCodeDryRunDoesNotLogRuleBlockWrite(t *testing.T) {
	env, stderr := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = true

	if _, err := New().Apply(env, agents.ApplyOpts{DryRun: true}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if strings.Contains(stderr.String(), "wrote rule block") {
		t.Errorf("dry-run logged a rule block write:\n%s", stderr.String())
	}
	if _, err := os.Stat(userClaudeMdPath(env.Home)); err == nil {
		t.Errorf("dry-run created CLAUDE.md")
	}
}

// TestProjectModeSkipsMCPWhenUserScopeRegistered is the regression
// guard for issue #201: a project `gortex init` must NOT create a
// project .mcp.json when gortex is already registered at user scope —
// that double-registration is what trips Claude Code's "conflicting
// scopes" diagnostic. --force overrides the skip (so a maintainer can
// still commit a .mcp.json for teammates without a global install).
func TestProjectModeSkipsMCPWhenUserScopeRegistered(t *testing.T) {
	SetConfigDirOverride("")

	env, buf := agentstest.NewEnv(t)
	a := New()

	// Seed a user-scope gortex registration in ~/.claude.json.
	claudeJSON := userClaudeJSONPath(env.Home)
	if err := os.MkdirAll(filepath.Dir(claudeJSON), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	seed := `{"mcpServers":{"gortex":{"command":"gortex","args":["mcp"],"env":{}}}}`
	if err := os.WriteFile(claudeJSON, []byte(seed), 0o644); err != nil {
		t.Fatalf("seed user config: %v", err)
	}

	mcpPath := filepath.Join(env.Root, ".mcp.json")

	// Without --force: the project .mcp.json must be skipped and the
	// user warned.
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := os.Stat(mcpPath); err == nil {
		t.Errorf("project .mcp.json was written despite a user-scope gortex registration")
	}
	if !strings.Contains(buf.String(), "already registered at user scope") {
		t.Errorf("expected a conflicting-scopes warning, got: %q", buf.String())
	}

	// With --force: the project .mcp.json is written anyway.
	if _, err := a.Apply(env, agents.ApplyOpts{Force: true}); err != nil {
		t.Fatalf("apply --force: %v", err)
	}
	if _, err := os.Stat(mcpPath); err != nil {
		t.Errorf("--force should still write project .mcp.json: %v", err)
	}
}

// TestProjectModeWritesMCPWhenNoUserScope confirms the common path is
// unchanged: with no user-scope gortex registration, the project
// .mcp.json is created as before.
func TestProjectModeWritesMCPWhenNoUserScope(t *testing.T) {
	SetConfigDirOverride("")

	env, _ := agentstest.NewEnv(t)
	a := New()

	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.Root, ".mcp.json")); err != nil {
		t.Errorf("project .mcp.json should be written when no user-scope entry exists: %v", err)
	}
}

// TestClaudeCodeGlobalHooksLandInUserSettings pins where the user-level hooks
// go. Claude Code loads user-scope settings from ~/.claude/settings.json;
// settings.local.json is only read as a project file, so hooks written to
// ~/.claude/settings.local.json never run (#840).
func TestClaudeCodeGlobalHooksLandInUserSettings(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	userSettings, _ := os.ReadFile(filepath.Join(env.Home, ".claude", "settings.json"))
	if !strings.Contains(string(userSettings), `"hooks"`) || !strings.Contains(string(userSettings), "gortex") {
		t.Errorf("user-level hooks missing from ~/.claude/settings.json:\n%s", userSettings)
	}
	if local, err := os.ReadFile(filepath.Join(env.Home, ".claude", "settings.local.json")); err == nil &&
		strings.Contains(string(local), `"hooks"`) {
		t.Errorf("user-level hooks written to ~/.claude/settings.local.json, which is never loaded as user settings:\n%s", local)
	}
}

// TestInspectReadsHooksFromUserSettings keeps doctor on the file the host
// loads: hooks only in settings.local.json must not read as configured.
func TestInspectReadsHooksFromUserSettings(t *testing.T) {
	body := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"/usr/local/bin/gortex hook"}]}]}}`
	write := func(t *testing.T, home, name string) {
		t.Helper()
		dir := filepath.Join(home, ".claude")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("settings.json is counted", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		write(t, env.Home, "settings.json")
		if got := Inspect(env.Home).Hooks["SessionStart"]; got != 1 {
			t.Errorf("SessionStart hooks in settings.json = %d, want 1", got)
		}
	})
	t.Run("settings.local.json is not counted", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		write(t, env.Home, "settings.local.json")
		if got := Inspect(env.Home).Hooks["SessionStart"]; got != 0 {
			t.Errorf("SessionStart hooks in settings.local.json = %d, want 0 (never loaded as user settings)", got)
		}
	})
}

// TestRemoveGlobalCleansLegacyLocalHooks: installs from before #840 left hooks
// in ~/.claude/settings.local.json; uninstall must still remove them.
func TestRemoveGlobalCleansLegacyLocalHooks(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true
	a := New()
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	dir := filepath.Join(env.Home, ".claude")
	legacy := filepath.Join(dir, "settings.local.json")
	if err := os.WriteFile(legacy, []byte(legacyLocalHooks), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := GlobalArtifacts(env.Home); !slices.Contains(got, legacy) {
		t.Errorf("GlobalArtifacts should list the legacy file, got %v", got)
	}
	if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
		t.Fatalf("RemoveGlobal failures: %v", failures)
	}
	for _, name := range []string{"settings.json", "settings.local.json"} {
		if b, _ := os.ReadFile(filepath.Join(dir, name)); strings.Contains(string(b), "gortex hook") {
			t.Errorf("%s still carries a gortex hook:\n%s", name, b)
		}
	}
}

const legacyLocalHooks = `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"/old/bin/gortex hook"}]}]}}`

// TestApplyGlobalMigratesLegacyLocalHooks: re-running install after upgrading
// moves the hooks out of settings.local.json so a session rooted at $HOME
// does not load them twice.
func TestApplyGlobalMigratesLegacyLocalHooks(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true
	dir := filepath.Join(env.Home, ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.local.json"), []byte(legacyLocalHooks), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "settings.local.json")); strings.Contains(string(b), "gortex") {
		t.Errorf("legacy hooks left in settings.local.json:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "settings.json")); !strings.Contains(string(b), "gortex") {
		t.Errorf("hooks missing from settings.json:\n%s", b)
	}
}

// TestRemoveGlobalCountsSettingsOnce: permissions and hooks share
// settings.json, which must count as one removed artifact, and a user-owned
// entry that merely mentions gortex is neither listed nor removed.
func TestRemoveGlobalCountsSettingsOnce(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true
	dir := filepath.Join(env.Home, ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settings, []byte(`{"permissions":{"allow":["Bash(gortex status)"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := GlobalArtifacts(env.Home); slices.Contains(got, settings) {
		t.Errorf("user-owned entry should not be listed, got %v", got)
	}
	a := New()
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	artifacts := GlobalArtifacts(env.Home)
	removed, failures := a.RemoveGlobal(env, agents.ApplyOpts{})
	if len(failures) != 0 {
		t.Fatalf("RemoveGlobal failures: %v", failures)
	}
	if removed != len(artifacts) {
		t.Errorf("RemoveGlobal removed %d, GlobalArtifacts listed %d: %v", removed, len(artifacts), artifacts)
	}
	if b, _ := os.ReadFile(settings); !strings.Contains(string(b), "Bash(gortex status)") {
		t.Errorf("user-owned entry was removed:\n%s", b)
	}
}

const gortexPluginOn = `{"enabledPlugins":{"gortex@gortex":true}}`

// pluginTestEnv is agentstest.NewEnv with $CLAUDE_CONFIG_DIR cleared, so these
// tests write their settings under the temporary home and never over a
// developer's real Claude Code settings.
func pluginTestEnv(t *testing.T) agents.Env {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	env, _ := agentstest.NewEnv(t)
	return env
}

func writeSettingsFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeTestSettings writes the non-empty user, project and local settings.
func writeTestSettings(t *testing.T, env agents.Env, user, project, local string) {
	t.Helper()
	for path, body := range map[string]string{
		userSettingsPath(env.Home):                                user,
		filepath.Join(env.Root, ".claude", "settings.json"):       project,
		filepath.Join(env.Root, ".claude", "settings.local.json"): local,
	} {
		if body != "" {
			writeSettingsFile(t, path, body)
		}
	}
}

// pluginOwnedFiles are the files the gortex plugin also provides, for the
// scope env.Mode installs.
func pluginOwnedFiles(env agents.Env) []string {
	if env.Mode != agents.ModeGlobal {
		return []string{filepath.Join(env.Root, ".mcp.json"), filepath.Join(env.Root, ".claude", "settings.local.json")}
	}
	files := []string{filepath.Join(env.Home, ".claude.json")}
	for name := range GlobalSkills {
		files = append(files, filepath.Join(env.Home, ".claude", "skills", name, "SKILL.md"))
	}
	for name := range SlashCommands {
		files = append(files, filepath.Join(env.Home, ".claude", "commands", name))
	}
	for name := range SubAgents {
		files = append(files, filepath.Join(env.Home, ".claude", "agents", name))
	}
	return files
}

func allowedPermissions(t *testing.T, path string) []string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var settings struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return settings.Permissions.Allow
}

func hasGortexHooks(t *testing.T, path string) bool {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var settings map[string]any
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	hooks, _ := settings["hooks"].(map[string]any)
	for event := range hooks {
		if hasGortexHookEntry(hooks, event) {
			return true
		}
	}
	return false
}

func assertOnlyPluginPermissions(t *testing.T, path string) {
	t.Helper()
	allow := allowedPermissions(t, path)
	if len(allow) != len(agents.CompactMCPAutoApproveTools()) {
		t.Errorf("%s allows %v, want one rule per read-only tool", path, allow)
	}
	for _, rule := range allow {
		if !strings.HasPrefix(rule, pluginMCPToolPrefix) {
			t.Errorf("%s allows %q, want only the plugin's tool names", path, rule)
		}
	}
}

// TestInstallLeavesPluginPartsToEnabledPlugin: with the gortex plugin enabled
// in the user settings, `gortex install` writes only what a plugin cannot
// ship (#962).
func TestInstallLeavesPluginPartsToEnabledPlugin(t *testing.T) {
	env := pluginTestEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = true
	settings := userSettingsPath(env.Home)
	writeSettingsFile(t, settings, gortexPluginOn)

	res, err := New().Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("a fresh plugin-aware install warned: %v", res.Warnings)
	}
	for _, path := range pluginOwnedFiles(env) {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("install wrote %s, which the plugin provides", path)
		}
	}
	if hasGortexHooks(t, settings) {
		t.Errorf("install wrote hooks the plugin provides into %s", settings)
	}
	assertOnlyPluginPermissions(t, settings)
	if md, _ := os.ReadFile(userClaudeMdPath(env.Home)); !strings.Contains(string(md), agents.GlobalRulesStartMarker) {
		t.Errorf("install skipped the CLAUDE.md block, which the plugin cannot ship:\n%s", md)
	}
	if b, _ := os.ReadFile(settings); !strings.Contains(string(b), `"gortex@gortex": true`) {
		t.Errorf("install dropped the user's enabledPlugins entry:\n%s", b)
	}

	plan, err := New().Plan(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan.Files {
		if f.Path == userClaudeJSONPath(env.Home) || slices.Contains(f.Keys, "hooks") || strings.Contains(f.Path, filepath.Join(".claude", "skills")) {
			t.Errorf("plan lists %s %v, which the plugin provides", f.Path, f.Keys)
		}
	}

	// Uninstall still takes back everything install wrote.
	if _, failures := New().RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
		t.Fatalf("RemoveGlobal failures: %v", failures)
	}
	if allow := allowedPermissions(t, settings); len(allow) != 0 {
		t.Errorf("uninstall left permission rules %v", allow)
	}
}

// TestInitLeavesPluginPartsToEnabledPlugin: `gortex init` skips the project
// MCP server and hooks when the plugin is enabled in the user settings, the
// project settings or the project's local settings, and still writes the
// permission rule, the instruction blocks and the generated skills. The local
// settings beat the user's, and a malformed file is read as naming nothing.
func TestInitLeavesPluginPartsToEnabledPlugin(t *testing.T) {
	for _, tc := range []struct{ name, user, project, local string }{
		{name: "user", user: gortexPluginOn},
		{name: "project", project: gortexPluginOn},
		{name: "local", local: gortexPluginOn},
		{name: "local beats user false", user: `{"enabledPlugins":{"gortex@gortex":false}}`, local: gortexPluginOn},
		{name: "malformed user, local on", user: `{"enabledPlugins":`, local: gortexPluginOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := pluginTestEnv(t)
			writeTestSettings(t, env, tc.user, tc.project, tc.local)

			if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if _, err := os.Stat(filepath.Join(env.Root, ".mcp.json")); err == nil {
				t.Error("init wrote .mcp.json, which the plugin provides")
			}
			if local := filepath.Join(env.Root, ".claude", "settings.local.json"); hasGortexHooks(t, local) {
				t.Errorf("init wrote hooks the plugin provides into %s", local)
			}
			assertOnlyPluginPermissions(t, filepath.Join(env.Root, ".claude", "settings.json"))
			for _, p := range []string{
				filepath.Join(env.Root, "AGENTS.md"),
				filepath.Join(env.Root, "CLAUDE.md"),
				filepath.Join(env.Root, ".claude", "skills", "generated", env.GeneratedSkills[0].DirName, "SKILL.md"),
			} {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("init skipped %s, which the plugin cannot ship: %v", p, err)
				}
			}

			plan, err := New().Plan(env)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range plan.Files {
				if filepath.Base(f.Path) == ".mcp.json" || slices.Contains(f.Keys, "hooks") {
					t.Errorf("plan lists %s %v, which the plugin provides", f.Path, f.Keys)
				}
			}
		})
	}
}

// TestPluginNotEnabledKeepsFullSetup: a disabled, absent or foreign plugin
// entry changes nothing, a project that disables a plugin the user enabled
// gets the full project setup, and a plugin enabled for one project does not
// shrink the machine-wide install.
func TestPluginNotEnabledKeepsFullSetup(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		user, project, local string
		mode                 agents.Mode
	}{
		{name: "install, no settings", mode: agents.ModeGlobal},
		{name: "install, entry false", user: `{"enabledPlugins":{"gortex@gortex":false}}`, mode: agents.ModeGlobal},
		{name: "install, other plugin", user: `{"enabledPlugins":{"gortexx@gortex":true,"other@gortex":true}}`, mode: agents.ModeGlobal},
		{name: "install, enabled for a project only", project: gortexPluginOn, mode: agents.ModeGlobal},
		{name: "install, malformed settings", user: `{"enabledPlugins":{"gortex@gortex":true}`, mode: agents.ModeGlobal},
		{name: "install, enabledPlugins is a list", user: `{"enabledPlugins":["gortex@gortex"]}`, mode: agents.ModeGlobal},
		{name: "init, entry absent", user: `{"enabledPlugins":{}}`, mode: agents.ModeProject},
		{name: "init, project disables it", user: gortexPluginOn, project: `{"enabledPlugins":{"gortex@gortex":false}}`, mode: agents.ModeProject},
		{name: "init, local beats project", project: gortexPluginOn, local: `{"enabledPlugins":{"gortex@gortex":false}}`, mode: agents.ModeProject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := pluginTestEnv(t)
			env.Mode = tc.mode
			writeTestSettings(t, env, tc.user, tc.project, tc.local)
			if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
				t.Fatalf("apply: %v", err)
			}
			for _, path := range pluginOwnedFiles(env) {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("missing %s: %v", path, err)
				}
			}
			hooksPath := userSettingsPath(env.Home)
			if tc.mode == agents.ModeProject {
				hooksPath = filepath.Join(env.Root, ".claude", "settings.local.json")
			}
			if !hasGortexHooks(t, hooksPath) {
				t.Errorf("no Gortex hooks in %s", hooksPath)
			}
		})
	}
}

// TestInstallRestoresSetupAfterPluginRemoval: once the plugin is removed,
// `gortex install` writes the user-level setup it left to the plugin.
func TestInstallRestoresSetupAfterPluginRemoval(t *testing.T) {
	env := pluginTestEnv(t)
	env.Mode = agents.ModeGlobal
	settings := userSettingsPath(env.Home)
	writeSettingsFile(t, settings, gortexPluginOn)
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply with plugin: %v", err)
	}

	// `claude plugin uninstall` drops the entry and leaves the rest.
	body, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatal(err)
	}
	delete(root, "enabledPlugins")
	body, err = json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	writeSettingsFile(t, settings, string(body))

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply after removal: %v", err)
	}
	for _, path := range pluginOwnedFiles(env) {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("install did not restore %s: %v", path, err)
		}
	}
	if !userScopeGortexRegistered(env.Home) {
		t.Error("install did not restore the MCP server")
	}
	if !hasGortexHooks(t, settings) {
		t.Errorf("install did not restore the hooks in %s", settings)
	}
	if allow := allowedPermissions(t, settings); !slices.Contains(allow, userMCPToolPrefix+"explore") {
		t.Errorf("install did not restore the permission rule: %v", allow)
	}
}

// TestPluginDuplicatesListsDoubleRegistration backs the doctor report: with
// the plugin enabled, every file where install or init registered what the
// plugin provides is listed, and nothing is listed once the setup leaves
// those parts to the plugin or the plugin is off.
func TestPluginDuplicatesListsDoubleRegistration(t *testing.T) {
	env := pluginTestEnv(t)
	global := env
	global.Mode = agents.ModeGlobal
	for _, e := range []agents.Env{global, env} {
		if _, err := New().Apply(e, agents.ApplyOpts{Force: true}); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}
	if plugin, dups := PluginDuplicates(env.Home, env.Root); plugin != "" || dups != nil {
		t.Fatalf("plugin off: got %q %v, want nothing", plugin, dups)
	}

	enableUserPlugin(t, env)
	settings := userSettingsPath(env.Home)
	plugin, dups := PluginDuplicates(env.Home, env.Root)
	if plugin != "gortex@gortex" {
		t.Errorf("plugin = %q, want gortex@gortex", plugin)
	}
	want := []string{
		userClaudeJSONPath(env.Home),
		filepath.Join(env.Home, ".claude", "agents"),
		filepath.Join(env.Home, ".claude", "commands"),
		settings,
		filepath.Join(env.Home, ".claude", "skills"),
		filepath.Join(env.Root, ".claude", "settings.local.json"),
		filepath.Join(env.Root, ".mcp.json"),
	}
	slices.Sort(want)
	if !slices.Equal(dups, want) {
		t.Errorf("duplicates = %v, want %v", dups, want)
	}

	fresh := pluginTestEnv(t)
	writeSettingsFile(t, userSettingsPath(fresh.Home), gortexPluginOn)
	freshGlobal := fresh
	freshGlobal.Mode = agents.ModeGlobal
	freshGlobal.InstallGlobalInstructions = true
	for _, e := range []agents.Env{freshGlobal, fresh} {
		if _, err := New().Apply(e, agents.ApplyOpts{}); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}
	if _, dups := PluginDuplicates(fresh.Home, fresh.Root); len(dups) != 0 {
		t.Errorf("a plugin-aware setup reports duplicates %v", dups)
	}
}

// fullSetupThenPlugin runs install and init as before the plugin, then
// enables the plugin in the user settings.
func fullSetupThenPlugin(t *testing.T, env agents.Env) {
	t.Helper()
	global := env
	global.Mode = agents.ModeGlobal
	for _, e := range []agents.Env{global, env} {
		if _, err := New().Apply(e, agents.ApplyOpts{}); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}
	enableUserPlugin(t, env)
}

func enableUserPlugin(t *testing.T, env agents.Env) {
	t.Helper()
	settings := userSettingsPath(env.Home)
	body, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	writeSettingsFile(t, settings, strings.Replace(string(body), "{", `{"enabledPlugins":{"gortex@gortex":true},`, 1))
}

// TestPluginAwareRunWarnsAboutEarlierSetup: install and init leave a setup
// written before the plugin in place, so they warn that Gortex is still
// registered twice and say how to keep one copy.
func TestPluginAwareRunWarnsAboutEarlierSetup(t *testing.T) {
	for _, mode := range []agents.Mode{agents.ModeGlobal, agents.ModeProject} {
		env := pluginTestEnv(t)
		fullSetupThenPlugin(t, env)
		env.Mode = mode
		res, err := New().Apply(env, agents.ApplyOpts{})
		if err != nil {
			t.Fatalf("apply: %v", err)
		}
		if len(res.Warnings) != 1 {
			t.Fatalf("mode %v: warnings = %v, want one about the earlier setup", mode, res.Warnings)
		}
		for _, want := range []string{userClaudeJSONPath(env.Home), "gortex uninstall --global", "claude plugin disable gortex@gortex"} {
			if !strings.Contains(res.Warnings[0], want) {
				t.Errorf("mode %v: warning does not mention %q: %s", mode, want, res.Warnings[0])
			}
		}
		if !userScopeGortexRegistered(env.Home) {
			t.Errorf("mode %v: the earlier MCP server was removed; install and init only skip", mode)
		}
	}
}

// TestPluginDuplicatesRemedyFollowsScope: the way to keep one copy depends on
// where the plugin is enabled. `gortex install` reads only the user settings,
// so for a plugin enabled in a project alone, re-running it would write the
// duplicates again.
func TestPluginDuplicatesRemedyFollowsScope(t *testing.T) {
	for _, tc := range []struct {
		name           string
		project        bool
		projectFiles   bool
		want, dontWant []string
	}{
		{name: "user plugin", want: []string{"`claude plugin disable gortex@gortex`", "`gortex uninstall --global` then `gortex install`"}, dontWant: []string{"--scope", "by hand"}},
		{name: "project plugin", project: true, want: []string{"`claude plugin disable gortex@gortex --scope local`", "`gortex uninstall --global`", "every project"}, dontWant: []string{"`gortex install`", "by hand"}},
		{name: "project files", projectFiles: true, want: []string{".mcp.json", ".claude/settings.local.json", "by hand"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := pluginTestEnv(t)
			setup := env
			if !tc.projectFiles {
				setup.Mode = agents.ModeGlobal
			}
			if _, err := New().Apply(setup, agents.ApplyOpts{}); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if tc.project || tc.projectFiles {
				writeSettingsFile(t, filepath.Join(env.Root, ".claude", "settings.json"), gortexPluginOn)
			} else {
				enableUserPlugin(t, env)
			}
			plugin, dups := PluginDuplicates(env.Home, env.Root)
			if len(dups) == 0 {
				t.Fatal("no duplicates to remedy")
			}
			remedy := PluginDuplicatesRemedy(env.Home, env.Root, plugin, dups)
			for _, want := range tc.want {
				if !strings.Contains(remedy, filepath.FromSlash(want)) {
					t.Errorf("remedy does not mention %q: %s", want, remedy)
				}
			}
			for _, bad := range tc.dontWant {
				if strings.Contains(remedy, bad) {
					t.Errorf("remedy mentions %q: %s", bad, remedy)
				}
			}
		})
	}
}

// TestInstructionsSwitchAddsNoSkillsWithPlugin: `gortex instructions switch`
// syncs the user-level skills; with the plugin enabled it adds none, while
// skills outside the new profile are still pruned.
func TestInstructionsSwitchAddsNoSkillsWithPlugin(t *testing.T) {
	fresh := pluginTestEnv(t)
	writeSettingsFile(t, userSettingsPath(fresh.Home), gortexPluginOn)
	if _, err := SyncGlobalSkills(nil, fresh.Home, nil, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, dups := PluginDuplicates(fresh.Home, ""); len(dups) != 0 {
		t.Errorf("a switch with the plugin enabled added %v", dups)
	}

	// An earlier setup: a switch to a smaller profile still prunes it, and a
	// skill of the new profile that is missing is not added back.
	env := pluginTestEnv(t)
	dir := filepath.Join(env.Home, ".claude")
	fullSetupThenPlugin(t, env)
	if err := os.RemoveAll(filepath.Join(dir, "skills", "gortex-explore")); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncGlobalSkills(nil, env.Home, []string{"gortex-guide", "gortex-explore"}, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "skills", "gortex-guide", "SKILL.md"), filepath.Join(dir, "commands", "gortex-guide.md")} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the switch removed %s, which is in the profile: %v", path, err)
		}
	}
	for _, path := range []string{filepath.Join(dir, "skills", "gortex-explore"), filepath.Join(dir, "skills", "gortex-debug"), filepath.Join(dir, "commands", "gortex-debug.md")} {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("the switch left or added %s", path)
		}
	}
}

// teamBlock is what `gortex init --team` merges into the project's shared
// settings (#971).
const teamBlock = `{
  "extraKnownMarketplaces": {
    "gortex": {
      "source": { "source": "github", "repo": "gortexhq/claude-plugin" },
      "autoUpdate": true
    }
  },
  "enabledPlugins": { "gortex@gortex": true }
}`

// teamTestEnv is pluginTestEnv for `gortex init --team`, with the user's home
// directory under the temporary home as well.
func teamTestEnv(t *testing.T) agents.Env {
	t.Helper()
	env := pluginTestEnv(t)
	testenv.SetHome(t, env.Home)
	env.TeamPlugin = true
	return env
}

// settingsObject parses a settings file body; an empty or `null` body is an
// empty object.
func settingsObject(t *testing.T, body string) map[string]any {
	t.Helper()
	object := map[string]any{}
	if strings.TrimSpace(body) != "" {
		if err := json.Unmarshal([]byte(body), &object); err != nil {
			t.Fatalf("parse %s: %v", body, err)
		}
	}
	if object == nil {
		object = map[string]any{}
	}
	return object
}

// TestInitTeamEnablesPluginInSharedSettings: `gortex init --team` adds the
// gortex marketplace and the enabled plugin to the project's settings.json,
// whether the file is missing, empty or already carries a team's settings,
// and changes nothing else in it. The same run leaves the MCP server and the
// hooks to the plugin (#962), and a second run changes nothing.
func TestInitTeamEnablesPluginInSharedSettings(t *testing.T) {
	for _, tc := range []struct{ name, before string }{
		{name: "missing"},
		{name: "empty", before: "\n"},
		{name: "null", before: "null"},
		{name: "team settings", before: `{
  "model": "claude-sonnet-5",
  "permissions": {"allow": ["Bash(make test)"], "deny": ["Read(./.env)"]},
  "hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "./lint.sh"}]}]},
  "extraKnownMarketplaces": {"acme": {"source": {"source": "git", "url": "https://git.example.com/acme.git"}}},
  "enabledPlugins": {"fmt@acme": true, "gortex@acme": false},
  "cleanupPeriodDays": 7
}`},
		{name: "marketplace already there", before: `{"extraKnownMarketplaces":{"gortex":{"source":{"source":"github","repo":"gortexhq/claude-plugin"},"autoUpdate":true}}}`},
		{name: "plugin already on", before: gortexPluginOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := teamTestEnv(t)
			settings := filepath.Join(env.Root, ".claude", "settings.json")
			if tc.before != "" {
				writeSettingsFile(t, settings, tc.before)
			}

			// The merge alone: the file is what it was, plus the two entries.
			if _, notes, err := enableTeamPlugin(io.Discard, settings, agents.ApplyOpts{}); err != nil || len(notes) != 0 {
				t.Fatalf("enableTeamPlugin: notes %v, err %v", notes, err)
			}
			want := settingsObject(t, tc.before)
			for key, entries := range settingsObject(t, teamBlock) {
				section, _ := want[key].(map[string]any)
				if section == nil {
					section = map[string]any{}
					want[key] = section
				}
				maps.Copy(section, entries.(map[string]any))
			}
			merged, err := os.ReadFile(settings)
			if err != nil {
				t.Fatal(err)
			}
			if got := settingsObject(t, string(merged)); !reflect.DeepEqual(got, want) {
				t.Errorf("settings.json = %v, want %v", got, want)
			}

			res, err := New().Apply(env, agents.ApplyOpts{})
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if len(res.Warnings) != 0 {
				t.Errorf("warnings: %v", res.Warnings)
			}
			if _, err := os.Stat(filepath.Join(env.Root, ".mcp.json")); err == nil {
				t.Error("init wrote .mcp.json next to the plugin it enabled")
			}
			if local := filepath.Join(env.Root, ".claude", "settings.local.json"); hasGortexHooks(t, local) {
				t.Errorf("init wrote hooks into %s next to the plugin it enabled", local)
			}
			for _, rule := range allowedPermissions(t, settings) {
				if strings.HasPrefix(rule, userMCPToolPrefix) {
					t.Errorf("permission rule %q names the MCP server the plugin replaces", rule)
				}
			}

			written, _ := os.ReadFile(settings)
			res, err = New().Apply(env, agents.ApplyOpts{})
			if err != nil {
				t.Fatalf("second apply: %v", err)
			}
			for _, f := range res.Files {
				if f.Path == settings && f.Action != agents.ActionSkip {
					t.Errorf("second run: %s %s", f.Action, f.Path)
				}
			}
			if again, _ := os.ReadFile(settings); string(again) != string(written) {
				t.Errorf("second run rewrote %s:\n%s\nwas:\n%s", settings, again, written)
			}
		})
	}
}

// TestInitTeamLeavesExistingEntries: --team only adds what is missing. A
// gortex marketplace entry the file already has stays as it is and the plugin
// is enabled from it, which init says once. With the plugin turned off in the
// shared settings, or a gortex plugin of another marketplace turned on, --team
// adds nothing and says so on every run; --force changes none of this.
func TestInitTeamLeavesExistingEntries(t *testing.T) {
	const acme = `"acme":{"source":{"source":"git","url":"https://git.example.com/acme.git"}}`
	for _, tc := range []struct {
		name, before, note string
		enables, mcp       bool
	}{
		{name: "same repository, no autoUpdate", enables: true, note: "marketplace entry of its own",
			before: `{"extraKnownMarketplaces":{"gortex":{"source":{"source":"github","repo":"gortexhq/claude-plugin"}}}}`},
		{name: "auto-update off", enables: true, note: "marketplace entry of its own",
			before: `{"extraKnownMarketplaces":{"gortex":{"source":{"source":"github","repo":"gortexhq/claude-plugin"},"autoUpdate":false}}}`},
		{name: "a mirror", enables: true, note: "marketplace entry of its own",
			before: `{"extraKnownMarketplaces":{"gortex":{"source":{"source":"git","url":"https://git.example.com/gortex.git","ref":"v1"}}}}`},
		{name: "plugin off", mcp: true, note: "gortex@gortex to false",
			before: `{"enabledPlugins":{"gortex@gortex":false}}`},
		{name: "another marketplace's plugin on", note: "already enables gortex@acme",
			before: `{"extraKnownMarketplaces":{` + acme + `},"enabledPlugins":{"gortex@acme":true}}`},
	} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, force %v", tc.name, force), func(t *testing.T) {
				env := teamTestEnv(t)
				settings := filepath.Join(env.Root, ".claude", "settings.json")
				writeSettingsFile(t, settings, tc.before)
				want := settingsObject(t, tc.before)
				if tc.enables {
					want["enabledPlugins"] = map[string]any{"gortex@gortex": true}
				}

				res, err := New().Apply(env, agents.ApplyOpts{Force: force})
				if err != nil {
					t.Fatalf("apply: %v", err)
				}
				if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], tc.note) {
					t.Errorf("warnings = %q, want one containing %q", res.Warnings, tc.note)
				}
				written, _ := os.ReadFile(settings)
				got := settingsObject(t, string(written))
				delete(got, "permissions")
				if !reflect.DeepEqual(got, want) {
					t.Errorf("settings.json = %v, want %v", got, want)
				}
				if _, err := os.Stat(filepath.Join(env.Root, ".mcp.json")); (err == nil) != tc.mcp {
					t.Errorf(".mcp.json written: %v, want %v", err == nil, tc.mcp)
				}

				res, err = New().Apply(env, agents.ApplyOpts{Force: force})
				if err != nil {
					t.Fatalf("second apply: %v", err)
				}
				wantAgain := 1
				if tc.enables {
					wantAgain = 0
				}
				if len(res.Warnings) != wantAgain {
					t.Errorf("second run: %d warnings %q, want %d", len(res.Warnings), res.Warnings, wantAgain)
				}
			})
		}
	}
}

// TestInitTeamUsesMarketplaceAlias: Claude Code ignores additionalMarketplaces
// once the same file also has extraKnownMarketplaces, so in a file that uses
// the alias the gortex entry joins it.
func TestInitTeamUsesMarketplaceAlias(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "settings.json")
	writeSettingsFile(t, settings, `{"additionalMarketplaces":{"acme":{"source":{"source":"git","url":"https://git.example.com/acme.git"}}}}`)
	if _, _, err := enableTeamPlugin(io.Discard, settings, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	written, _ := os.ReadFile(settings)
	after := settingsObject(t, string(written))
	markets, _ := after["additionalMarketplaces"].(map[string]any)
	if _, canonical := after["extraKnownMarketplaces"]; canonical || markets["acme"] == nil || markets["gortex"] == nil {
		t.Errorf("the gortex marketplace did not join the alias:\n%s", written)
	}
}

// TestInitTeamLeavesUnmergeableSettings: --team stops before writing anything
// when the shared settings are not a JSON object, or one of the two sections
// is not, instead of replacing what it cannot merge into. It stops the same
// way when the permissions the run adds its rule to later cannot take it.
func TestInitTeamLeavesUnmergeableSettings(t *testing.T) {
	for _, before := range []string{`{"permissions":`, `{"model": "opus",}`, `[]`, `"text"`,
		`{"enabledPlugins":["gortex@gortex"]}`, `{"extraKnownMarketplaces":"gortex"}`,
		`{"permissions":"x"}`, `{"permissions":{"allow":"x"}}`} {
		t.Run(before, func(t *testing.T) {
			env := teamTestEnv(t)
			settings := filepath.Join(env.Root, ".claude", "settings.json")
			writeSettingsFile(t, settings, before)

			if _, err := New().Apply(env, agents.ApplyOpts{}); err == nil || !strings.Contains(err.Error(), settings) {
				t.Errorf("apply error = %v, want one naming %s", err, settings)
			}
			if after, _ := os.ReadFile(settings); string(after) != before {
				t.Errorf("%s was rewritten to %s", settings, after)
			}
			entries, err := os.ReadDir(env.Root)
			if err != nil {
				t.Fatal(err)
			}
			if names, _ := os.ReadDir(filepath.Join(env.Root, ".claude")); len(entries) != 1 || len(names) != 1 {
				t.Errorf("init wrote next to the settings it could not merge into: %v, %v", entries, names)
			}
		})
	}
}

// TestInitTeamDryRunMatchesRun: a dry run writes nothing and plans what the
// run then does. What --team commits follows the shared settings alone: with
// the plugin on there, .mcp.json is left to it and the permission rule names
// its tools, and with the plugin kept off there the run writes both for the
// MCP server. The runner's local and user settings decide only the local
// hooks, whether they turn the plugin off or turn one on. The run warns, and
// the dry run with it, when those settings would have this clone load Gortex
// twice: another gortex plugin next to the team's, or a plugin of the
// runner's own next to the .mcp.json the run adds, which only that run says.
func TestInitTeamDryRunMatchesRun(t *testing.T) {
	const off = `{"enabledPlugins":{"gortex@gortex":false}}`
	const acmeOn = `{"enabledPlugins":{"gortex@acme":true}}`
	for _, tc := range []struct {
		name, user, project, local string
		team, mcp                  agents.ActionKind
		hooks                      bool
		warns                      []string
	}{
		{name: "plugin on", team: agents.ActionWouldCreate, mcp: agents.ActionSkip},
		{name: "off in local settings", local: off, team: agents.ActionWouldCreate, mcp: agents.ActionSkip, hooks: true},
		{name: "kept off in shared settings", project: off, team: agents.ActionSkip, mcp: agents.ActionWouldCreate, hooks: true,
			warns: []string{"gortex@gortex to false"}},
		{name: "kept off in shared settings, on in local settings", project: off, local: gortexPluginOn, team: agents.ActionSkip, mcp: agents.ActionWouldCreate,
			warns: []string{"gortex@gortex to false", "registered twice on this machine"}},
		{name: "kept off in shared settings, another on in user settings", user: acmeOn, project: off, team: agents.ActionSkip, mcp: agents.ActionWouldCreate,
			warns: []string{"gortex@gortex to false", "gortex@acme plugin enabled in your own settings, so Gortex is registered twice on this machine"}},
		{name: "another on in local settings", local: acmeOn, team: agents.ActionWouldCreate, mcp: agents.ActionSkip,
			warns: []string{"gortex@acme and gortex@gortex are enabled in this clone, so Claude Code would load"}},
		{name: "another on in user settings", user: `{"enabledPlugins":{"gortex@internal":true}}`, team: agents.ActionWouldCreate, mcp: agents.ActionSkip,
			warns: []string{"gortex@gortex and gortex@internal are enabled in this clone"}},
		{name: "another on in user settings, off in local settings", user: acmeOn, local: `{"enabledPlugins":{"gortex@acme":false}}`, team: agents.ActionWouldCreate, mcp: agents.ActionSkip},
		{name: "another on in user settings, the team's off in local settings", user: acmeOn, local: off, team: agents.ActionWouldCreate, mcp: agents.ActionSkip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := teamTestEnv(t)
			writeTestSettings(t, env, tc.user, tc.project, tc.local)
			settings := filepath.Join(env.Root, ".claude", "settings.json")
			local := filepath.Join(env.Root, ".claude", "settings.local.json")
			mcp := filepath.Join(env.Root, ".mcp.json")

			res, err := New().Apply(env, agents.ApplyOpts{DryRun: true})
			if err != nil {
				t.Fatalf("dry run: %v", err)
			}
			if after, _ := os.ReadFile(settings); string(after) != tc.project {
				t.Errorf("dry run wrote %s: %s", settings, after)
			}
			for _, path := range []string{mcp, filepath.Join(env.Root, "CLAUDE.md")} {
				if _, err := os.Stat(path); err == nil {
					t.Errorf("dry run wrote %s", path)
				}
			}
			planned := map[string]agents.ActionKind{}
			for _, f := range res.Files {
				if _, seen := planned[f.Path]; !seen {
					planned[f.Path] = f.Action
				}
			}
			if planned[settings] != tc.team || planned[mcp] != tc.mcp {
				t.Errorf("dry run plans %s for settings.json and %s for .mcp.json, want %s and %s",
					planned[settings], planned[mcp], tc.team, tc.mcp)
			}
			if _, hooks := planned[local]; hooks != tc.hooks {
				t.Errorf("dry run plans hooks in %s: %v, want %v", local, hooks, tc.hooks)
			}
			if len(res.Warnings) != len(tc.warns) {
				t.Errorf("dry run warnings = %q, want %d", res.Warnings, len(tc.warns))
			}
			for i, want := range tc.warns {
				if i < len(res.Warnings) && !strings.Contains(res.Warnings[i], want) {
					t.Errorf("dry run warning %d = %q, want one containing %q", i, res.Warnings[i], want)
				}
			}
			planWarnings := res.Warnings

			res, err = New().Apply(env, agents.ApplyOpts{})
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if !slices.Equal(res.Warnings, planWarnings) {
				t.Errorf("the run warned %q, the dry run %q", res.Warnings, planWarnings)
			}
			if _, err := os.Stat(mcp); (err == nil) != (tc.mcp == agents.ActionWouldCreate) {
				t.Errorf("the dry run planned %s for .mcp.json, but the run disagreed: %v", tc.mcp, err)
			}
			prefix := userMCPToolPrefix
			if tc.mcp == agents.ActionSkip {
				prefix = pluginMCPToolPrefix
			}
			allow := allowedPermissions(t, settings)
			if len(allow) != len(agents.CompactMCPAutoApproveTools()) {
				t.Errorf("%s allows %v, want one rule per read-only tool", settings, allow)
			}
			for _, rule := range allow {
				if !strings.HasPrefix(rule, prefix) {
					t.Errorf("%s allows %q, want the %s tool names the shared settings call for", settings, rule, prefix)
				}
			}
			if hooks := hasGortexHooks(t, local); hooks != tc.hooks {
				t.Errorf("hooks in %s: %v, want %v", local, hooks, tc.hooks)
			}

			// Only the run that adds .mcp.json says it is registered twice.
			res, err = New().Apply(env, agents.ApplyOpts{})
			if err != nil {
				t.Fatalf("second apply: %v", err)
			}
			for _, warning := range res.Warnings {
				if strings.Contains(warning, "registered twice on this machine") {
					t.Errorf("the second run warned again: %q", warning)
				}
			}
		})
	}
}

// TestUpsertGlobalMCPConfigBackupOnlyFromThisRun guards issue #3161: a dry
// run must leave an existing .bak alone, and a valid config must not rename
// a backup left over from an earlier run.
func TestUpsertGlobalMCPConfigBackupOnlyFromThisRun(t *testing.T) {
	t.Run("dry run leaves existing backup", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, ".claude.json")
		writeSettingsFile(t, path, `{not valid json`)
		bak := path + ".bak"
		writeSettingsFile(t, bak, "previous backup")
		before, _ := os.ReadFile(path)

		if _, err := upsertGlobalMCPConfig(io.Discard, path, agents.ApplyOpts{DryRun: true}); err != nil {
			t.Fatalf("dry run on malformed config failed: %v", err)
		}
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Fatalf("dry run changed %s", path)
		}
		if got, err := os.ReadFile(bak); err != nil || string(got) != "previous backup" {
			t.Fatalf("backup was renamed or changed: err=%v body=%q", err, got)
		}
		matches, _ := filepath.Glob(path + ".bak-*")
		if len(matches) != 0 {
			t.Fatalf("dry run created timestamped backups: %v", matches)
		}
	})

	t.Run("malformed config creates timestamped backup on real run", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, ".claude.json")
		writeSettingsFile(t, path, `{not valid json`)

		if _, err := upsertGlobalMCPConfig(io.Discard, path, agents.ApplyOpts{}); err != nil {
			t.Fatal(err)
		}
		matches, _ := filepath.Glob(path + ".bak-*")
		if len(matches) != 1 {
			t.Fatalf("expected 1 timestamped backup, got %v", matches)
		}
	})

	t.Run("valid config leaves old backup", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, ".claude.json")
		writeSettingsFile(t, path, `{"mcpServers":{"other":{"command":"other"}}}`)
		bak := path + ".bak"
		writeSettingsFile(t, bak, "old backup")

		if _, err := upsertGlobalMCPConfig(io.Discard, path, agents.ApplyOpts{}); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(bak); err != nil || string(got) != "old backup" {
			t.Fatalf("unrelated backup was renamed or changed: err=%v body=%q", err, got)
		}
		matches, _ := filepath.Glob(path + ".bak-*")
		if len(matches) != 0 {
			t.Fatalf("renamed an unrelated backup: %v", matches)
		}
	})
}

// TestClaudeCodeRejectsWrongTypedMCPServers keeps a wrongly typed mcpServers
// value intact and stops setup instead of replacing it (#3286).
func TestClaudeCodeRejectsWrongTypedMCPServers(t *testing.T) {
	env := pluginTestEnv(t)
	env.Mode = agents.ModeGlobal
	path := userClaudeJSONPath(env.Home)
	agentstest.AssertRejectsWrongTypedMCPServers(t, New(), env, path, agents.ApplyOpts{})
}
