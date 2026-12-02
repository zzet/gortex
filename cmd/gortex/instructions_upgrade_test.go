package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/codex"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/profiles"
	"github.com/zzet/gortex/internal/toolref"
)

func readInstructionStampVersion(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, profiles.GenerationStampFileName))
	if err != nil {
		t.Fatal(err)
	}
	var stamp struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &stamp); err != nil {
		t.Fatal(err)
	}
	return stamp.Version
}

func TestInstructionsRegenStampsActualRunningVersion(t *testing.T) {
	_, _ = sandboxInstructionsEnv(t)
	dir := profiles.DefaultDir()
	if _, err := profiles.Switch(dir, "localization", "v-old"); err != nil {
		t.Fatal(err)
	}
	cmd, _, _ := captureCmd()
	if err := runInstructionsRegen(cmd, nil); err != nil {
		t.Fatal(err)
	}
	if got := readInstructionStampVersion(t, dir); got != canonicalVersion() {
		t.Fatalf("CLI omitted running version: %q want %q", got, canonicalVersion())
	}
	if got := profiles.ActiveName(dir); got != "localization" {
		t.Fatalf("regen changed stored selection: %q", got)
	}
}

func TestDaemonStartRefreshesManagedProfilesOnceAndPreservesConflicts(t *testing.T) {
	_, _ = sandboxInstructionsEnv(t)
	dir := profiles.DefaultDir()
	if _, err := profiles.Switch(dir, "localization", "v-old"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(profiles.ActiveEnv, "full")
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)
	refreshInstructionProfilesOnStart(dir, canonicalVersion(), logger, true)
	if got := readInstructionStampVersion(t, dir); got != canonicalVersion() {
		t.Fatalf("daemon did not stamp its actual version: %q", got)
	}
	localization, _ := profiles.ByName("localization")
	activeBefore, err := os.ReadFile(filepath.Join(dir, profiles.ActiveFileName))
	if err != nil || string(activeBefore) != localization.Body() {
		t.Fatal("daemon persisted environment override instead of stored selection")
	}
	stampBefore, err := os.ReadFile(filepath.Join(dir, profiles.GenerationStampFileName))
	if err != nil {
		t.Fatal(err)
	}
	refreshInstructionProfilesOnStart(dir, canonicalVersion(), logger, true)
	stampAfter, err := os.ReadFile(filepath.Join(dir, profiles.GenerationStampFileName))
	if err != nil || string(stampBefore) != string(stampAfter) {
		t.Fatal("second start changed generator metadata")
	}
	activeAfter, err := os.ReadFile(filepath.Join(dir, profiles.ActiveFileName))
	if err != nil || string(activeAfter) != string(activeBefore) {
		t.Fatal("second start changed active profile bytes")
	}
	if got := logs.FilterMessage("daemon: regenerated instruction profiles").Len(); got != 1 {
		t.Fatalf("startup refresh logged %d regeneration lines, want1", got)
	}
	const custom = "my custom instructions\n"
	if err := os.WriteFile(filepath.Join(dir, "core.md"), []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	refreshInstructionProfilesOnStart(dir, "v-next", logger, true)
	data, err := os.ReadFile(filepath.Join(dir, "core.md"))
	if err != nil || string(data) != custom {
		t.Fatal("startup overwrote user content")
	}
	warnings := logs.FilterMessage("daemon: could not refresh instruction profiles; custom files preserved").All()
	if len(warnings) != 1 || !strings.Contains(warnings[0].ContextMap()["error"].(string), "move it aside") {
		t.Fatalf("conflict was not actionable/nonfatal: %+v", warnings)
	}
}

// An explicit switch can refresh a prior managed block whose body cannot
// be recognized as a shipped release. Regen preserves this unknown body's bytes.
func TestInstructionsSwitchRefreshesOldManagedInlineToolGuidance(t *testing.T) {
	home, _ := sandboxInstructionsEnv(t)
	dir := profiles.DefaultDir()
	if err := profiles.Generate(dir, "old-install"); err != nil {
		t.Fatal(err)
	}
	path := codex.GlobalInstructionsPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const before = "User instructions before.\n"
	const after = "\nUser instructions after.\n"
	oldBody := strings.Replace(agents.InstructionsBody, toolref.ToolSurfacePolicyText, "", 1)
	oldFile := before + agents.GlobalRulesStartMarker + "\n" + oldBody + "\n" + agents.GlobalRulesEndMarker + after
	if err := os.WriteFile(path, []byte(oldFile), 0600); err != nil {
		t.Fatal(err)
	}
	cmd, _, _ := captureCmd()
	if err := runInstructionsRegen(cmd, nil); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != oldFile {
		t.Fatal("regen overwrote an unknown inline rule body", err)
	}
	cmd, out, _ := captureCmd()
	if err := runInstructionsSwitch(cmd, []string{"full"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.HasPrefix(got, before) || !strings.HasSuffix(got, after) {
		t.Fatal("switch rewrote surrounding user instructions")
	}
	if !strings.Contains(got, toolref.ToolSurfacePolicyText) || strings.Count(got, agents.GlobalRulesStartMarker) != 1 {
		t.Fatal("old managed inline body was not replaced exactly once")
	}
	if !strings.Contains(out.String(), "NEW sessions only") {
		t.Fatal("missing new-session requirement")
	}
}

func TestInstructionsRefreshLegacyCodexInlineRules(t *testing.T) {
	for _, trigger := range []struct {
		name string
		run  func(*testing.T)
	}{
		{name: "daemon_start", run: func(t *testing.T) {
			refreshInstructionProfilesOnStart(profiles.DefaultDir(), canonicalVersion(), zap.NewNop(), true)
		}},
		{name: "instructions_regen", run: func(t *testing.T) {
			cmd, _, _ := captureCmd()
			require.NoError(t, runInstructionsRegen(cmd, nil))
		}},
	} {
		for _, name := range []string{"core", "localization", "full"} {
			t.Run(trigger.name+"/"+name, func(t *testing.T) {
				home, _ := sandboxInstructionsEnv(t)
				t.Setenv("CODEX_HOME", "")
				dir := profiles.DefaultDir()
				require.NoError(t, os.MkdirAll(dir, 0o700))
				for _, oldName := range []string{"core", "localization", "full"} {
					body := readLegacyInstructionProfile(t, oldName)
					require.NoError(t, os.WriteFile(filepath.Join(dir, oldName+".md"), []byte(body), 0o600))
				}
				// The unfenced selection state intentionally disagrees with some
				// inline copies, as it can after a setup script or an interrupted
				// switch. Refresh does not switch the profile Codex actually reads.
				active := []byte("{\"name\":\"localization\"}\n")
				require.NoError(t, os.WriteFile(filepath.Join(dir, "active.json"), active, 0o600))
				oldActive := readLegacyInstructionProfile(t, "localization")
				require.NoError(t, os.WriteFile(filepath.Join(dir, profiles.ActiveFileName), []byte(oldActive), 0o600))
				t.Setenv(profiles.ActiveEnv, "full")
				path := codex.GlobalInstructionsPath(home)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				const before = "User policy before.  \r\n\r\n"
				const after = "\r\n\nUser policy after, with no trailing newline"
				oldBody := readLegacyInstructionProfile(t, name)
				require.Contains(t, oldBody, "report a Gortex MCP integration failure and stop")
				oldFile := before + fencedCodexProfile(oldBody) + after
				require.NoError(t, os.WriteFile(path, []byte(oldFile), 0o600))
				configPath := filepath.Join(filepath.Dir(path), "config.toml")
				configBytes := []byte("# user hook and trust settings\n[features]\nhooks = false\n")
				require.NoError(t, os.WriteFile(configPath, configBytes, 0o600))

				trigger.run(t)

				profile, ok := profiles.ByName(name)
				require.True(t, ok)
				body, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, before+fencedCodexProfile(profile.Body())+after, string(body))
				require.Contains(t, string(body), "do other work natively")
				require.NotContains(t, string(body), "report a Gortex MCP integration failure and stop")
				state, err := os.ReadFile(filepath.Join(dir, "active.json"))
				require.NoError(t, err)
				require.Equal(t, active, state)
				config, err := os.ReadFile(configPath)
				require.NoError(t, err)
				require.Equal(t, configBytes, config)
				if runtime.GOOS != "windows" {
					info, err := os.Stat(path)
					require.NoError(t, err)
					require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
				}
				stamp := time.Unix(1_600_000_000, 0)
				require.NoError(t, os.Chtimes(path, stamp, stamp))
				trigger.run(t)
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.True(t, stamp.Equal(info.ModTime()), "an already-current fence should not be rewritten")
			})
		}
	}
}

// These versioned inputs are the byte-identical public v0.64.11 bodies.
// The release CLI installed the default core profile with this same fence.
func readLegacyInstructionProfile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "..", "internal", "profiles", "testdata", "legacy-v0.64.11", name+".md")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(body)
}

func fencedCodexProfile(body string) string {
	return agents.GlobalRulesStartMarker + "\n" + strings.TrimRight(body, "\n") + "\n\n" + agents.GlobalRulesEndMarker
}

func TestCodexInlineRefreshRespectsAutomaticOptOut(t *testing.T) {
	home, _ := sandboxInstructionsEnv(t)
	t.Setenv("CODEX_HOME", "")
	dir := profiles.DefaultDir()
	require.NoError(t, profiles.Generate(dir, "old-install"))
	globalConfig := config.DefaultGlobalConfigPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(globalConfig), 0o700))
	require.NoError(t, os.WriteFile(globalConfig, []byte("agents:\n  auto_refresh: false\n"), 0o600))

	path := codex.GlobalInstructionsPath(home)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	old := fencedCodexProfile(readLegacyInstructionProfile(t, "core"))
	require.NoError(t, os.WriteFile(path, []byte(old), 0o600))

	gc, err := config.LoadGlobal()
	require.NoError(t, err)
	refreshInstructionProfilesOnStart(dir, canonicalVersion(), zap.NewNop(), gc.Agents.AutoRefreshEnabled())
	require.Equal(t, canonicalVersion(), readInstructionStampVersion(t, dir))
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, old, string(body))

	cmd, _, _ := captureCmd()
	require.NoError(t, runInstructionsRegen(cmd, nil))
	current, err := os.ReadFile(path)
	require.NoError(t, err)
	profile, ok := profiles.ByName("core")
	require.True(t, ok)
	require.Equal(t, fencedCodexProfile(profile.Body()), string(current))
}

func TestCodexInlineRefreshSerializesWithAgentFileWriters(t *testing.T) {
	for _, trigger := range []struct {
		name string
		run  func(*cobra.Command) error
	}{
		{name: "startup"},
		{name: "switch", run: func(cmd *cobra.Command) error {
			return runInstructionsSwitch(cmd, []string{"full"})
		}},
		{name: "regen", run: func(cmd *cobra.Command) error {
			return runInstructionsRegen(cmd, nil)
		}},
	} {
		t.Run(trigger.name, func(t *testing.T) {
			home, _ := sandboxInstructionsEnv(t)
			t.Setenv("CODEX_HOME", "")
			dir := profiles.DefaultDir()
			_, err := profiles.Switch(dir, "core", "old-install")
			require.NoError(t, err)
			statePath := filepath.Join(dir, "active.json")
			oldState, err := os.ReadFile(statePath)
			require.NoError(t, err)

			path := codex.GlobalInstructionsPath(home)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			legacy := fencedCodexProfile(readLegacyInstructionProfile(t, "core"))
			require.NoError(t, os.WriteFile(path, []byte(legacy), 0o600))

			unlock, locked := lockAgentFiles(agentRefreshManifestPath(), false)
			require.True(t, locked, "the fixture must hold the real agent-files writer lock")
			var release sync.Once
			t.Cleanup(func() { release.Do(unlock) })

			cmd, _, _ := captureCmd()
			if trigger.run == nil {
				refreshInstructionProfilesOnStart(dir, canonicalVersion(), zap.NewNop(), true)
				require.Equal(t, canonicalVersion(), readInstructionStampVersion(t, dir))
			} else {
				if err := trigger.run(cmd); err == nil || !strings.Contains(err.Error(), "busy") {
					t.Errorf("explicit command passed the occupied writer lock: %v", err)
				}
				if got := readInstructionStampVersion(t, dir); got != "old-install" {
					t.Errorf("explicit command changed profile files while the writer lock was occupied: %s", got)
				}
			}
			body, err := os.ReadFile(path)
			require.NoError(t, err)
			if string(body) != legacy {
				t.Error("the occupied writer lock did not protect the inline instructions")
			}
			state, err := os.ReadFile(statePath)
			require.NoError(t, err)
			if string(state) != string(oldState) {
				t.Error("the occupied writer lock allowed a partial profile selection change")
			}

			release.Do(unlock)
			cmd, _, _ = captureCmd()
			wantedProfile := "core"
			if trigger.run != nil {
				require.NoError(t, trigger.run(cmd))
				if trigger.name == "switch" {
					wantedProfile = "full"
				}
			} else {
				refreshInstructionProfilesOnStart(dir, canonicalVersion(), zap.NewNop(), true)
			}
			require.Equal(t, wantedProfile, profiles.ActiveName(dir))
			current, err := os.ReadFile(path)
			require.NoError(t, err)
			profile, ok := profiles.ByName(wantedProfile)
			require.True(t, ok)
			wantedBody := fencedCodexProfile(profile.Body())
			if trigger.name == "switch" {
				wantedBody += "\n" // The existing explicit writer adds the closing newline.
			}
			require.Equal(t, wantedBody, string(current))
		})
	}
}

func TestInstructionsRegenPreservesUnprovenCodexRules(t *testing.T) {
	for _, kind := range []string{"edited", "duplicate", "shadowed", "symlink", "alternate_home", "missing"} {
		t.Run(kind, func(t *testing.T) {
			home, _ := sandboxInstructionsEnv(t)
			t.Setenv("CODEX_HOME", "")
			path := codex.GlobalInstructionsPath(home)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			legacy := readLegacyInstructionProfile(t, "core")
			rules := fencedCodexProfile(legacy) + "\n"
			var protectedPath string
			switch kind {
			case "edited":
				rules = fencedCodexProfile(legacy+"\nMy managed-looking policy.") + "\n"
			case "duplicate":
				rules += rules
			case "shadowed":
				protectedPath = filepath.Join(filepath.Dir(path), "AGENTS.override.md")
			case "symlink":
				protectedPath = filepath.Join(t.TempDir(), "user-rules.md")
			case "alternate_home":
				customHome := t.TempDir()
				t.Setenv("CODEX_HOME", customHome)
				protectedPath = filepath.Join(customHome, "AGENTS.md")
			}
			if protectedPath != "" {
				require.NoError(t, os.WriteFile(protectedPath, []byte(rules), 0o600))
			}
			switch kind {
			case "symlink":
				if err := os.Symlink(protectedPath, path); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			case "missing":
			default:
				require.NoError(t, os.WriteFile(path, []byte(rules), 0o600))
			}
			cmd, _, _ := captureCmd()
			require.NoError(t, runInstructionsRegen(cmd, nil))
			current, err := os.ReadFile(path)
			if kind == "missing" {
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			require.NoError(t, err)
			require.Equal(t, rules, string(current))
			if protectedPath != "" {
				protected, err := os.ReadFile(protectedPath)
				require.NoError(t, err)
				require.Equal(t, rules, string(protected))
			}
			if kind == "symlink" {
				link, err := os.Readlink(path)
				require.NoError(t, err)
				require.Equal(t, protectedPath, link)
			}
		})
	}
}
