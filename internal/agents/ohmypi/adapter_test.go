package ohmypi

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
	"github.com/zzet/gortex/internal/profiles"
)

func TestOhMyPi_ProjectMode(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.SkillsRouting = "- [auth](.omp/skills/gortex-auth/SKILL.md)\n"
	env.GeneratedSkills = []agents.GeneratedSkill{
		{
			CommunityID: "c1",
			Label:       "auth",
			DirName:     "gortex-auth",
			Content:     "---\nname: gortex-auth\ndescription: Auth community\n---\n# Auth\n",
		},
	}

	if err := os.MkdirAll(filepath.Join(env.Root, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := New()
	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Detected || !res.Configured {
		t.Fatalf("expected Detected=true and Configured=true: %+v", res)
	}

	mcp := agentstest.ReadJSON(t, filepath.Join(env.Root, ".omp", "mcp.json"))
	servers := mcp["mcpServers"].(map[string]any)
	if _, ok := servers["gortex"]; !ok {
		t.Fatalf("gortex server missing: %v", servers)
	}

	agentsMd, err := os.ReadFile(filepath.Join(env.Root, "AGENTS.md"))
	if err != nil || !strings.Contains(string(agentsMd), agents.CommunitiesStartMarker) {
		t.Fatalf("AGENTS.md missing communities block: %v", err)
	}

	skillPath := filepath.Join(env.Root, ".omp", "skills", "gortex-auth", "SKILL.md")
	if _, err := os.Stat(skillPath); err != nil {
		t.Fatalf("generated skill missing: %v", err)
	}

	agentstest.AssertIdempotent(t, a, env)
}

func TestOhMyPi_GlobalInstallInspectAndRemove(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true
	env.InstallGlobalInstructions = true
	env.HookCommand = "/usr/local/bin/gortex hook"
	env.HookMode = "enrich"

	if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := New()
	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply global: %v", err)
	}
	if !res.Detected || !res.Configured {
		t.Fatalf("expected Detected=true and Configured=true: %+v", res)
	}

	state := Inspect(env.Home)
	if !state.MCPServer || !state.ExtensionPresent || !state.InstructionsWired {
		t.Fatalf("unexpected inspect state: %+v", state)
	}
	if state.Skills != len(agents.GlobalSkills) {
		t.Fatalf("skills=%d want %d", state.Skills, len(agents.GlobalSkills))
	}
	if state.Commands != len(agents.SlashCommands) {
		t.Fatalf("commands=%d want %d", state.Commands, len(agents.SlashCommands))
	}
	if state.Agents != len(agents.SubAgents) {
		t.Fatalf("agents=%d want %d", state.Agents, len(agents.SubAgents))
	}
	if mode, ok := InstalledHookMode(env.Home); !ok || mode != "enrich" {
		t.Fatalf("InstalledHookMode=(%q, %v), want (enrich, true)", mode, ok)
	}

	// Verify subagents include explicit graph-only tools frontmatter (no native read/grep/glob).
	for _, id := range SubAgentNames() {
		raw, err := os.ReadFile(subAgentPath(env.Home, id))
		if err != nil {
			t.Fatalf("read subagent %s: %v", id, err)
		}
		s := string(raw)
		if !strings.Contains(s, "tools:") || !strings.Contains(s, "mcp__gortex__") {
			t.Fatalf("subagent %s missing graph-only tools frontmatter:\n%s", id, s)
		}
		if strings.Contains(s, "read, grep, glob") {
			t.Fatalf("subagent %s must not include native read/grep/glob:\n%s", id, s)
		}
	}

	agentstest.AssertIdempotent(t, a, env)

	// Sidecar hookMode overrides extension mode for InstalledHookMode and is cleaned by RemoveGlobal.
	if err := os.WriteFile(SidecarPath(env.Home), []byte("{\n  \"hookMode\": \"nudge\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if mode, ok := InstalledHookMode(env.Home); !ok || mode != "nudge" {
		t.Fatalf("InstalledHookMode with sidecar=(%q, %v), want (nudge, true)", mode, ok)
	}

	// OwnedFiles recognizes all owned artifacts (extension, rule, skills, commands, subagents)
	// and preserves enrich mode while leaving user-edited commands/subagents untouched.
	owned := a.OwnedFiles(env)
	wantOwned := 2 + len(agents.GlobalSkills) + len(agents.SlashCommands) + len(agents.SubAgents)
	if len(owned) != wantOwned {
		t.Fatalf("OwnedFiles len=%d, want %d (ext+rule+skills+commands+subagents)", len(owned), wantOwned)
	}
	extBytes, err := os.ReadFile(ExtensionPath(env.Home))
	if err != nil {
		t.Fatal(err)
	}
	rendered, recognized := owned[0].Render(extBytes)
	if !recognized || !strings.Contains(rendered, `"--mode=enrich"`) {
		t.Fatalf("OwnedFiles failed to recognize/preserve enrich mode: recognized=%v", recognized)
	}
	cmdPath := filepath.Join(globalCommandsDir(env.Home), "gortex-guide"+commandFileExt)
	agentPath := subAgentPath(env.Home, SubAgentNames()[0])
	var checkedCmd, checkedAgent bool
	for _, f := range owned {
		switch f.Path {
		case cmdPath:
			b, err := os.ReadFile(cmdPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := f.Render(b); !ok {
				t.Fatalf("OwnedFiles did not recognize unmodified command %s", cmdPath)
			}
			if _, ok := f.Render([]byte("# user customized command\n")); ok {
				t.Fatalf("OwnedFiles must not recognize user-modified command %s", cmdPath)
			}
			checkedCmd = true
		case agentPath:
			b, err := os.ReadFile(agentPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := f.Render(b); !ok {
				t.Fatalf("OwnedFiles did not recognize unmodified subagent %s", agentPath)
			}
			if _, ok := f.Render([]byte("# user customized subagent\n")); ok {
				t.Fatalf("OwnedFiles must not recognize user-modified subagent %s", agentPath)
			}
			checkedAgent = true
		}
	}
	if !checkedCmd || !checkedAgent {
		t.Fatalf("OwnedFiles missing expected command (%v) or subagent (%v)", checkedCmd, checkedAgent)
	}

	// SyncSkills narrows skills cleanly.
	var buf bytes.Buffer
	if _, err := SyncSkills(&buf, env.Home, []string{"gortex-guide"}, agents.ApplyOpts{}); err != nil {
		t.Fatalf("SyncSkills: %v", err)
	}
	if Inspect(env.Home).Skills != 1 {
		t.Fatalf("expected 1 skill after SyncSkills, got %d", Inspect(env.Home).Skills)
	}

	// User-modified skill and sibling MCP server must be preserved by RemoveGlobal.
	guidePath := filepath.Join(globalSkillsDir(env.Home), "gortex-guide", skillFileName)
	if err := os.WriteFile(guidePath, []byte("# customized by user\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := agents.MergeJSON(nil, GlobalMCPPath(env.Home), func(root map[string]any, _ bool) (bool, error) {
		servers := root["mcpServers"].(map[string]any)
		servers["other"] = map[string]any{"command": "other-mcp"}
		return true, nil
	}, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}

	artifacts := GlobalArtifacts(env.Home)
	if len(artifacts) == 0 {
		t.Fatal("expected non-empty GlobalArtifacts")
	}
	removed, failures := a.RemoveGlobal(env, agents.ApplyOpts{})
	if len(failures) > 0 || removed == 0 {
		t.Fatalf("RemoveGlobal removed=%d failures=%v", removed, failures)
	}
	after := Inspect(env.Home)
	if after.MCPServer || after.ExtensionPresent || after.InstructionsWired || after.Commands != 0 || after.Agents != 0 {
		t.Fatalf("expected clean state after RemoveGlobal, got %+v", after)
	}
	if _, err := os.Stat(SidecarPath(env.Home)); !os.IsNotExist(err) {
		t.Fatalf("expected sidecar gortex.json to be removed, stat err=%v", err)
	}
	if _, err := os.Stat(guidePath); err != nil {
		t.Fatalf("customized skill should have been preserved: %v", err)
	}
	mcpAfter := agentstest.ReadJSON(t, GlobalMCPPath(env.Home))
	serversAfter := mcpAfter["mcpServers"].(map[string]any)
	if _, ok := serversAfter["other"]; !ok {
		t.Fatalf("sibling MCP server was not preserved: %v", serversAfter)
	}
}

func TestAgentDir_TildeAndRelativeExpansion(t *testing.T) {
	realHome, err := os.UserHomeDir()
	if err != nil || realHome == "" {
		t.Skip("no real user home")
	}
	t.Setenv("PI_CODING_AGENT_DIR", "~/custom-omp/agent")
	got := AgentDir(realHome)
	want := filepath.Join(realHome, "custom-omp", "agent")
	if got != want {
		t.Fatalf("AgentDir(~/) = %q, want %q", got, want)
	}

	t.Setenv("PI_CODING_AGENT_DIR", "./rel-omp")
	gotRel := AgentDir(realHome)
	if !filepath.IsAbs(gotRel) || !strings.HasSuffix(gotRel, filepath.Join("rel-omp")) {
		t.Fatalf("AgentDir(relative) = %q, want absolute path ending in rel-omp", gotRel)
	}
}

func TestOhMyPi_RuleProfileRefreshAndUserEditProtection(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallGlobalInstructions = true
	if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := New()
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// Append user content after the marked block and verify ruleOwnedFile refreshes
	// only the marked region while keeping frontmatter and user notes intact.
	const userNote = "\n## My local OMP note\nKeep this.\n"
	rp := RulePath(env.Home)
	orig, err := os.ReadFile(rp)
	if err != nil {
		t.Fatal(err)
	}
	withNote := string(orig) + userNote
	rf := ruleOwnedFile(env)
	updated, recognized := rf.Render([]byte(withNote))
	if !recognized {
		t.Fatal("ruleOwnedFile did not recognize marked rule file")
	}
	if !strings.HasPrefix(updated, ruleFrontmatter) || !strings.HasSuffix(updated, userNote) {
		t.Fatalf("ruleOwnedFile did not preserve frontmatter and user note:\n%s", updated)
	}

	// A user-authored edit inside the managed markers must NOT be overwritten by
	// Apply (install/upgrade) unless Force is set.
	editedInside := strings.Replace(string(orig), agents.GlobalRulesEndMarker,
		"\nCustom team policy inside managed markers.\n\n"+agents.GlobalRulesEndMarker, 1)
	if err := os.WriteFile(rp, []byte(editedInside), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("re-apply on edited managed block: %v", err)
	}
	if gotInside, err := os.ReadFile(rp); err != nil || string(gotInside) != editedInside {
		t.Fatalf("Apply overwrote user edits inside managed markers (err=%v):\n%s", err, string(gotInside))
	}

	// A user-authored rule file without Gortex markers must not be overwritten.
	const custom = "---\ndescription: \"custom\"\n---\n# Hand-written rule\n"
	if err := os.WriteFile(rp, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := rf.Render([]byte(custom)); ok {
		t.Fatal("ruleOwnedFile must not recognize a marker-less user rule file")
	}
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	got, err := os.ReadFile(rp)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != custom {
		t.Fatalf("Apply overwrote customized marker-less rule file:\n%s", string(got))
	}

	// A symlinked rule file (e.g. dotfiles) must never be replaced by Apply.
	target := filepath.Join(t.TempDir(), "dotfiles-gortex.md")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rp); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, rp); err == nil {
		if _, err := a.Apply(env, agents.ApplyOpts{Force: true}); err != nil {
			t.Fatalf("Apply on symlinked rule: %v", err)
		}
		info, err := os.Lstat(rp)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("Apply replaced symlinked rule file (err=%v, mode=%v)", err, info)
		}
	}
}

func TestOhMyPi_RemoveGlobalPreservesRuleUserContent(t *testing.T) {
	coreProfile, ok := profiles.ByName("core")
	if !ok {
		t.Fatal("core profile missing")
	}
	shippedBlock := agents.GlobalRulesStartMarker + "\n" +
		strings.TrimRight(coreProfile.Body(), "\n") + "\n\n" +
		agents.GlobalRulesEndMarker + "\n"

	t.Run("only managed block deletes file and repeated uninstall is noop", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallGlobalInstructions = true
		rp := RulePath(env.Home)
		if err := os.MkdirAll(filepath.Dir(rp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rp, []byte(ruleFrontmatter+shippedBlock), 0o644); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(GlobalArtifacts(env.Home), rp) {
			t.Fatal("GlobalArtifacts missing shipped rule file")
		}
		a := New()
		removed, failures := a.RemoveGlobal(env, agents.ApplyOpts{})
		if len(failures) != 0 || removed != 1 {
			t.Fatalf("first RemoveGlobal: removed=%d failures=%v", removed, failures)
		}
		if _, err := os.Stat(rp); !os.IsNotExist(err) {
			t.Fatalf("rule file should have been deleted, stat err=%v", err)
		}
		removed, failures = a.RemoveGlobal(env, agents.ApplyOpts{})
		if len(failures) != 0 || removed != 0 {
			t.Fatalf("second RemoveGlobal: removed=%d failures=%v", removed, failures)
		}
	})

	t.Run("user content before and after managed block preserved byte-for-byte", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		rp := RulePath(env.Home)
		if err := os.MkdirAll(filepath.Dir(rp), 0o755); err != nil {
			t.Fatal(err)
		}
		const before = ruleFrontmatter + "# User Header\nKeep before.\n\n"
		const after = "\n# User Footer\nKeep after.\n"
		if err := os.WriteFile(rp, []byte(before+shippedBlock+after), 0o644); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(GlobalArtifacts(env.Home), rp) {
			t.Fatal("GlobalArtifacts missing merged rule file with shipped block")
		}
		a := New()
		removed, failures := a.RemoveGlobal(env, agents.ApplyOpts{})
		if len(failures) != 0 || removed != 1 {
			t.Fatalf("first RemoveGlobal: removed=%d failures=%v", removed, failures)
		}
		got, err := os.ReadFile(rp)
		if err != nil {
			t.Fatalf("rule file with user content was deleted: %v", err)
		}
		if string(got) != before+after {
			t.Fatalf("user content not preserved byte-for-byte:\ngot:  %q\nwant: %q", string(got), before+after)
		}
		if slices.Contains(GlobalArtifacts(env.Home), rp) {
			t.Fatal("GlobalArtifacts still reports rule file after block removal")
		}
		removed, failures = a.RemoveGlobal(env, agents.ApplyOpts{})
		if len(failures) != 0 || removed != 0 {
			t.Fatalf("repeated RemoveGlobal modified file: removed=%d failures=%v", removed, failures)
		}
		got2, _ := os.ReadFile(rp)
		if string(got2) != before+after {
			t.Fatalf("repeated RemoveGlobal altered user content: %q", string(got2))
		}
	})

	t.Run("customized frontmatter preserved when managed block stripped", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		rp := RulePath(env.Home)
		if err := os.MkdirAll(filepath.Dir(rp), 0o755); err != nil {
			t.Fatal(err)
		}
		const customFM = "---\ndescription: \"Team custom OMP rules\"\nglobs: [\"**/*.go\"]\n---\n"
		if err := os.WriteFile(rp, []byte(customFM+shippedBlock), 0o644); err != nil {
			t.Fatal(err)
		}
		removed, failures := New().RemoveGlobal(env, agents.ApplyOpts{})
		if len(failures) != 0 || removed != 1 {
			t.Fatalf("RemoveGlobal: removed=%d failures=%v", removed, failures)
		}
		got, err := os.ReadFile(rp)
		if err != nil || string(got) != customFM {
			t.Fatalf("customized frontmatter not preserved: err=%v got=%q", err, string(got))
		}
	})

	preservedCases := []struct {
		name    string
		content string
	}{
		{
			name: "user content inside managed block",
			content: ruleFrontmatter +
				agents.GlobalRulesStartMarker + "\n" +
				strings.TrimRight(coreProfile.Body(), "\n") + "\n\nCustom user edit inside block.\n\n" +
				agents.GlobalRulesEndMarker + "\n",
		},
		{
			name:    "missing markers",
			content: "---\ndescription: \"mine\"\n---\n# Hand-written rule\n",
		},
		{
			name:    "start marker only",
			content: ruleFrontmatter + agents.GlobalRulesStartMarker + "\n# User notes\n",
		},
		{
			name:    "end marker only",
			content: ruleFrontmatter + "# User notes\n" + agents.GlobalRulesEndMarker + "\n",
		},
		{
			name:    "inverted markers",
			content: ruleFrontmatter + agents.GlobalRulesEndMarker + "\n" + agents.GlobalRulesStartMarker + "\n",
		},
		{
			name:    "duplicated markers",
			content: ruleFrontmatter + shippedBlock + "\n" + shippedBlock,
		},
	}
	for _, tc := range preservedCases {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := agentstest.NewEnv(t)
			env.Mode = agents.ModeGlobal
			rp := RulePath(env.Home)
			if err := os.MkdirAll(filepath.Dir(rp), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rp, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(GlobalArtifacts(env.Home), rp) {
				t.Fatalf("GlobalArtifacts must not claim %q", tc.name)
			}
			removed, failures := New().RemoveGlobal(env, agents.ApplyOpts{})
			if len(failures) != 0 || removed != 0 {
				t.Fatalf("RemoveGlobal must preserve %q: removed=%d failures=%v", tc.name, removed, failures)
			}
			got, err := os.ReadFile(rp)
			if err != nil {
				t.Fatalf("file deleted for %q: %v", tc.name, err)
			}
			if string(got) != tc.content {
				t.Fatalf("file modified for %q:\ngot:  %q\nwant: %q", tc.name, string(got), tc.content)
			}
		})
	}
}

func TestOhMyPi_RefreshOwnedFilesLifecycleAndEditProtection(t *testing.T) {
	findEntry := func(entries []agents.RefreshEntry, path string) (agents.RefreshEntry, bool) {
		for _, e := range entries {
			if e.Path == path {
				return e, true
			}
		}
		return agents.RefreshEntry{}, false
	}

	coreProfile, ok := profiles.ByName("core")
	if !ok {
		t.Fatal("core profile missing")
	}
	locProfile, ok := profiles.ByName("localization")
	if !ok {
		t.Fatal("localization profile missing")
	}
	coreBlock := agents.GlobalRulesStartMarker + "\n" +
		strings.TrimRight(coreProfile.Body(), "\n") + "\n\n" +
		agents.GlobalRulesEndMarker + "\n"

	t.Run("unmodified managed rule refreshes with manifest and pre-manifest", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		env.InstallGlobalInstructions = true
		env.BinaryVersion = "v2.0.0"
		env.InstructionsDir = filepath.Join(env.Home, ".gortex", "instructions")
		if _, err := profiles.Switch(env.InstructionsDir, "core", "v1.0.0"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
			t.Fatal(err)
		}
		a := New()
		if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
			t.Fatal(err)
		}
		rp := RulePath(env.Home)
		origBytes, err := os.ReadFile(rp)
		if err != nil {
			t.Fatal(err)
		}
		prev := &agents.GeneratedManifest{
			Version: "v1.0.0",
			Files:   map[string]string{rp: agents.GeneratedHash(origBytes)},
		}

		// Active profile now renders localization; RefreshOwnedFiles should rewrite rp.
		if _, err := profiles.Switch(env.InstructionsDir, "localization", "v2.0.0"); err != nil {
			t.Fatal(err)
		}
		listers := []agents.NamedLister{{Name: Name, Lister: a}}
		entries, next, err := agents.RefreshOwnedFiles(listers, env, prev, true)
		if err != nil {
			t.Fatalf("RefreshOwnedFiles: %v", err)
		}
		entry, found := findEntry(entries, rp)
		if !found || entry.Status != agents.RefreshRewritten {
			t.Fatalf("rule entry = %+v (found=%v), want RefreshRewritten", entry, found)
		}
		got, err := os.ReadFile(rp)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), strings.TrimSpace(locProfile.Body())) {
			t.Fatal("refreshed rule missing localization body")
		}
		if next.Files[rp] != agents.GeneratedHash(got) {
			t.Fatal("manifest hash was not updated to new rule bytes")
		}

		// Pre-manifest (prev == nil) unmodified shipped core block also refreshes.
		if err := os.WriteFile(rp, []byte(ruleFrontmatter+coreBlock), 0o644); err != nil {
			t.Fatal(err)
		}
		entries, _, err = agents.RefreshOwnedFiles(listers, env, nil, true)
		if err != nil {
			t.Fatalf("pre-manifest RefreshOwnedFiles: %v", err)
		}
		entry, found = findEntry(entries, rp)
		if !found || entry.Status != agents.RefreshRewritten {
			t.Fatalf("pre-manifest rule entry = %+v (found=%v), want RefreshRewritten", entry, found)
		}
	})

	t.Run("modified managed block is never overwritten with or without manifest", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallGlobalInstructions = true
		env.BinaryVersion = "v2.0.0"
		env.InstructionsDir = filepath.Join(env.Home, ".gortex", "instructions")
		if _, err := profiles.Switch(env.InstructionsDir, "localization", "v2.0.0"); err != nil {
			t.Fatal(err)
		}
		rp := RulePath(env.Home)
		if err := os.MkdirAll(filepath.Dir(rp), 0o755); err != nil {
			t.Fatal(err)
		}
		edited := ruleFrontmatter +
			agents.GlobalRulesStartMarker + "\n" +
			strings.TrimRight(coreProfile.Body(), "\n") + "\n\nUser edit inside markers.\n\n" +
			agents.GlobalRulesEndMarker + "\n"
		if err := os.WriteFile(rp, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		listers := []agents.NamedLister{{Name: Name, Lister: New()}}

		// Without manifest (prev == nil) -> RefreshUnrecognized, bytes untouched.
		entries, _, err := agents.RefreshOwnedFiles(listers, env, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		entry, found := findEntry(entries, rp)
		if !found || entry.Status != agents.RefreshUnrecognized {
			t.Fatalf("pre-manifest edited block = %+v (found=%v), want RefreshUnrecognized", entry, found)
		}
		got, _ := os.ReadFile(rp)
		if string(got) != edited {
			t.Fatal("RefreshOwnedFiles overwrote user edit inside markers (pre-manifest)")
		}

		// With manifest recording prior unmodified hash -> RefreshModified, bytes untouched.
		prev := &agents.GeneratedManifest{
			Version: "v1.0.0",
			Files:   map[string]string{rp: agents.GeneratedHash([]byte(ruleFrontmatter + coreBlock))},
		}
		entries, _, err = agents.RefreshOwnedFiles(listers, env, prev, true)
		if err != nil {
			t.Fatal(err)
		}
		entry, found = findEntry(entries, rp)
		if !found || entry.Status != agents.RefreshModified {
			t.Fatalf("manifest edited block = %+v (found=%v), want RefreshModified", entry, found)
		}
		got, _ = os.ReadFile(rp)
		if string(got) != edited {
			t.Fatal("RefreshOwnedFiles overwrote user edit inside markers (manifest)")
		}
	})

	t.Run("modified surrounding user content preserved across refresh", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallGlobalInstructions = true
		env.BinaryVersion = "v2.0.0"
		env.InstructionsDir = filepath.Join(env.Home, ".gortex", "instructions")
		if _, err := profiles.Switch(env.InstructionsDir, "localization", "v2.0.0"); err != nil {
			t.Fatal(err)
		}
		rp := RulePath(env.Home)
		if err := os.MkdirAll(filepath.Dir(rp), 0o755); err != nil {
			t.Fatal(err)
		}
		const before = ruleFrontmatter + "# My notes before\n"
		const after = "\n# My notes after\n"
		withSurrounding := before + coreBlock + after
		if err := os.WriteFile(rp, []byte(withSurrounding), 0o644); err != nil {
			t.Fatal(err)
		}
		listers := []agents.NamedLister{{Name: Name, Lister: New()}}

		// With manifest recording the original file without notes -> RefreshModified, untouched.
		prev := &agents.GeneratedManifest{
			Version: "v1.0.0",
			Files:   map[string]string{rp: agents.GeneratedHash([]byte(ruleFrontmatter + coreBlock))},
		}
		entries, _, err := agents.RefreshOwnedFiles(listers, env, prev, true)
		if err != nil {
			t.Fatal(err)
		}
		entry, found := findEntry(entries, rp)
		if !found || entry.Status != agents.RefreshModified {
			t.Fatalf("manifest modified surrounding = %+v (found=%v), want RefreshModified", entry, found)
		}
		got, _ := os.ReadFile(rp)
		if string(got) != withSurrounding {
			t.Fatal("manifest RefreshOwnedFiles altered file with modified surrounding content")
		}

		// Pre-manifest (prev == nil) with unmodified shipped block -> refreshes ONLY block, preserves surrounding.
		entries, _, err = agents.RefreshOwnedFiles(listers, env, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		entry, found = findEntry(entries, rp)
		if !found || entry.Status != agents.RefreshRewritten {
			t.Fatalf("pre-manifest surrounding = %+v (found=%v), want RefreshRewritten", entry, found)
		}
		got, _ = os.ReadFile(rp)
		if !strings.HasPrefix(string(got), before) || !strings.HasSuffix(string(got), after) {
			t.Fatalf("pre-manifest refresh lost surrounding user content:\n%s", string(got))
		}
		if !strings.Contains(string(got), strings.TrimSpace(locProfile.Body())) {
			t.Fatal("pre-manifest refresh did not update managed block")
		}

		// Both managed and surrounding content modified -> never overwritten.
		bothModified := before +
			agents.GlobalRulesStartMarker + "\n" +
			strings.TrimRight(coreProfile.Body(), "\n") + "\n\nEdited inside.\n\n" +
			agents.GlobalRulesEndMarker + "\n" + after
		if err := os.WriteFile(rp, []byte(bothModified), 0o644); err != nil {
			t.Fatal(err)
		}
		entries, _, err = agents.RefreshOwnedFiles(listers, env, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		entry, found = findEntry(entries, rp)
		if !found || entry.Status != agents.RefreshUnrecognized {
			t.Fatalf("both-modified pre-manifest = %+v (found=%v), want RefreshUnrecognized", entry, found)
		}
		got, _ = os.ReadFile(rp)
		if string(got) != bothModified {
			t.Fatal("RefreshOwnedFiles overwrote file with both managed and surrounding edits")
		}
	})

	t.Run("outdated manifest-tracked command and subagent refresh while user-edited copies stay kept", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		env.InstallGlobalInstructions = true
		env.BinaryVersion = "v2.0.0"
		if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
			t.Fatal(err)
		}
		a := New()
		if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
			t.Fatal(err)
		}
		cmdPath := filepath.Join(globalCommandsDir(env.Home), "gortex-explore.md")
		agentPath := subAgentPath(env.Home, SubAgentNames()[0])
		const oldCmd = "# outdated command\n"
		const editedAgent = "# user-customized subagent\n"
		if err := os.WriteFile(cmdPath, []byte(oldCmd), 0o644); err != nil {
			t.Fatal(err)
		}
		origAgent, err := os.ReadFile(agentPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(agentPath, []byte(editedAgent), 0o644); err != nil {
			t.Fatal(err)
		}
		prev := &agents.GeneratedManifest{
			Version: "v1.0.0",
			Files: map[string]string{
				cmdPath:   agents.GeneratedHash([]byte(oldCmd)),
				agentPath: agents.GeneratedHash(origAgent),
			},
		}
		listers := []agents.NamedLister{{Name: Name, Lister: a}}
		entries, _, err := agents.RefreshOwnedFiles(listers, env, prev, true)
		if err != nil {
			t.Fatal(err)
		}
		if e, ok := findEntry(entries, cmdPath); !ok || e.Status != agents.RefreshRewritten {
			t.Fatalf("command refresh = %+v (ok=%v), want RefreshRewritten", e, ok)
		}
		if e, ok := findEntry(entries, agentPath); !ok || e.Status != agents.RefreshModified {
			t.Fatalf("edited subagent refresh = %+v (ok=%v), want RefreshModified", e, ok)
		}
		if got, _ := os.ReadFile(agentPath); string(got) != editedAgent {
			t.Fatal("RefreshOwnedFiles overwrote user-edited subagent")
		}
	})
}

func TestOhMyPi_ProjectSkillsSkipInvalidDirNames(t *testing.T) {
	root := t.TempDir()
	env := agents.Env{
		Root: root,
		Mode: agents.ModeProject,
		GeneratedSkills: []agents.GeneratedSkill{
			{DirName: "gortex-valid", Content: "# valid\n"},
			{DirName: "../escape", Content: "# bad\n"},
			{DirName: "nested/path", Content: "# bad\n"},
			{DirName: "", Content: "# bad\n"},
		},
	}

	plan, err := New().Plan(env)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	wantValid := filepath.Join(root, ".omp", "skills", "gortex-valid", "SKILL.md")
	var sawValid bool
	for _, a := range plan.Files {
		if a.Path == wantValid {
			sawValid = true
		}
		if strings.Contains(a.Path, "escape") || strings.Contains(a.Path, "nested") {
			t.Fatalf("Plan included invalid skill path: %s", a.Path)
		}
	}
	if !sawValid {
		t.Fatalf("Plan omitted valid skill %s", wantValid)
	}

	var stderr bytes.Buffer
	env.Stderr = &stderr
	if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := os.Stat(wantValid); err != nil {
		t.Fatalf("Apply did not write valid skill %s: %v", wantValid, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".omp", "escape", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("Apply wrote path-traversal skill (stat err=%v)", err)
	}
	if !strings.Contains(stderr.String(), "skipped invalid directory name") {
		t.Errorf("expected invalid dir warning on stderr, got:\n%s", stderr.String())
	}
}

func TestOhMyPi_GlobalMCPPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes are not enforced on Windows")
	}

	t.Run("fresh install creates private mcp.json", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
			t.Fatalf("apply: %v", err)
		}
		info, err := os.Stat(GlobalMCPPath(env.Home))
		if err != nil {
			t.Fatalf("stat global mcp: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("fresh global mcp.json mode = %04o, want 0600", got)
		}
	})

	for _, wantMode := range []os.FileMode{0o600, 0o640} {
		t.Run(fmt.Sprintf("preserves %04o across install and removal", wantMode), func(t *testing.T) {
			env, _ := agentstest.NewEnv(t)
			env.Mode = agents.ModeGlobal
			mcpPath := GlobalMCPPath(env.Home)
			if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
				t.Fatal(err)
			}
			const seed = `{"mcpServers":{"secret":{"command":"other","env":{"TOKEN":"abc"}}}}`
			if err := os.WriteFile(mcpPath, []byte(seed), wantMode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(mcpPath, wantMode); err != nil {
				t.Fatal(err)
			}

			a := New()
			if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
				t.Fatalf("apply: %v", err)
			}
			info, err := os.Stat(mcpPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != wantMode {
				t.Fatalf("after Apply mode = %04o, want %04o", got, wantMode)
			}

			removed, failures := a.RemoveGlobal(env, agents.ApplyOpts{})
			if len(failures) != 0 || removed == 0 {
				t.Fatalf("RemoveGlobal: removed=%d failures=%v", removed, failures)
			}
			info, err = os.Stat(mcpPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != wantMode {
				t.Fatalf("after RemoveGlobal mode = %04o, want %04o", got, wantMode)
			}
		})
	}

	t.Run("malformed private mcp.json writes private backup and replacement", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		mcpPath := GlobalMCPPath(env.Home)
		if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mcpPath, []byte("{broken token=secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(mcpPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if info, err := os.Stat(mcpPath); err != nil {
			t.Fatalf("stat replacement mcp.json: %v", err)
		} else if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("replacement mcp.json mode = %04o, want 0600", got)
		}
		if info, err := os.Stat(mcpPath + ".bak"); err != nil {
			t.Fatalf("stat backup mcp.json.bak: %v", err)
		} else if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("backup mcp.json.bak mode = %04o, want 0600", got)
		}
	})
}

func TestOhMyPi_ExtensionOwnershipOnReinstallAndUninstall(t *testing.T) {
	isolateManifest := func(t *testing.T) string {
		t.Helper()
		manifestPath := filepath.Join(t.TempDir(), agents.GeneratedManifestFileName)
		prev := generatedManifestPath
		generatedManifestPath = func() string { return manifestPath }
		t.Cleanup(func() { generatedManifestPath = prev })
		return manifestPath
	}

	t.Run("custom extension even with quoted agent flag is preserved on reinstall and uninstall", func(t *testing.T) {
		isolateManifest(t)
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		extPath := ExtensionPath(env.Home)
		if err := os.MkdirAll(filepath.Dir(extPath), 0o755); err != nil {
			t.Fatal(err)
		}
		// Deliberately includes the quoted "--agent=oh-my-pi" flag to verify
		// ownership is never inferred from a quoted flag alone.
		const customExt = "// User-written extension\nconst note = \"--agent=oh-my-pi\";\nexport default function myExt() {}\n"
		if err := os.WriteFile(extPath, []byte(customExt), 0o644); err != nil {
			t.Fatal(err)
		}

		var stderr bytes.Buffer
		env.Stderr = &stderr
		a := New()
		res, err := a.Apply(env, agents.ApplyOpts{})
		if err != nil {
			t.Fatalf("reinstall apply: %v", err)
		}
		var sawSkip bool
		for _, act := range res.Files {
			if act.Path == extPath && act.Action == agents.ActionSkip && act.Reason == "customized" {
				sawSkip = true
			}
		}
		if !sawSkip {
			t.Fatalf("expected ActionSkip(customized) for custom extension, got %+v", res.Files)
		}
		if !strings.Contains(stderr.String(), "modified or not a Gortex-shipped extension") {
			t.Errorf("expected keep warning on stderr, got:\n%s", stderr.String())
		}
		if got, err := os.ReadFile(extPath); err != nil || string(got) != customExt {
			t.Fatalf("reinstall overwrote custom extension (err=%v):\n%s", err, string(got))
		}
		if slices.Contains(GlobalArtifacts(env.Home), extPath) {
			t.Fatal("GlobalArtifacts must not claim custom extension")
		}
		if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
			t.Fatalf("RemoveGlobal failures: %v", failures)
		}
		if got, err := os.ReadFile(extPath); err != nil || string(got) != customExt {
			t.Fatalf("RemoveGlobal deleted or altered custom extension (err=%v):\n%s", err, string(got))
		}
	})

	t.Run("edited generated extension is preserved on reinstall and uninstall", func(t *testing.T) {
		manifestPath := isolateManifest(t)
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		env.HookCommand = "/usr/local/bin/gortex hook"
		env.HookMode = "deny"
		if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
			t.Fatal(err)
		}
		a := New()
		if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
			t.Fatalf("initial apply: %v", err)
		}
		extPath := ExtensionPath(env.Home)
		orig, err := os.ReadFile(extPath)
		if err != nil {
			t.Fatal(err)
		}
		// Record the original shipped hash in the manifest so we test both
		// template and manifest checks failing closed after user edits.
		if err := agents.SaveGeneratedManifest(manifestPath, &agents.GeneratedManifest{
			Version: "v1.0.0",
			Files:   map[string]string{extPath: agents.GeneratedHash(orig)},
		}); err != nil {
			t.Fatal(err)
		}
		edited := string(orig) + "\n// user custom edit\n"
		if err := os.WriteFile(extPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}

		// Reinstall with a different mode must keep the edited extension.
		env.HookMode = "enrich"
		res, err := a.Apply(env, agents.ApplyOpts{})
		if err != nil {
			t.Fatalf("reinstall apply: %v", err)
		}
		var sawSkip bool
		for _, act := range res.Files {
			if act.Path == extPath && act.Action == agents.ActionSkip && act.Reason == "customized" {
				sawSkip = true
			}
		}
		if !sawSkip {
			t.Fatalf("expected ActionSkip(customized) for edited extension, got %+v", res.Files)
		}
		if got, err := os.ReadFile(extPath); err != nil || string(got) != edited {
			t.Fatalf("reinstall overwrote edited extension (err=%v)", err)
		}
		if slices.Contains(GlobalArtifacts(env.Home), extPath) {
			t.Fatal("GlobalArtifacts must not claim edited generated extension")
		}
		if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
			t.Fatalf("RemoveGlobal failures: %v", failures)
		}
		if got, err := os.ReadFile(extPath); err != nil || string(got) != edited {
			t.Fatalf("RemoveGlobal deleted or altered edited extension (err=%v)", err)
		}
	})

	t.Run("unchanged shipped extension is replaced on reinstall and removed on uninstall", func(t *testing.T) {
		isolateManifest(t)
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		env.HookCommand = "/usr/local/bin/gortex hook"
		env.HookMode = "deny"
		if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
			t.Fatal(err)
		}
		a := New()
		if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
			t.Fatalf("initial apply: %v", err)
		}
		extPath := ExtensionPath(env.Home)

		// Reinstall with a new hook mode replaces the unmodified shipped extension.
		env.HookMode = "enrich"
		res, err := a.Apply(env, agents.ApplyOpts{})
		if err != nil {
			t.Fatalf("reinstall apply: %v", err)
		}
		var sawMerge bool
		for _, act := range res.Files {
			if act.Path == extPath && act.Action == agents.ActionMerge {
				sawMerge = true
			}
		}
		if !sawMerge {
			t.Fatalf("expected ActionMerge for unchanged shipped extension, got %+v", res.Files)
		}
		got, err := os.ReadFile(extPath)
		if err != nil || !strings.Contains(string(got), `"--mode=enrich"`) {
			t.Fatalf("reinstall did not update unchanged shipped extension (err=%v)", err)
		}
		if !slices.Contains(GlobalArtifacts(env.Home), extPath) {
			t.Fatal("GlobalArtifacts missing unchanged shipped extension")
		}
		if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
			t.Fatalf("RemoveGlobal failures: %v", failures)
		}
		if _, err := os.Stat(extPath); !os.IsNotExist(err) {
			t.Fatalf("RemoveGlobal did not delete unchanged shipped extension (stat err=%v)", err)
		}
	})

	t.Run("manifest-recorded legacy extension is replaced on reinstall and removed on uninstall", func(t *testing.T) {
		manifestPath := isolateManifest(t)
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		env.HookCommand = "/usr/local/bin/gortex hook"
		extPath := ExtensionPath(env.Home)
		if err := os.MkdirAll(filepath.Dir(extPath), 0o755); err != nil {
			t.Fatal(err)
		}
		const legacyShipped = "// previous release shipped extension\nexport default function legacy() {}\n"
		if err := os.WriteFile(extPath, []byte(legacyShipped), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := agents.SaveGeneratedManifest(manifestPath, &agents.GeneratedManifest{
			Version: "v0.64.0",
			Files:   map[string]string{extPath: agents.GeneratedHash([]byte(legacyShipped))},
		}); err != nil {
			t.Fatal(err)
		}

		a := New()
		if !slices.Contains(GlobalArtifacts(env.Home), extPath) {
			t.Fatal("GlobalArtifacts missing manifest-recorded extension")
		}
		res, err := a.Apply(env, agents.ApplyOpts{})
		if err != nil {
			t.Fatalf("reinstall apply: %v", err)
		}
		var sawMerge bool
		for _, act := range res.Files {
			if act.Path == extPath && act.Action == agents.ActionMerge {
				sawMerge = true
			}
		}
		if !sawMerge {
			t.Fatalf("expected ActionMerge for manifest-recorded extension, got %+v", res.Files)
		}

		// Re-seed legacy bytes matching manifest and confirm RemoveGlobal deletes it.
		if err := os.WriteFile(extPath, []byte(legacyShipped), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
			t.Fatalf("RemoveGlobal failures: %v", failures)
		}
		if _, err := os.Stat(extPath); !os.IsNotExist(err) {
			t.Fatalf("RemoveGlobal did not delete manifest-recorded extension (stat err=%v)", err)
		}
	})

	t.Run("symlinked extension preserved across force apply and uninstall, while force replaces customized regular file", func(t *testing.T) {
		isolateManifest(t)
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		extPath := ExtensionPath(env.Home)
		if err := os.MkdirAll(filepath.Dir(extPath), 0o755); err != nil {
			t.Fatal(err)
		}

		// Force replaces a customized regular file (and DryRun reports ActionWouldMerge without writing).
		const customExt = "// custom regular extension\n"
		if err := os.WriteFile(extPath, []byte(customExt), 0o644); err != nil {
			t.Fatal(err)
		}
		a := New()
		dryRes, err := a.Apply(env, agents.ApplyOpts{Force: true, DryRun: true})
		if err != nil {
			t.Fatalf("dry-run force apply: %v", err)
		}
		var sawWouldMerge bool
		for _, act := range dryRes.Files {
			if act.Path == extPath && act.Action == agents.ActionWouldMerge {
				sawWouldMerge = true
			}
		}
		if !sawWouldMerge {
			t.Fatalf("expected ActionWouldMerge on DryRun+Force, got %+v", dryRes.Files)
		}
		if got, _ := os.ReadFile(extPath); string(got) != customExt {
			t.Fatal("DryRun modified custom extension")
		}
		if _, err := a.Apply(env, agents.ApplyOpts{Force: true}); err != nil {
			t.Fatalf("force apply: %v", err)
		}
		if got, err := os.ReadFile(extPath); err != nil || !isOwnedExtension(extPath, got) {
			t.Fatalf("Force apply did not replace customized regular extension (err=%v)", err)
		}

		// Symlinked extension (e.g. dotfiles) is never replaced even with Force, and never removed.
		target := filepath.Join(t.TempDir(), "dotfiles-gortex.ts")
		if err := os.WriteFile(target, []byte(renderExtension(env)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(extPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, extPath); err == nil {
			if _, err := a.Apply(env, agents.ApplyOpts{Force: true}); err != nil {
				t.Fatalf("force apply on symlink: %v", err)
			}
			if info, err := os.Lstat(extPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("Force apply replaced symlinked extension (err=%v, info=%v)", err, info)
			}
			if slices.Contains(GlobalArtifacts(env.Home), extPath) {
				t.Fatal("GlobalArtifacts must not claim symlinked extension")
			}
			if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
				t.Fatalf("RemoveGlobal on symlink: %v", failures)
			}
			if info, err := os.Lstat(extPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("RemoveGlobal removed symlinked extension (err=%v, info=%v)", err, info)
			}
		}
	})
}
