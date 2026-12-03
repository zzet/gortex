package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/claudecode"
	"github.com/zzet/gortex/internal/agents/codex"
	"github.com/zzet/gortex/internal/agents/ohmypi"
	"github.com/zzet/gortex/internal/agents/opencode"
	"github.com/zzet/gortex/internal/profiles"
	"github.com/zzet/gortex/internal/testenv"
)

// sandboxInstructionsEnv points the profile dir (XDG_DATA_HOME) and the
// home dir at temp dirs, and neutralises the profile env override so
// on-disk state decides. The home has to be isolated the cross-platform
// way: runInstructionsSwitch hands os.UserHomeDir() to SyncGlobalSkills,
// which prunes shipped skills out of <home>/.claude/skills — against the
// developer's real profile on Windows, where a HOME-only override is a
// no-op.
func sandboxInstructionsEnv(t *testing.T) (home, dataDir string) {
	t.Helper()
	d := testenv.Sandbox(t)
	t.Setenv(profiles.ActiveEnv, "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("PI_CONFIG_DIR", "")
	t.Setenv("OMP_PROFILE", "")
	t.Setenv("PI_PROFILE", "")
	return d.Home, d.Data
}

func captureCmd() (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	cmd := &cobra.Command{}
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(errOut)
	return cmd, out, errOut
}

// installedSkillIDs lists the skill directories under root that still
// hold a SKILL.md — what a host would actually load, as opposed to what
// directories happen to exist.
func installedSkillIDs(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read dir %s: %v", root, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, e.Name(), "SKILL.md")); err == nil {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// TestInstructionsSwitchReshapesEverySkillHost is the regression guard
// for the bug this wiring closes: `instructions switch` used to prune
// only ~/.claude/skills, so a user who picked a three-skill profile kept
// the full twenty-one-playbook surface on every other host they had
// installed — the profile was a lie everywhere but Claude Code.
//
// The sandbox seeds three hosts by running each adapter's own sync with
// a nil subset (the install path), so the seeded bytes are exactly what
// that host ships and the prune decision is exercised for real rather
// than against a fixture.
func TestInstructionsSwitchReshapesEverySkillHost(t *testing.T) {
	home, _ := sandboxInstructionsEnv(t)
	// Both of these relocate a host's config root when exported, and the
	// sandbox home reads as the machine's real home, so a developer's own
	// value would redirect the prune outside the sandbox.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("COPILOT_HOME", "")

	claudeRoot := filepath.Join(home, ".claude", "skills")
	codexRoot := filepath.Join(home, ".agents", "skills")
	opencodeRoot := filepath.Join(home, ".config", "opencode", "skills")
	ompRoot := filepath.Join(home, ".omp", "agent", "skills")

	// Seed each host's full pack. The newer adapters no-op unless
	// their root already exists — a switch must never install a host —
	// so the directory is created first, exactly as `gortex install`
	// would have left it.
	for _, root := range []string{codexRoot, opencodeRoot, ompRoot} {
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, seed := range []struct {
		name string
		sync func(w *bytes.Buffer, home string) error
	}{
		{"claude code", func(w *bytes.Buffer, home string) error {
			_, err := claudecode.SyncGlobalSkills(w, home, nil, agents.ApplyOpts{})
			return err
		}},
		{"codex", func(w *bytes.Buffer, home string) error {
			_, err := codex.SyncSkills(w, home, nil, agents.ApplyOpts{})
			return err
		}},
		{"opencode", func(w *bytes.Buffer, home string) error {
			_, err := opencode.SyncSkills(w, home, nil, agents.ApplyOpts{})
			return err
		}},
		{"oh-my-pi", func(w *bytes.Buffer, home string) error {
			_, err := ohmypi.SyncSkills(w, home, nil, agents.ApplyOpts{})
			return err
		}},
	} {
		if err := seed.sync(&bytes.Buffer{}, home); err != nil {
			t.Fatalf("seed %s: %v", seed.name, err)
		}
	}

	full := installedSkillIDs(t, claudeRoot)
	if len(full) < 4 {
		t.Fatalf("seeded pack is %v — too small for a subset to prove anything", full)
	}
	for _, root := range []string{codexRoot, opencodeRoot, ompRoot} {
		if got := installedSkillIDs(t, root); len(got) != len(full) {
			t.Fatalf("%s seeded with %d skills, want the full pack (%d)", root, len(got), len(full))
		}
	}

	// One playbook the user rewrote, outside the target profile. It must
	// survive on every host: enforcing a profile is worth deleting files
	// Gortex wrote, never a file the user did.
	const mine = "---\nname: gortex-rename\ndescription: mine\n---\nmy own steps\n"
	for _, root := range []string{claudeRoot, codexRoot, opencodeRoot, ompRoot} {
		if err := os.WriteFile(filepath.Join(root, "gortex-rename", "SKILL.md"), []byte(mine), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cmd, out, _ := captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"localization"}); err != nil {
		t.Fatalf("switch: %v", err)
	}

	loc, _ := profiles.ByName("localization")
	if loc.Skills == nil {
		t.Fatal("the localization profile no longer carries a skills subset — this test proves nothing")
	}
	want := append([]string(nil), loc.Skills...)
	want = append(want, "gortex-rename") // kept: customised
	sort.Strings(want)

	for _, root := range []string{claudeRoot, codexRoot, opencodeRoot, ompRoot} {
		if got := installedSkillIDs(t, root); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s holds %v after the switch, want %v", root, got, want)
		}
		path := filepath.Join(root, "gortex-rename", "SKILL.md")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s: customised skill was deleted to satisfy a profile: %v", path, err)
			continue
		}
		if string(data) != mine {
			t.Errorf("%s: customised skill was rewritten:\n%s", path, data)
		}
	}

	if !strings.Contains(out.String(), "Skills reconciled") {
		t.Errorf("switch must report the reconciliation, got:\n%s", out.String())
	}

	// Switching back must restore the full pack on every host. A profile
	// that can only ever shrink the surface would make `localization` a
	// one-way door, and the user's customised playbook still has to
	// survive the return trip.
	cmd, _, _ = captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"core"}); err != nil {
		t.Fatalf("switch back: %v", err)
	}
	for _, root := range []string{claudeRoot, codexRoot, opencodeRoot, ompRoot} {
		if got := installedSkillIDs(t, root); strings.Join(got, ",") != strings.Join(full, ",") {
			t.Errorf("%s holds %v after switching back to core, want the full pack %v", root, got, full)
		}
		if got, err := os.ReadFile(filepath.Join(root, "gortex-rename", "SKILL.md")); err != nil || string(got) != mine {
			t.Errorf("%s: customised skill did not survive the round trip (err=%v)", root, err)
		}
	}
}

// TestInstructionsSwitchLeavesUninstalledHostsAlone: most machines run
// one or two of the supported hosts. A switch must not materialise a
// Codex / OpenCode / Copilot skills tree the user never asked for, and
// must not error because those trees are absent.
func TestInstructionsSwitchLeavesUninstalledHostsAlone(t *testing.T) {
	home, _ := sandboxInstructionsEnv(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("COPILOT_HOME", "")

	cmd, _, _ := captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"localization"}); err != nil {
		t.Fatalf("switch: %v", err)
	}
	for _, root := range []string{
		filepath.Join(home, ".agents", "skills"),
		filepath.Join(home, ".config", "opencode", "skills"),
		filepath.Join(home, ".copilot", "skills"),
		filepath.Join(home, ".omp", "agent", "skills"),
	} {
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Errorf("switch created %s on a machine with no such host (stat err = %v)", root, err)
		}
	}
}

func TestInstructionsSwitchListShowRegen(t *testing.T) {
	_, _ = sandboxInstructionsEnv(t)
	dir := profiles.DefaultDir()

	// switch → files land, state recorded, caveat printed.
	cmd, out, _ := captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"localization"}); err != nil {
		t.Fatalf("switch: %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "NEW sessions only") {
		t.Errorf("switch output must state the next-session caveat, got:\n%s", text)
	}
	if !strings.Contains(text, "gortex install") {
		t.Errorf("switch on an uninstalled machine should nudge toward `gortex install`, got:\n%s", text)
	}
	active, err := os.ReadFile(filepath.Join(dir, profiles.ActiveFileName))
	if err != nil {
		t.Fatalf("active.md missing after switch: %v", err)
	}
	loc, _ := profiles.ByName("localization")
	if string(active) != loc.Body() {
		t.Error("active.md is not the switched profile body")
	}

	// list → active marker on the switched profile.
	cmd, out, _ = captureCmd()
	if err := runInstructionsList(cmd, nil); err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out.String(), "* localization") {
		t.Errorf("list must mark the active profile, got:\n%s", out.String())
	}

	// show → exact body on stdout.
	cmd, out, _ = captureCmd()
	if err := runInstructionsShow(cmd, []string{"core"}); err != nil {
		t.Fatalf("show: %v", err)
	}
	core, _ := profiles.ByName("core")
	if out.String() != core.Body() {
		t.Error("show did not print the exact profile body")
	}
	if err := runInstructionsShow(cmd, []string{"nope"}); err == nil {
		t.Error("show of an unknown profile must error")
	}

	// regen → keeps the active selection.
	cmd, out, _ = captureCmd()
	if err := runInstructionsRegen(cmd, nil); err != nil {
		t.Fatalf("regen: %v", err)
	}
	if !strings.Contains(out.String(), "active: localization") {
		t.Errorf("regen must preserve the active selection, got:\n%s", out.String())
	}
}

func TestInstructionsSwitchRefreshesOhMyPiRule(t *testing.T) {
	home, _ := sandboxInstructionsEnv(t)

	// When OMP is not installed, switching profiles must not create rules/gortex.md.
	cmd, _, _ := captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"localization"}); err != nil {
		t.Fatalf("switch without omp: %v", err)
	}
	rulePath := ohmypi.RulePath(home)
	if _, err := os.Stat(rulePath); !os.IsNotExist(err) {
		t.Fatalf("switch created %s on uninstalled OMP host (err=%v)", rulePath, err)
	}

	// Install OMP global rules and append a user note outside the Gortex markers.
	if err := os.MkdirAll(filepath.Join(home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := agents.Env{
		Home:                      home,
		Mode:                      agents.ModeGlobal,
		InstallGlobalInstructions: true,
		InstructionsDir:           profiles.DefaultDir(),
	}
	if _, err := ohmypi.New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("ohmypi apply: %v", err)
	}
	const userNote = "\n## Custom OMP Note\nPreserved across switches.\n"
	orig, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rulePath, append(orig, []byte(userNote)...), 0o644); err != nil {
		t.Fatal(err)
	}

	// Switch to core and verify the marked block refreshes while keeping frontmatter + user note.
	cmd, out, _ := captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"core"}); err != nil {
		t.Fatalf("switch to core: %v", err)
	}
	if !strings.Contains(out.String(), rulePath) {
		t.Errorf("expected switch output to report refreshing %s, got:\n%s", rulePath, out.String())
	}
	gotCore, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatal(err)
	}
	coreProfile, _ := profiles.ByName("core")
	if !strings.HasPrefix(string(gotCore), "---\n") {
		t.Fatalf("OMP rule frontmatter lost after switch:\n%s", string(gotCore))
	}
	if !strings.Contains(string(gotCore), strings.TrimSpace(coreProfile.Body())) {
		t.Fatalf("OMP rule missing core profile body after switch:\n%s", string(gotCore))
	}
	if !strings.Contains(string(gotCore), userNote) {
		t.Fatalf("OMP rule lost user note outside markers:\n%s", string(gotCore))
	}

	// Switch to localization and verify the block updates again.
	cmd, _, _ = captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"localization"}); err != nil {
		t.Fatalf("switch to localization: %v", err)
	}
	gotLoc, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatal(err)
	}
	locProfile, _ := profiles.ByName("localization")
	if !strings.Contains(string(gotLoc), strings.TrimSpace(locProfile.Body())) {
		t.Fatalf("OMP rule missing localization profile body after switch:\n%s", string(gotLoc))
	}
	if !strings.Contains(string(gotLoc), userNote) {
		t.Fatalf("OMP rule lost user note on second switch:\n%s", string(gotLoc))
	}
}

func TestInstructionsSwitchSyncsOhMyPiManifestForUpgrade(t *testing.T) {
	home, _ := sandboxInstructionsEnv(t)

	if err := os.MkdirAll(filepath.Join(home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := profiles.DefaultDir()
	if _, err := profiles.Switch(dir, "core", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	env := agents.Env{
		Home:                      home,
		Mode:                      agents.ModeGlobal,
		InstallHooks:              true,
		InstallGlobalInstructions: true,
		InstructionsDir:           dir,
		BinaryVersion:             "v2.0.0",
	}
	if _, err := ohmypi.New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("ohmypi apply: %v", err)
	}
	if err := recordAgentFiles(env); err != nil {
		t.Fatalf("recordAgentFiles: %v", err)
	}

	// Switch profile on an unmodified install: manifest hash must sync so the
	// next upgrade refresh does not misclassify rules/gortex.md as RefreshModified.
	cmd, _, _ := captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"localization"}); err != nil {
		t.Fatalf("switch to localization: %v", err)
	}
	manifest, err := loadAgentManifest(agentRefreshManifestPath())
	if err != nil || manifest == nil {
		t.Fatalf("loadAgentManifest: m=%v err=%v", manifest, err)
	}
	entries, _, err := agents.RefreshOwnedFiles(ownedFileListers(), env, manifest, true)
	if err != nil {
		t.Fatalf("RefreshOwnedFiles after switch: %v", err)
	}
	rulePath := ohmypi.RulePath(home)
	var ruleStatus agents.RefreshStatus
	for _, e := range entries {
		if e.Path == rulePath {
			ruleStatus = e.Status
		}
	}
	if ruleStatus != agents.RefreshCurrent {
		t.Fatalf("after profile switch, RefreshOwnedFiles reported %q, want %q", ruleStatus, agents.RefreshCurrent)
	}

	// Simulate an upgrade shipping a different active body: because manifest
	// stayed in sync, RefreshOwnedFiles rewrites cleanly.
	if _, err := profiles.Switch(dir, "full", "v2.0.0"); err != nil {
		t.Fatal(err)
	}
	entries, _, err = agents.RefreshOwnedFiles(ownedFileListers(), env, manifest, true)
	if err != nil {
		t.Fatalf("RefreshOwnedFiles upgrade after switch: %v", err)
	}
	ruleStatus = ""
	for _, e := range entries {
		if e.Path == rulePath {
			ruleStatus = e.Status
		}
	}
	if ruleStatus != agents.RefreshRewritten {
		t.Fatalf("upgrade after profile switch reported %q, want %q", ruleStatus, agents.RefreshRewritten)
	}

	// If the user edits rules/gortex.md before switching, switching must NOT
	// launder the manifest hash: subsequent upgrade still reports RefreshModified.
	if err := recordAgentFiles(env); err != nil {
		t.Fatal(err)
	}
	orig, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatal(err)
	}
	const userNote = "\n## Personal note\n"
	if err := os.WriteFile(rulePath, append(orig, []byte(userNote)...), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd, _, _ = captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"core"}); err != nil {
		t.Fatalf("switch with user note: %v", err)
	}
	manifest, err = loadAgentManifest(agentRefreshManifestPath())
	if err != nil || manifest == nil {
		t.Fatalf("loadAgentManifest: %v", err)
	}
	if _, err := profiles.Switch(dir, "localization", "v2.1.0"); err != nil {
		t.Fatal(err)
	}
	entries, _, err = agents.RefreshOwnedFiles(ownedFileListers(), env, manifest, true)
	if err != nil {
		t.Fatalf("RefreshOwnedFiles on user-modified rule: %v", err)
	}
	ruleStatus = ""
	for _, e := range entries {
		if e.Path == rulePath {
			ruleStatus = e.Status
		}
	}
	if ruleStatus != agents.RefreshModified {
		t.Fatalf("user-modified rule after switch reported %q, want %q", ruleStatus, agents.RefreshModified)
	}
	got, _ := os.ReadFile(rulePath)
	if !strings.Contains(string(got), userNote) {
		t.Fatal("user note was lost after switch + upgrade")
	}

	// Editing INSIDE the managed block or having malformed markers must be
	// preserved untouched by instructions switch.
	editedInside := strings.Replace(string(orig), agents.GlobalRulesEndMarker,
		"\nUser edit inside markers.\n\n"+agents.GlobalRulesEndMarker, 1)
	if err := os.WriteFile(rulePath, []byte(editedInside), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd, _, errOut := captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"full"}); err != nil {
		t.Fatalf("switch with edited managed block: %v", err)
	}
	if !strings.Contains(errOut.String(), "preserved customized OMP rule file") {
		t.Fatalf("expected customized-rule warning on stderr, got:\n%s", errOut.String())
	}
	if afterEdit, _ := os.ReadFile(rulePath); string(afterEdit) != editedInside {
		t.Fatal("instructions switch overwrote user edit inside managed block")
	}

	const malformed = "---\ndescription: \"broken\"\n---\n" + agents.GlobalRulesStartMarker + "\n# incomplete\n"
	if err := os.WriteFile(rulePath, []byte(malformed), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd, _, errOut = captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"core"}); err != nil {
		t.Fatalf("switch with malformed markers: %v", err)
	}
	if !strings.Contains(errOut.String(), "preserved customized OMP rule file") {
		t.Fatalf("expected malformed-rule warning on stderr, got:\n%s", errOut.String())
	}
	if afterMalformed, _ := os.ReadFile(rulePath); string(afterMalformed) != malformed {
		t.Fatal("instructions switch altered malformed OMP rule file")
	}
}

func TestOhMyPiInstallAndSwitchRespectAgentFileLock(t *testing.T) {
	home, _ := sandboxInstructionsEnv(t)

	if err := os.MkdirAll(filepath.Join(home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := profiles.DefaultDir()
	if _, err := profiles.Switch(dir, "core", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	env := agents.Env{
		Home:                      home,
		Mode:                      agents.ModeGlobal,
		InstallGlobalInstructions: true,
		InstructionsDir:           dir,
	}
	if _, err := ohmypi.New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	rulePath := ohmypi.RulePath(home)
	before, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatal(err)
	}

	// Hold the real agent-files lock and verify instructions switch fails closed.
	unlock, locked := lockAgentFiles(agentRefreshManifestPath(), false)
	if !locked {
		t.Fatal("failed to acquire agent-files lock")
	}
	cmd, _, _ := captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"localization"}); err == nil || !strings.Contains(err.Error(), "busy") {
		unlock()
		t.Fatalf("runInstructionsSwitch bypassed held lock: %v", err)
	}
	afterSwitch, _ := os.ReadFile(rulePath)
	if string(afterSwitch) != string(before) {
		unlock()
		t.Fatal("runInstructionsSwitch modified OMP rule while lock was held")
	}

	// Verify uninstall --global also fails closed while the agent-files lock is held.
	origUninstallGlobal, origUninstallYes := uninstallGlobal, uninstallYes
	t.Cleanup(func() {
		uninstallGlobal, uninstallYes = origUninstallGlobal, origUninstallYes
	})
	uninstallGlobal = true
	uninstallYes = true
	cmd, _, _ = captureCmd()
	if err := runUninstall(cmd, nil); err == nil || !strings.Contains(err.Error(), "busy") {
		unlock()
		t.Fatalf("runUninstall --global bypassed held lock: %v", err)
	}
	if afterUninstall, _ := os.ReadFile(rulePath); string(afterUninstall) != string(before) {
		unlock()
		t.Fatal("runUninstall modified OMP rule while lock was held")
	}
	unlock()

	// When the agent-files lock cannot be acquired during install, install must
	// skip writing OMP global instructions and emit a warning.
	home2, _ := sandboxInstructionsEnv(t)
	if err := os.MkdirAll(filepath.Join(home2, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Block creation of the manifest lock directory with a regular file so
	// lockAgentFiles(..., true) returns ok=false immediately without waiting.
	lockDir := filepath.Dir(agentRefreshManifestPath())
	if err := os.RemoveAll(lockDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(lockDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockDir, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	origAgents, origYes, origDryRun, origClaudeMd, origNoHooks := installAgents, installYes, installDryRun, installClaudeMd, installNoHooks
	t.Cleanup(func() {
		installAgents, installYes, installDryRun, installClaudeMd, installNoHooks = origAgents, origYes, origDryRun, origClaudeMd, origNoHooks
	})
	installAgents = ohmypi.Name
	installYes = true
	installDryRun = false
	installClaudeMd = true
	installNoHooks = true

	cmd, _, errOut := captureCmd()
	_ = runInstall(cmd, nil)
	if !strings.Contains(errOut.String(), "could not lock agent files; retry to install Oh My Pi instructions") {
		t.Fatalf("expected OMP lock warning on stderr, got:\n%s", errOut.String())
	}
	if _, err := os.Stat(ohmypi.RulePath(home2)); !os.IsNotExist(err) {
		t.Fatalf("install wrote OMP rule file without holding agent-files lock (stat err=%v)", err)
	}
}

func TestInstructionsRegenSyncsOhMyPiRuleAndPreservesEdits(t *testing.T) {
	home, _ := sandboxInstructionsEnv(t)
	if err := os.MkdirAll(filepath.Join(home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := profiles.DefaultDir()
	if _, err := profiles.Switch(dir, "localization", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	env := agents.Env{
		Home:                      home,
		Mode:                      agents.ModeGlobal,
		InstallGlobalInstructions: true,
		InstructionsDir:           dir,
	}
	if _, err := ohmypi.New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	rulePath := ohmypi.RulePath(home)

	// Simulate an older shipped profile body in rules/gortex.md whose hash is recorded in the manifest.
	if _, err := profiles.Switch(dir, "core", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	beforeRegen, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := agentRefreshManifestPath()
	if err := agents.SaveGeneratedManifest(manifestPath, &agents.GeneratedManifest{
		Version: "v1.0.0",
		Files:   map[string]string{rulePath: agents.GeneratedHash(beforeRegen)},
	}); err != nil {
		t.Fatal(err)
	}

	// Hold the lock and verify regen fails closed without touching rules/gortex.md.
	unlock, locked := lockAgentFiles(manifestPath, false)
	if !locked {
		t.Fatal("failed to acquire agent-files lock")
	}
	cmd, _, _ := captureCmd()
	if err := runInstructionsRegen(cmd, nil); err == nil || !strings.Contains(err.Error(), "busy") {
		unlock()
		t.Fatalf("runInstructionsRegen bypassed held lock: %v", err)
	}
	unlock()

	// Release the lock: regen should refresh rules/gortex.md to core and sync the manifest hash.
	cmd, out, errOut := captureCmd()
	if err := runInstructionsRegen(cmd, nil); err != nil {
		t.Fatalf("runInstructionsRegen: %v", err)
	}
	if !strings.Contains(out.String(), "Refreshed the managed Oh My Pi rule block") {
		t.Errorf("expected OMP refresh notice, got stdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
	}
	afterRegen, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatal(err)
	}
	coreProfile, _ := profiles.ByName("core")
	if !strings.Contains(string(afterRegen), strings.TrimSpace(coreProfile.Body())) {
		t.Fatalf("OMP rule was not refreshed to core body:\n%s", string(afterRegen))
	}
	m, err := loadAgentManifest(manifestPath)
	if err != nil || m == nil {
		t.Fatalf("load manifest after regen: m=%v err=%v", m, err)
	}
	if m.Files[rulePath] != agents.GeneratedHash(afterRegen) {
		t.Fatalf("manifest hash not synced after regen: got %q, want %q", m.Files[rulePath], agents.GeneratedHash(afterRegen))
	}

	// Edit inside the managed block: regen must preserve the edit and warn on stderr.
	edited := strings.Replace(string(afterRegen), strings.TrimSpace(coreProfile.Body()), "user-customized managed block", 1)
	if err := os.WriteFile(rulePath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd, _, errOut = captureCmd()
	if err := runInstructionsRegen(cmd, nil); err != nil {
		t.Fatalf("runInstructionsRegen on customized rule: %v", err)
	}
	if !strings.Contains(errOut.String(), "preserved customized OMP rule file") {
		t.Errorf("expected customized OMP warning on stderr, got:\n%s", errOut.String())
	}
	if got, _ := os.ReadFile(rulePath); string(got) != edited {
		t.Fatal("runInstructionsRegen overwrote user-edited managed block")
	}
}
