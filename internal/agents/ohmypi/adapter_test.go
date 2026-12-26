package ohmypi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func TestOhMyPi_Contract(t *testing.T) {
	a := New()
	if a.Name() != "oh-my-pi" {
		t.Fatalf("Name() = %q, want oh-my-pi", a.Name())
	}
	if a.DocsURL() != DocsURL {
		t.Fatalf("DocsURL() = %q, want %q", a.DocsURL(), DocsURL)
	}
	if !a.WritesCommunitiesRouting() {
		t.Fatal("WritesCommunitiesRouting() = false, want true")
	}
}

func TestOhMyPi_ProjectInitAndCommunitiesRouting(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeProject
	env.InstallHooks = true
	env.HookMode = "deny"
	env.SkillsRouting = "## Code Graph\nUse gortex."
	if err := os.MkdirAll(filepath.Join(env.Root, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := New()
	plan, err := a.Plan(env)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(plan.Files) != 2 {
		t.Fatalf("plan files = %+v, want mcp.json + AGENTS.md only (no default sidecar)", plan.Files)
	}

	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Detected || !res.Configured {
		t.Fatalf("unexpected result: %+v", res)
	}

	mcpRaw, err := os.ReadFile(projectMCPPath(env.Root))
	if err != nil {
		t.Fatalf("read project mcp.json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(mcpRaw, &doc); err != nil {
		t.Fatalf("unmarshal project mcp.json: %v", err)
	}
	servers, _ := doc["mcpServers"].(map[string]any)
	if _, ok := servers["gortex"]; !ok {
		t.Fatalf("missing mcpServers.gortex in %s", mcpRaw)
	}

	agentsMd, err := os.ReadFile(filepath.Join(env.Root, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	if !strings.Contains(string(agentsMd), "Use gortex.") {
		t.Fatalf("AGENTS.md missing communities block: %s", agentsMd)
	}
	if _, err := os.Stat(ProjectSidecarPath(env.Root)); !os.IsNotExist(err) {
		t.Fatalf("default project init must not write gortex.json, stat err=%v", err)
	}
}

func TestOhMyPi_GlobalInstallInspectAndRemove(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true
	env.HookCommand = "/usr/local/bin/gortex hook"
	env.HookMode = "enrich"

	if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	lockPath := PluginLockPath(env.Home)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte(`{"plugins":{"ohmypi-gortex":{"version":"0.1.0","enabled":true}}}`), 0o644); err != nil {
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
	if !state.MCPServer || !state.ExtensionPresent || state.HooksDisabled {
		t.Fatalf("unexpected inspect state: %+v", state)
	}
	if mode, ok := InstalledHookMode(env.Home); !ok || mode != "enrich" {
		t.Fatalf("InstalledHookMode=(%q, %v), want (enrich, true)", mode, ok)
	}

	artifacts := GlobalArtifacts(env.Home)
	if !slices.Contains(artifacts, SidecarPath(env.Home)) || !slices.Contains(artifacts, GlobalMCPPath(env.Home)) {
		t.Fatalf("GlobalArtifacts missing sidecar or mcp.json: %v", artifacts)
	}
	wantRemoved := 2 + len(CuratedSkillNames())
	removed, failures := a.RemoveGlobal(env, agents.ApplyOpts{})
	if len(failures) != 0 || removed != wantRemoved {
		t.Fatalf("RemoveGlobal=(%d, %v), want (%d, nil)", removed, failures, wantRemoved)
	}
	if _, err := os.Stat(SidecarPath(env.Home)); !os.IsNotExist(err) {
		t.Fatalf("sidecar not removed: %v", err)
	}
	if hasGlobalMCPServer(env.Home) {
		t.Fatal("mcpServers.gortex not removed from global mcp.json")
	}
	if _, err := os.Stat(CuratedSkillsRoot(env.Home)); !os.IsNotExist(err) {
		t.Fatalf("empty skills dir not pruned: %v", err)
	}
}

func TestOhMyPi_AgentDirOverrides(t *testing.T) {
	realHome, err := os.UserHomeDir()
	if err != nil || realHome == "" {
		t.Skip("no real user home")
	}
	t.Run("PI_CODING_AGENT_DIR wins in default profile", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", "~/custom-omp")
		t.Setenv("PI_CONFIG_DIR", ".ignored")
		t.Setenv("OMP_PROFILE", "default")
		got := AgentDir(realHome)
		want := filepath.Join(realHome, "custom-omp")
		if got != want {
			t.Fatalf("AgentDir=%q want %q", got, want)
		}
	})
	t.Run("named profile beats PI_CODING_AGENT_DIR", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", "~/custom-omp")
		t.Setenv("PI_CONFIG_DIR", ".custom-root")
		t.Setenv("OMP_PROFILE", "work")
		got := AgentDir(realHome)
		want := filepath.Join(realHome, ".custom-root", "profiles", "work", "agent")
		if got != want {
			t.Fatalf("AgentDir=%q want %q", got, want)
		}
	})
	t.Run("PI_CONFIG_DIR joined under home like OMP 19.4.1 and OMP_PROFILE shadows PI_PROFILE", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("PI_CONFIG_DIR", ".custom-omp-root")
		t.Setenv("OMP_PROFILE", "")
		t.Setenv("PI_PROFILE", "work")
		wantRoot := filepath.Join(realHome, ".custom-omp-root")
		if got, want := AgentDir(realHome), filepath.Join(wantRoot, "agent"); got != want {
			t.Fatalf("AgentDir=%q want %q", got, want)
		}
		if got, want := PluginLockPath(realHome), filepath.Join(wantRoot, "plugins", pluginLockFileName); got != want {
			t.Fatalf("PluginLockPath=%q want %q", got, want)
		}
		// Even a leading-slash PI_CONFIG_DIR is joined under home, matching OMP 19.4.1 dirs.ts.
		t.Setenv("PI_CONFIG_DIR", "/opt/omp-root")
		if got, want := AgentDir(realHome), filepath.Join(realHome, "/opt/omp-root", "agent"); got != want {
			t.Fatalf("AgentDir(abs PI_CONFIG_DIR)=%q want %q", got, want)
		}
	})
	t.Run("PI_CONFIG_DIR relative, non-empty OMP_PROFILE, and PI_PROFILE fallback", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("PI_CONFIG_DIR", ".custom-omp")
		t.Setenv("OMP_PROFILE", "dev")
		t.Setenv("PI_PROFILE", "ignored")
		if got, want := AgentDir(realHome), filepath.Join(realHome, ".custom-omp", "profiles", "dev", "agent"); got != want {
			t.Fatalf("AgentDir=%q want %q", got, want)
		}

		// Unset OMP_PROFILE falls back to PI_PROFILE.
		if err := os.Unsetenv("OMP_PROFILE"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PI_CONFIG_DIR", ".pi-omp")
		t.Setenv("PI_PROFILE", "work")
		if got, want := AgentDir(realHome), filepath.Join(realHome, ".pi-omp", "profiles", "work", "agent"); got != want {
			t.Fatalf("AgentDir=%q want %q", got, want)
		}
	})
	t.Run("PluginsDir matches OMP 19.4.1 XDG rules for profiles, PI_CODING_AGENT_DIR, and relative XDG", func(t *testing.T) {
		if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
			t.Skip("XDG_DATA_HOME applies only on Linux/macOS")
		}
		xdgShare := t.TempDir()
		xdgOmp := filepath.Join(xdgShare, "omp")
		if err := os.MkdirAll(xdgOmp, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PI_CONFIG_DIR", "")
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("OMP_PROFILE", "")
		t.Setenv("PI_PROFILE", "")
		t.Setenv("XDG_DATA_HOME", xdgShare)

		// Default profile uses $XDG_DATA_HOME/omp/plugins when PI_CODING_AGENT_DIR is unset.
		if got, want := PluginsDir(realHome), filepath.Join(xdgOmp, "plugins"); got != want {
			t.Fatalf("PluginsDir(default XDG)=%q want %q", got, want)
		}
		// PI_CODING_AGENT_DIR overrides default agent dir and disables XDG redirection.
		t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(realHome, "custom-agent"))
		if got, want := PluginsDir(realHome), filepath.Join(realHome, ".omp", "plugins"); got != want {
			t.Fatalf("PluginsDir(PI_CODING_AGENT_DIR)=%q want %q", got, want)
		}
		t.Setenv("PI_CODING_AGENT_DIR", "")

		// Named profile requires $XDG_DATA_HOME/omp/profiles/<profile> to exist.
		t.Setenv("OMP_PROFILE", "work")
		if got, want := PluginsDir(realHome), filepath.Join(realHome, ".omp", "profiles", "work", "plugins"); got != want {
			t.Fatalf("PluginsDir(work without XDG profile dir)=%q want %q", got, want)
		}
		xdgWork := filepath.Join(xdgOmp, "profiles", "work")
		if err := os.MkdirAll(xdgWork, 0o755); err != nil {
			t.Fatal(err)
		}
		if got, want := PluginsDir(realHome), filepath.Join(xdgWork, "plugins"); got != want {
			t.Fatalf("PluginsDir(work with XDG profile dir)=%q want %q", got, want)
		}

		// Relative XDG_DATA_HOME is ignored.
		t.Setenv("OMP_PROFILE", "")
		t.Setenv("XDG_DATA_HOME", "relative/xdg")
		if got, want := PluginsDir(realHome), filepath.Join(realHome, ".omp", "plugins"); got != want {
			t.Fatalf("PluginsDir(relative XDG)=%q want %q", got, want)
		}
	})
	t.Run("non-real home stays hermetic", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", "/should/not/be/used")
		fakeHome := t.TempDir()
		if got, want := AgentDir(fakeHome), filepath.Join(fakeHome, ".omp", "agent"); got != want {
			t.Fatalf("AgentDir=%q want %q", got, want)
		}
	})
}

func TestOhMyPi_GlobalMCPPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions test")
	}
	t.Run("fresh global mcp.json created with 0600", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("apply: %v", err)
		}
		info, err := os.Stat(GlobalMCPPath(env.Home))
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("mode = %04o, want 0600", got)
		}
	})

	t.Run("existing 0600 and 0640 preserved across Apply and RemoveGlobal", func(t *testing.T) {
		for _, want := range []os.FileMode{0o600, 0o640} {
			env, _ := agentstest.NewEnv(t)
			env.Mode = agents.ModeGlobal
			mcpPath := GlobalMCPPath(env.Home)
			if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{"other":{"command":"other"}}}`), want); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(mcpPath, want); err != nil {
				t.Fatal(err)
			}
			if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if info, err := os.Stat(mcpPath); err != nil {
				t.Fatalf("stat after Apply: %v", err)
			} else if info.Mode().Perm() != want {
				t.Fatalf("after Apply mode=%04o, want %04o", info.Mode().Perm(), want)
			}
			if _, failures := New().RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
				t.Fatalf("RemoveGlobal: %v", failures)
			}
			if info, err := os.Stat(mcpPath); err != nil {
				t.Fatalf("stat after RemoveGlobal: %v", err)
			} else if info.Mode().Perm() != want {
				t.Fatalf("after RemoveGlobal mode=%04o, want %04o", info.Mode().Perm(), want)
			}
		}
	})

	t.Run("malformed mcp.json backup written with 0600", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		mcpPath := GlobalMCPPath(env.Home)
		if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mcpPath, []byte(`{malformed`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(mcpPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("apply: %v", err)
		}
		info, err := os.Stat(mcpPath + ".bak")
		if err != nil {
			t.Fatalf("stat .bak: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf(".bak mode = %04o, want 0600", got)
		}
	})
}

func TestOhMyPi_SidecarResetProjectModeAndJSONC(t *testing.T) {
	t.Run("global sidecar deleted when resetting to defaults and InstalledHookMode reports deny", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		env.HookCommand = "gortex hook"
		env.HookMode = "enrich"

		a := New()
		if _, err := a.Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("apply enrich: %v", err)
		}
		sc := SidecarPath(env.Home)
		if _, err := os.Stat(sc); err != nil {
			t.Fatalf("expected sidecar at %s: %v", sc, err)
		}

		env.HookMode = "deny"
		plan, err := a.Plan(env)
		if err != nil {
			t.Fatalf("plan reset: %v", err)
		}
		wantDelete := false
		for _, f := range plan.Files {
			if f.Path == sc && f.Action == agents.ActionWouldDelete {
				wantDelete = true
			}
		}
		if !wantDelete {
			t.Fatalf("expected Plan to mark stale sidecar for deletion: %+v", plan.Files)
		}
		if _, err := a.Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("apply reset: %v", err)
		}
		if _, err := os.Stat(sc); !os.IsNotExist(err) {
			t.Fatalf("expected stale sidecar %s to be deleted, stat err=%v", sc, err)
		}
		if mode, ok := InstalledHookMode(env.Home); !ok || mode != string(ModeDeny) {
			t.Fatalf("InstalledHookMode=(%q, %v), want (deny, true)", mode, ok)
		}
	})

	t.Run("project sidecar writes non-default posture without bin and deletes on reset", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeProject
		env.InstallHooks = true
		env.HookCommand = "/custom/path/gortex hook"
		env.HookMode = "consult-unlock"

		a := New()
		if _, err := a.Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("apply project: %v", err)
		}
		sc := ProjectSidecarPath(env.Root)
		raw, err := os.ReadFile(sc)
		if err != nil {
			t.Fatalf("read project sidecar: %v", err)
		}
		if strings.Contains(string(raw), `"bin"`) {
			t.Fatalf("project sidecar must never write bin: %s", raw)
		}
		if !strings.Contains(string(raw), `"consult-unlock"`) {
			t.Fatalf("project sidecar missing hook_mode: %s", raw)
		}

		env.HookMode = "deny"
		if _, err := a.Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("apply project reset: %v", err)
		}
		if _, err := os.Stat(sc); !os.IsNotExist(err) {
			t.Fatalf("expected stale project sidecar deleted, stat err=%v", err)
		}
	})

	t.Run("JSONC global mcp.json preserves sibling servers across Apply, GlobalArtifacts, and RemoveGlobal", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = true
		mcpPath := GlobalMCPPath(env.Home)
		if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
			t.Fatal(err)
		}
		jsonc := "{\n  // user comment\n  \"mcpServers\": {\n    \"sibling\": {\"command\": \"sib\"},\n  }\n}\n"
		if err := os.WriteFile(mcpPath, []byte(jsonc), 0o600); err != nil {
			t.Fatal(err)
		}

		a := New()
		if _, err := a.Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("apply jsonc: %v", err)
		}
		if !slices.Contains(GlobalArtifacts(env.Home), mcpPath) {
			t.Fatalf("GlobalArtifacts missing %s", mcpPath)
		}
		if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
			t.Fatalf("RemoveGlobal jsonc: %v", failures)
		}
		after, err := os.ReadFile(mcpPath)
		if err != nil {
			t.Fatalf("read mcp.json: %v", err)
		}
		if !strings.Contains(string(after), `"sibling"`) || strings.Contains(string(after), `"gortex"`) {
			t.Fatalf("unexpected mcp.json after remove: %s", after)
		}
	})

	t.Run("RemoveGlobal preserves symlinked sidecar and custom sidecar", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires POSIX")
		}
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		target := filepath.Join(t.TempDir(), "managed-gortex.json")
		if err := os.WriteFile(target, []byte(`{"hook_mode":"enrich"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sc := SidecarPath(env.Home)
		if err := os.MkdirAll(filepath.Dir(sc), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, sc); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(GlobalArtifacts(env.Home), sc) {
			t.Fatal("GlobalArtifacts must not claim symlinked sidecar")
		}
		if _, failures := New().RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
			t.Fatalf("RemoveGlobal: %v", failures)
		}
		if _, err := os.Lstat(sc); err != nil {
			t.Fatalf("RemoveGlobal deleted symlinked sidecar: %v", err)
		}

		// Regular sidecar with unknown user key is also preserved across GlobalArtifacts, Apply reset, and RemoveGlobal.
		if err := os.Remove(sc); err != nil {
			t.Fatal(err)
		}
		const customSidecar = "{\"hook_mode\":\"enrich\",\"custom_user_key\":true}\n"
		if err := os.WriteFile(sc, []byte(customSidecar), 0o644); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(GlobalArtifacts(env.Home), sc) {
			t.Fatal("GlobalArtifacts must not claim custom sidecar")
		}
		env.InstallHooks = true
		env.HookMode = "deny"
		env.HookCommand = "gortex hook"
		if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("Apply reset with custom sidecar: %v", err)
		}
		if got, err := os.ReadFile(sc); err != nil || string(got) != customSidecar {
			t.Fatalf("Apply reset altered custom sidecar: %q err=%v", got, err)
		}
		if _, failures := New().RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
			t.Fatalf("RemoveGlobal with custom sidecar: %v", failures)
		}
		if got, err := os.ReadFile(sc); err != nil || string(got) != customSidecar {
			t.Fatalf("RemoveGlobal altered custom sidecar: %q err=%v", got, err)
		}
	})

	t.Run("enforce false, disabled plugin lock, and sidecarBin PATH dedup", func(t *testing.T) {
		env, _ := agentstest.NewEnv(t)
		env.Mode = agents.ModeGlobal
		env.InstallHooks = false
		env.HookCommand = "gortex hook"

		if _, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("apply --no-hooks: %v", err)
		}
		raw, err := os.ReadFile(SidecarPath(env.Home))
		if err != nil {
			t.Fatalf("read sidecar: %v", err)
		}
		if !strings.Contains(string(raw), `"enforce": false`) {
			t.Fatalf("sidecar missing enforce:false: %s", raw)
		}
		state := Inspect(env.Home)
		if !state.HooksDisabled {
			t.Fatalf("expected Inspect.HooksDisabled=true, got %+v", state)
		}
		if mode, ok := InstalledHookMode(env.Home); ok || mode != "" {
			t.Fatalf("InstalledHookMode with enforce:false = (%q, %v), want (\"\", false)", mode, ok)
		}

		// Plugin lock: enabled=false -> false; omitted enabled -> true.
		lockPath := PluginLockPath(env.Home)
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lockPath, []byte(`{"plugins":{"ohmypi-gortex":{"enabled":false}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if HasPluginInstalled(env.Home) {
			t.Fatal("HasPluginInstalled=true when enabled:false")
		}
		if err := os.WriteFile(lockPath, []byte(`{"plugins":{"ohmypi-gortex":{"version":"0.1.0"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if !HasPluginInstalled(env.Home) {
			t.Fatal("HasPluginInstalled=false when enabled omitted")
		}

		// package.json#dependencies and marketplace installed_plugins.json detection.
		if err := os.Remove(lockPath); err != nil {
			t.Fatal(err)
		}
		pkgJSON := filepath.Join(filepath.Dir(lockPath), "package.json")
		if err := os.WriteFile(pkgJSON, []byte(`{"dependencies":{"ohmypi-gortex":"^0.1.0"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if !HasPluginInstalled(env.Home) {
			t.Fatal("HasPluginInstalled=false when listed in plugins/package.json")
		}
		if err := os.Remove(pkgJSON); err != nil {
			t.Fatal(err)
		}
		mktPath := filepath.Join(filepath.Dir(lockPath), "installed_plugins.json")
		if err := os.WriteFile(mktPath, []byte(`{"version":2,"plugins":{"ohmypi-gortex@gortexhq":[{"scope":"user","installPath":"/x","version":"0.1.0","enabled":true}]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if !HasPluginInstalled(env.Home) {
			t.Fatal("HasPluginInstalled=false when listed in installed_plugins.json")
		}
		// Disabled npm lockfile entry must NOT mask an enabled marketplace plugin.
		if err := os.WriteFile(lockPath, []byte(`{"plugins":{"ohmypi-gortex":{"enabled":false}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if !HasPluginInstalled(env.Home) {
			t.Fatal("disabled lockfile entry masked enabled installed_plugins.json entry")
		}
		// Disabled npm lockfile entry DOES override package.json when marketplace is absent.
		if err := os.Remove(mktPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pkgJSON, []byte(`{"dependencies":{"ohmypi-gortex":"^0.1.0"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if HasPluginInstalled(env.Home) {
			t.Fatal("HasPluginInstalled=true when lockfile explicitly disabled package.json entry")
		}

		// sidecarBin deduplicates binary already on PATH and pins non-PATH binary.
		binDir := t.TempDir()
		fakeBin := filepath.Join(binDir, "gortex")
		if runtime.GOOS == "windows" {
			fakeBin += ".exe"
		}
		if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		env.HookCommand = fakeBin + " hook"
		if got := sidecarBin(env); got != "" {
			t.Fatalf("sidecarBin on PATH = %q, want empty", got)
		}
		env.HookCommand = "/nonexistent/custom/gortex hook"
		if got := sidecarBin(env); got != "/nonexistent/custom/gortex" {
			t.Fatalf("sidecarBin off PATH = %q, want /nonexistent/custom/gortex", got)
		}

		// Quoted paths containing spaces (Windows Program Files / macOS user homes).
		env.HookCommand = "'/Users/Jane Doe/bin/gortex' hook"
		if got := sidecarBin(env); got != "/Users/Jane Doe/bin/gortex" {
			t.Fatalf("sidecarBin quoted space path = %q, want /Users/Jane Doe/bin/gortex", got)
		}
		env.HookCommand = "'/Users/O'\\''Brien/bin/gortex' hook"
		if got := sidecarBin(env); got != "/Users/O'Brien/bin/gortex" {
			t.Fatalf("sidecarBin escaped single-quote path = %q, want /Users/O'Brien/bin/gortex", got)
		}
	})
}

func TestApplyGlobalNonPathBinAndInstallWarning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir()) // ensure bare gortex is not on PATH
	if err := os.MkdirAll(filepath.Join(home, ".omp", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := agents.Env{
		Mode:         agents.ModeGlobal,
		Home:         home,
		InstallHooks: true,
		HookCommand:  "'/opt/My Tools/gortex' hook",
	}
	res, err := New().Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("Apply global: %v", err)
	}
	// Non-PATH binary must be pinned in BOTH mcp.json and gortex.json.
	mcpData, err := os.ReadFile(GlobalMCPPath(home))
	if err != nil {
		t.Fatalf("read global mcp.json: %v", err)
	}
	if !strings.Contains(string(mcpData), `"/opt/My Tools/gortex"`) {
		t.Fatalf("global mcp.json missing non-PATH bin:\n%s", mcpData)
	}
	// Missing plugin install command must be surfaced in res.Warnings (for TTY + JSON).
	joinedWarnings := strings.Join(res.Warnings, "\n")
	if !strings.Contains(joinedWarnings, PluginInstallCommand) {
		t.Fatalf("res.Warnings = %v, want %q", res.Warnings, PluginInstallCommand)
	}
}

func TestLockfileSettingsPrecedenceAndDoctorDisabledPath(t *testing.T) {
	home := t.TempDir()
	lockPath := PluginLockPath(home)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(AgentDir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	// Sidecar sets enrich + enforce:false, lockfile overrides with consult-unlock + enforce:false.
	if err := os.WriteFile(SidecarPath(home), []byte(`{"hook_mode":"enrich","enforce":false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte(`{"plugins":{"ohmypi-gortex":{"enabled":true}},"settings":{"ohmypi-gortex":{"hook_mode":"consult-unlock","enforce":false}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if mode, ok := InstalledHookMode(home); !ok || mode != string(ModeConsultUnlock) {
		t.Fatalf("InstalledHookMode = (%q, %v), want (%q, true)", mode, ok, ModeConsultUnlock)
	}
	state := Inspect(home)
	if !state.HooksDisabled || state.HooksDisabledPath != lockPath {
		t.Fatalf("Inspect disabled = (%v, %q), want (true, %q)", state.HooksDisabled, state.HooksDisabledPath, lockPath)
	}
	// When lockfile has no enforce setting, sidecar path is reported.
	if err := os.WriteFile(lockPath, []byte(`{"plugins":{"ohmypi-gortex":{"enabled":true}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	state = Inspect(home)
	if !state.HooksDisabled || state.HooksDisabledPath != SidecarPath(home) {
		t.Fatalf("Inspect sidecar disabled = (%v, %q), want (true, %q)", state.HooksDisabled, state.HooksDisabledPath, SidecarPath(home))
	}
}

func TestDetectDoesNotFalsePositiveOnPiEnvVars(t *testing.T) {
	home := t.TempDir()
	piDir := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", piDir)
	t.Setenv("PI_CONFIG_DIR", filepath.Join(home, ".pi"))
	t.Setenv("OMP_PROFILE", "")

	detected, err := New().Detect(agents.Env{Mode: agents.ModeGlobal, Home: home})
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if detected {
		t.Fatal("Detect returned true for Pi-only user with PI_CODING_AGENT_DIR/PI_CONFIG_DIR")
	}
}

func TestNamedProfileBeatsPiCodingAgentDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "custom-agent"))
	t.Setenv("OMP_PROFILE", "work")
	t.Setenv("PI_CONFIG_DIR", "")

	want := filepath.Join(home, ".omp", "profiles", "work", "agent")
	if got := AgentDir(home); got != want {
		t.Fatalf("AgentDir with OMP_PROFILE=work = %q, want %q", got, want)
	}
	// Default profile still honors PI_CODING_AGENT_DIR.
	t.Setenv("OMP_PROFILE", "default")
	wantDefault := filepath.Join(home, "custom-agent")
	if got := AgentDir(home); got != wantDefault {
		t.Fatalf("AgentDir with OMP_PROFILE=default = %q, want %q", got, wantDefault)
	}
}

func TestOhMyPi_GlobalCuratedSkillsAndSync(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".omp", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := New()
	env := agents.Env{Mode: agents.ModeGlobal, Home: home, InstallHooks: true}

	// SyncSkills no-ops before skills have ever been installed.
	if actions, err := SyncSkills(nil, home, []string{"gortex-explore"}, agents.ApplyOpts{}); err != nil || len(actions) != 0 {
		t.Fatalf("SyncSkills before install = (%v, %v), want empty", actions, err)
	}

	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("Apply global: %v", err)
	}
	explorePath := curatedSkillPath(home, "gortex-explore")
	data, err := os.ReadFile(explorePath)
	if err != nil {
		t.Fatalf("read gortex-explore skill: %v", err)
	}
	if !strings.Contains(string(data), "name: gortex-explore\n") || !strings.Contains(string(data), "description:") {
		t.Fatalf("gortex-explore missing required frontmatter:\n%s", data)
	}

	// User customizes one skill and adds a sibling file next to an unchanged shipped skill.
	// SyncSkills to a subset must preserve both the customized skill and the user-authored sibling.
	customPath := curatedSkillPath(home, "gortex-debug")
	if err := os.WriteFile(customPath, []byte("# user customized debug skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	siblingPath := filepath.Join(filepath.Dir(curatedSkillPath(home, "gortex-impact")), "user-notes.md")
	if err := os.WriteFile(siblingPath, []byte("# keep me on profile switch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncSkills(nil, home, []string{"gortex-explore"}, agents.ApplyOpts{}); err != nil {
		t.Fatalf("SyncSkills subset: %v", err)
	}
	if _, err := os.Stat(explorePath); err != nil {
		t.Fatalf("allowed skill removed: %v", err)
	}
	if _, err := os.Stat(customPath); err != nil {
		t.Fatalf("user-customized skill was removed: %v", err)
	}
	if _, err := os.Stat(curatedSkillPath(home, "gortex-impact")); !os.IsNotExist(err) {
		t.Fatalf("unmodified disallowed skill gortex-impact not removed: %v", err)
	}
	if _, err := os.Stat(siblingPath); err != nil {
		t.Fatalf("user-authored sibling file %s was deleted on profile switch: %v", siblingPath, err)
	}

	// OwnedFiles exposes the full curated pack for post-upgrade refresh.
	if owned := a.OwnedFiles(env); len(owned) != len(CuratedSkillNames()) {
		t.Fatalf("OwnedFiles len = %d, want %d", len(owned), len(CuratedSkillNames()))
	}

	// RemoveGlobal removes unmodified remaining skills and keeps the customized copy.
	if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
		t.Fatalf("RemoveGlobal failures: %v", failures)
	}
	if _, err := os.Stat(explorePath); !os.IsNotExist(err) {
		t.Fatalf("owned skill not removed on RemoveGlobal: %v", err)
	}
	if _, err := os.Stat(customPath); err != nil {
		t.Fatalf("customized skill removed on RemoveGlobal: %v", err)
	}
}

func TestDetectDoesNotFalsePositiveOnDefaultOrInvalidOMPProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir()) // no omp binary on PATH

	piAgentDir := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(piAgentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", piAgentDir)

	for _, prof := range []string{"default", "INVALID!", "bad.", "con"} {
		t.Setenv("OMP_PROFILE", prof)
		detected, err := New().Detect(agents.Env{Mode: agents.ModeGlobal, Home: home})
		if err != nil {
			t.Fatalf("Detect(%q): %v", prof, err)
		}
		if detected {
			t.Fatalf("Detect(%q) = true for Pi-only user with PI_CODING_AGENT_DIR set, want false", prof)
		}
	}
}

// A named profile must win over the default-profile PI_CODING_AGENT_DIR for
// install AND uninstall; files in the default agent dir and in the
// PI_CODING_AGENT_DIR target must stay byte-for-byte untouched.
func TestOhMyPi_NamedProfileWithPiCodingAgentDirLeavesDefaultsUntouched(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("PI_CONFIG_DIR", "")
	t.Setenv("OMP_PROFILE", "work")
	customAgent := filepath.Join(home, "custom-agent")
	t.Setenv("PI_CODING_AGENT_DIR", customAgent)

	defaultAgent := filepath.Join(home, ".omp", "agent")
	seeded := map[string]string{
		filepath.Join(defaultAgent, "mcp.json"):    `{"mcpServers":{"other":{"command":"x"}}}` + "\n",
		filepath.Join(defaultAgent, "gortex.json"): `{"hook_mode":"enrich"}` + "\n",
		filepath.Join(customAgent, "mcp.json"):     `{"mcpServers":{"another":{"command":"y"}}}` + "\n",
	}
	for p, body := range seeded {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	assertSeededUntouched := func(stage string) {
		t.Helper()
		for p, want := range seeded {
			got, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("%s: read %s: %v", stage, p, err)
			}
			if string(got) != want {
				t.Fatalf("%s: %s was modified:\n%s", stage, p, got)
			}
		}
		if _, err := os.Stat(filepath.Join(defaultAgent, "skills")); !os.IsNotExist(err) {
			t.Fatalf("%s: default-profile skills dir was created (err=%v)", stage, err)
		}
		if _, err := os.Stat(filepath.Join(customAgent, "skills")); !os.IsNotExist(err) {
			t.Fatalf("%s: PI_CODING_AGENT_DIR skills dir was created (err=%v)", stage, err)
		}
	}

	profileAgent := filepath.Join(home, ".omp", "profiles", "work", "agent")
	env := agents.Env{Mode: agents.ModeGlobal, Home: home, InstallHooks: false, HookCommand: "/g/gortex hook"}
	a := New()
	if _, err := a.Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	assertSeededUntouched("after install")
	if _, err := os.Stat(filepath.Join(profileAgent, "mcp.json")); err != nil {
		t.Fatalf("named-profile mcp.json not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(profileAgent, "gortex.json")); err != nil {
		t.Fatalf("named-profile sidecar not written: %v", err)
	}

	for _, p := range GlobalArtifacts(home) {
		if !strings.HasPrefix(p, profileAgent+string(filepath.Separator)) {
			t.Fatalf("GlobalArtifacts leaked outside the named profile: %s", p)
		}
	}
	if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
		t.Fatalf("RemoveGlobal failures: %v", failures)
	}
	assertSeededUntouched("after uninstall")
}

func TestRemoveOnlyOwnedOMPConfig(t *testing.T) {
	for _, mode := range []agents.Mode{agents.ModeProject, agents.ModeGlobal} {
		root := t.TempDir()
		env := agents.Env{Root: root, Home: root, Mode: mode, InstallHooks: false, HookCommand: "/custom/gortex-wrapper hook"}
		mcpPath, artifacts, remove := projectMCPPath(root), ProjectArtifacts, RemoveProject
		if mode == agents.ModeGlobal {
			mcpPath, artifacts, remove = GlobalMCPPath(root), GlobalArtifacts, New().RemoveGlobal
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(mcpPath), 0o755))
		custom := `{"mcpServers":{"gortex":{"command":"foreign","args":["run"]},"other":{"command":"other"}}}`
		require.NoError(t, os.WriteFile(mcpPath, []byte(custom), 0o600))
		_, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true})
		require.NoError(t, err)
		require.NotContains(t, artifacts(root), mcpPath)
		_, failures := remove(env, agents.ApplyOpts{})
		require.Empty(t, failures)
		data, err := os.ReadFile(mcpPath)
		require.NoError(t, err)
		require.JSONEq(t, custom, string(data))

		_, err = New().Apply(env, agents.ApplyOpts{ForceDetect: true, Force: true})
		require.NoError(t, err)
		require.Contains(t, artifacts(root), mcpPath)
		_, failures = remove(env, agents.ApplyOpts{})
		require.Empty(t, failures)
		data, err = os.ReadFile(mcpPath)
		require.NoError(t, err)
		require.JSONEq(t, `{"mcpServers":{"other":{"command":"other"}}}`, string(data))
	}
}

func TestProjectConfigDoesNotFollowOMPDirectorySymlink(t *testing.T) {
	root, global := t.TempDir(), t.TempDir()
	if err := os.Symlink(global, filepath.Join(root, ".omp")); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	mcp := filepath.Join(global, "mcp.json")
	sidecar := filepath.Join(global, "gortex.json")
	const originalMCP = `{"mcpServers":{"gortex":{"command":"gortex","args":["mcp"],"env":{"GORTEX_INDEX_WORKERS":"8"}}}}`
	const originalSidecar = `{"enforce":false}`
	require.NoError(t, os.WriteFile(mcp, []byte(originalMCP), 0o600))
	require.NoError(t, os.WriteFile(sidecar, []byte(originalSidecar), 0o600))
	env := agents.Env{Root: root, Mode: agents.ModeProject, InstallHooks: true}
	_, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true, Force: true})
	require.ErrorContains(t, err, "project config directory")
	require.Empty(t, ProjectArtifacts(root))
	count, failures := RemoveProject(env, agents.ApplyOpts{})
	require.Zero(t, count)
	require.Empty(t, failures)
	data, err := os.ReadFile(mcp)
	require.NoError(t, err)
	require.Equal(t, originalMCP, string(data))
	data, err = os.ReadFile(sidecar)
	require.NoError(t, err)
	require.Equal(t, originalSidecar, string(data))
}

func TestProjectMCPOwnership(t *testing.T) {
	tests := []struct {
		name  string
		entry string
		owned bool
	}{
		{"current", `{"command":"gortex","args":["mcp"]}`, true},
		{"legacy worker default", `{"command":"gortex","args":["mcp"],"env":{"GORTEX_INDEX_WORKERS":"8"}}`, true},
		{"user environment", `{"command":"gortex","args":["mcp"],"env":{"GORTEX_INDEX_WORKERS":"4"}}`, false},
		{"user arguments", `{"command":"gortex","args":["mcp","--custom"]}`, false},
		{"user options", `{"command":"gortex","args":["mcp"],"timeout":60}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			env := agents.Env{Root: root, Mode: agents.ModeProject, InstallHooks: true}
			path := projectMCPPath(root)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			original := `{"mcpServers":{"gortex":` + tt.entry + `}}`
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			if tt.owned {
				require.Contains(t, ProjectArtifacts(root), path)
			} else {
				require.Empty(t, ProjectArtifacts(root))
			}

			_, err := New().Apply(env, agents.ApplyOpts{ForceDetect: true})
			require.NoError(t, err)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			if tt.owned {
				require.JSONEq(t, `{"mcpServers":{"gortex":{"command":"gortex","args":["mcp"]}}}`, string(data))
			} else {
				require.Equal(t, original, string(data))
			}

			// Exercise uninstall against the original shape, including the legacy entry.
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			count, failures := RemoveProject(env, agents.ApplyOpts{})
			require.Empty(t, failures)
			data, err = os.ReadFile(path)
			require.NoError(t, err)
			if tt.owned {
				require.Equal(t, 1, count)
				require.JSONEq(t, `{}`, string(data))
			} else {
				require.Zero(t, count)
				require.Equal(t, original, string(data))
			}
		})
	}
}

func TestGlobalMCPOwnership(t *testing.T) {
	tests := []struct {
		name  string
		entry string
		owned bool
	}{
		{"current", `{"command":"gortex","args":["mcp"]}`, true},
		{"legacy worker default", `{"command":"gortex","args":["mcp"],"env":{"GORTEX_INDEX_WORKERS":"8"}}`, true},
		{"pinned executable", `{"command":"old-wrapper","args":["mcp"]}`, true},
		{"custom environment", `{"command":"gortex","args":["mcp"],"env":{"GORTEX_INDEX_WORKERS":"4"}}`, false},
		{"custom arguments", `{"command":"old-wrapper","args":["mcp","--custom"]}`, false},
		{"custom options", `{"command":"old-wrapper","args":["mcp"],"timeout":60}`, false},
		{"unpinned executable", `{"command":"another-wrapper","args":["mcp"]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			env := agents.Env{Home: home, Mode: agents.ModeGlobal, InstallHooks: true, HookCommand: "new-wrapper hook"}
			path, sidecar := GlobalMCPPath(home), SidecarPath(home)
			original := `{"mcpServers":{"gortex":` + tt.entry + `}}`
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			seed := func() {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
				require.NoError(t, os.WriteFile(sidecar, []byte(`{"bin":"old-wrapper"}`), 0o600))
			}
			seed()
			adapter := New()
			_, err := adapter.Apply(env, agents.ApplyOpts{ForceDetect: true})
			require.NoError(t, err)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			if tt.owned {
				require.JSONEq(t, `{"mcpServers":{"gortex":{"command":"new-wrapper","args":["mcp"]}}}`, string(data))
			} else {
				require.Equal(t, original, string(data))
			}

			seed()
			if tt.owned {
				require.Contains(t, GlobalArtifacts(home), path)
			} else {
				require.NotContains(t, GlobalArtifacts(home), path)
			}
			_, failures := adapter.RemoveGlobal(env, agents.ApplyOpts{})
			require.Empty(t, failures)
			data, err = os.ReadFile(path)
			require.NoError(t, err)
			if tt.owned {
				require.JSONEq(t, `{}`, string(data))
			} else {
				require.Equal(t, original, string(data))
			}
		})
	}
}

func TestGlobalInstallWithCustomizedSidecar(t *testing.T) {
	for _, command := range []string{"gortex", "wrapper"} {
		t.Run(command, func(t *testing.T) {
			home := t.TempDir()
			bin := filepath.Join(home, "bin", command)
			env := agents.Env{Home: home, Mode: agents.ModeGlobal, InstallHooks: true, HookCommand: `"` + bin + `" hook`}
			path, sidecar := GlobalMCPPath(home), SidecarPath(home)
			const customized = `{"enforce":false,"user_option":true}`
			require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
			require.NoError(t, os.WriteFile(sidecar, []byte(customized), 0o600))
			adapter := New()
			_, err := adapter.Apply(env, agents.ApplyOpts{ForceDetect: true})
			if command == "gortex" {
				require.NoError(t, err)
				require.Contains(t, GlobalArtifacts(home), path)
				_, failures := adapter.RemoveGlobal(env, agents.ApplyOpts{})
				require.Empty(t, failures)
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.JSONEq(t, `{}`, string(data))
			} else {
				require.ErrorContains(t, err, "unmanaged sidecar")
				require.NoFileExists(t, path)
			}
			data, err := os.ReadFile(sidecar)
			require.NoError(t, err)
			require.Equal(t, customized, string(data))
		})
	}
}

func TestLinkedSkillsSurviveInstallRefreshPruningAndGlobalUninstall(t *testing.T) {
	const id = "gortex-guide"
	shipped := CuratedSkills()[id]
	require.NotEmpty(t, shipped)
	tests := []struct {
		name    string
		linkDir func(home string) string
	}{
		{"individual skill directory", func(home string) string { return filepath.Dir(curatedSkillPath(home, id)) }},
		{"skills root", CuratedSkillsRoot},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home, otherHome := t.TempDir(), t.TempDir()
			target, linked := curatedSkillPath(otherHome, id), curatedSkillPath(home, id)
			link := tt.linkDir(home)
			require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
			if err := os.Symlink(tt.linkDir(otherHome), link); err != nil {
				t.Skipf("directory symlinks unavailable: %v", err)
			}

			env := agents.Env{Home: home, Mode: agents.ModeGlobal}
			installCuratedSkills(env, agents.ApplyOpts{})
			require.NoFileExists(t, target)

			const previous = "previous skill body recorded in the manifest"
			require.NoError(t, os.WriteFile(target, []byte(previous), 0o644))
			listers := []agents.NamedLister{{Name: Name, Lister: New()}}
			manifest := &agents.GeneratedManifest{Files: map[string]string{linked: agents.GeneratedHash([]byte(previous))}}
			entries, _, err := agents.RefreshOwnedFiles(listers, env, manifest, true)
			require.NoError(t, err)
			for _, entry := range entries {
				require.NotEqual(t, linked, entry.Path)
			}
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, previous, string(data))

			require.NoError(t, os.WriteFile(target, []byte(shipped), 0o644))
			assertSharedSkill := func() {
				t.Helper()
				data, err := os.ReadFile(linked)
				require.NoError(t, err)
				require.Equal(t, shipped, string(data))
				info, err := os.Lstat(link)
				require.NoError(t, err)
				require.NotZero(t, info.Mode()&os.ModeSymlink)
			}
			_, err = SyncSkills(nil, home, []string{}, agents.ApplyOpts{})
			require.NoError(t, err)
			assertSharedSkill()

			require.NotContains(t, GlobalArtifacts(home), linked)
			require.Contains(t, GlobalArtifacts(otherHome), target)
			count, failures := New().RemoveGlobal(env, agents.ApplyOpts{})
			require.Empty(t, failures)
			require.Zero(t, count)
			assertSharedSkill()
		})
	}
}

func TestRemoveProjectPreservesManualBinSidecar(t *testing.T) {
	root := t.TempDir()
	sidecar := ProjectSidecarPath(root)
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
	require.NoError(t, os.WriteFile(sidecar, []byte(`{"bin":"custom-wrapper"}`), 0o600))
	require.NoError(t, os.WriteFile(projectMCPPath(root), []byte(`{"mcpServers":{"gortex":{"command":"custom-wrapper","args":["mcp"]}}}`), 0o600))
	require.Empty(t, ProjectArtifacts(root))
	removed, failures := RemoveProject(agents.Env{Root: root, Mode: agents.ModeProject}, agents.ApplyOpts{})
	require.Zero(t, removed)
	require.Empty(t, failures)
	require.FileExists(t, sidecar)
	require.FileExists(t, projectMCPPath(root))
}

// TestOhMyPiRejectsWrongTypedMCPServers keeps a wrongly typed mcpServers
// value intact and stops setup instead of replacing it (#3286).
func TestOhMyPiRejectsWrongTypedMCPServers(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	agentstest.AssertRejectsWrongTypedMCPServers(t, New(), env, projectMCPPath(env.Root), agents.ApplyOpts{ForceDetect: true})
}
