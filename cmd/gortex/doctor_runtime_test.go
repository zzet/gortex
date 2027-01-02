package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/antigravity"
	"github.com/zzet/gortex/internal/agents/claudecode"
	"github.com/zzet/gortex/internal/agents/codex"
	"github.com/zzet/gortex/internal/agents/copilotcli"
	"github.com/zzet/gortex/internal/agents/ohmypi"
	"github.com/zzet/gortex/internal/agents/opencode"
	"github.com/zzet/gortex/internal/doctor"
	"github.com/zzet/gortex/internal/hooks"
	"github.com/zzet/gortex/internal/testenv"
)

// doctorAgentProbes is hand-maintained, and the failure mode of a
// hand-maintained list is silence: an adapter that grows an Inspect and is
// never added here reports nothing at all, which reads to the user as
// "Gortex has nothing to say about this agent" rather than "doctor forgot
// about it". Deriving the expectation from the source tree is what turns
// the omission into a red build instead.
var (
	inspectDecl   = regexp.MustCompile(`(?m)^func Inspect\(`)
	adapterNameRe = regexp.MustCompile(`(?m)^(?:const\s+)?[ \t]*Name\s*=\s*"([^"]+)"`)
)

func TestDoctorProbesEveryAdapterThatExposesInspect(t *testing.T) {
	adaptersDir := filepath.Join(repoRootForDocs(t), "internal", "agents")
	entries, err := os.ReadDir(adaptersDir)
	if err != nil {
		t.Fatalf("read %s: %v", adaptersDir, err)
	}

	// package directory → adapter Name, for every package with an Inspect.
	want := map[string]string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		files, err := filepath.Glob(filepath.Join(adaptersDir, e.Name(), "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		hasInspect, name := false, ""
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			body, err := os.ReadFile(f)
			if err != nil {
				t.Fatalf("read %s: %v", f, err)
			}
			if inspectDecl.Match(body) {
				hasInspect = true
			}
			if name == "" {
				if m := adapterNameRe.FindSubmatch(body); m != nil {
					name = string(m[1])
				}
			}
		}
		if !hasInspect {
			continue
		}
		if name == "" {
			t.Fatalf("internal/agents/%s exposes Inspect but declares no Name constant", e.Name())
		}
		want[e.Name()] = name
	}

	// A scan that matched nothing would make the guard pass vacuously.
	for _, required := range []string{"claudecode", "codex", "copilotcli", "opencode"} {
		if _, ok := want[required]; !ok {
			t.Fatalf("the source scan missed internal/agents/%s — the guard would pass vacuously", required)
		}
	}

	probed := map[string]bool{}
	for _, probe := range doctorAgentProbes("") {
		probed[probe.agent] = true
	}
	for pkg, name := range want {
		if !probed[name] {
			t.Errorf("internal/agents/%s exposes Inspect but doctorAgentProbes has no probe for %q; "+
				"add one so `gortex doctor` can speak about it", pkg, name)
		}
	}
}

// TestDoctorProbeAgentNamesMatchTheHookWriter closes the loop the probe
// list cannot close on its own.
//
// The invocation log is partitioned per agent, and the writer stamps
// whatever `gortex hook --agent=<x>` resolves to through hooks.SetAgent.
// A probe that reads a key the writer never stamps sees zero runs forever
// — and doctor turns zero runs into a BLOCKER, so the failure presents as
// "your hooks never ran" on a machine where they run every turn.
func TestDoctorProbeAgentNamesMatchTheHookWriter(t *testing.T) {
	t.Cleanup(func() { hooks.SetAgent("") })
	for _, probe := range doctorAgentProbes("") {
		// SetAgent normalises the flag value; the probe's key must be a
		// fixed point of that normalisation.
		hooks.SetAgent(probe.agent)
		if got := hooks.ActiveAgent(); got != probe.agent {
			t.Errorf("probe reads %q but `gortex hook --agent=%s` records %q", probe.agent, probe.agent, got)
		}
	}
	// Claude Code is the one agent whose hook command carries no --agent
	// flag at all (telemetry.go: rewriting it would invalidate Codex-style
	// hook trust for no gain), so the empty default has to resolve to the
	// same key its probe reads.
	hooks.SetAgent("")
	if got := hooks.ActiveAgent(); got != hooks.AgentClaudeCode {
		t.Errorf("the empty --agent default records %q, want %q", got, hooks.AgentClaudeCode)
	}
}

func TestDoctorClaudeStopDiagnosticsEnvPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shell string
		env   string
		want  doctor.Severity
	}{
		{"settings enable", "off", `{"GORTEX_HOOK_STOP_DIAGNOSTICS":"on"}`, doctor.SeverityWarn},
		{"settings disable", "on", `{"GORTEX_HOOK_STOP_DIAGNOSTICS":"off"}`, doctor.SeverityInfo},
		{"settings empty", "off", `{"GORTEX_HOOK_STOP_DIAGNOSTICS":""}`, doctor.SeverityWarn},
		{"settings missing key", "off", `{}`, doctor.SeverityInfo},
		{"settings invalid value", "off", `{"GORTEX_HOOK_STOP_DIAGNOSTICS":false}`, doctor.SeverityInfo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			testenv.SandboxAt(t, home)
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			t.Setenv(hooks.StopDiagnosticsEnvVar, tc.shell)
			path := filepath.Join(home, ".claude", "settings.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			settings := `{"env":` + tc.env + `,"hooks":{"Stop":[{"hooks":[{"type":"command","command":"gortex hook"}]}]}}`
			if err := os.WriteFile(path, []byte(settings), 0o644); err != nil {
				t.Fatal(err)
			}
			activity := hooks.EffectivenessSummary{
				Present:    true,
				WindowRows: 1,
				Attributed: true,
				ByAgent: map[string]map[string]hooks.EventActivity{
					hooks.AgentClaudeCode: {"Stop": {Runs: 1}},
				},
			}
			for _, probe := range doctorAgentProbes(home) {
				if probe.agent != hooks.AgentClaudeCode {
					continue
				}
				for _, finding := range probe.run(time.Time{}, activity, time.Now()).Findings {
					if strings.HasPrefix(finding.Summary, "Stop ran 1 time(s) and injected context 0 times") {
						if finding.Severity != tc.want {
							t.Errorf("severity = %s, want %s: %s", finding.Severity, tc.want, finding.Summary)
						}
						return
					}
				}
				t.Fatal("doctor did not report the silent Stop hook")
			}
			t.Fatal("doctor did not probe Claude Code")
		})
	}
}

// TestDoctorRuntimeReportsInstallStateForEveryHost runs the real
// ModeGlobal installs into a sandbox home and then asks doctor what it
// sees, so the probes are exercised against what the writers actually
// wrote rather than a hand-built fixture.
func TestDoctorRuntimeReportsInstallStateForEveryHost(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("PI_CONFIG_DIR", "")
	t.Setenv("OMP_PROFILE", "")
	t.Setenv("PI_PROFILE", "")
	claudecode.SetConfigDirOverride("")

	env := agents.Env{
		Root:                      t.TempDir(),
		Home:                      home,
		HookCommand:               "/tmp/test-gortex hook",
		Mode:                      agents.ModeGlobal,
		InstallHooks:              true,
		InstallGlobalInstructions: true,
		InstructionsDir:           filepath.Join(home, ".gortex", "instructions"),
	}
	for _, a := range []agents.Adapter{claudecode.New(), codex.New(), copilotcli.New(), opencode.New(), ohmypi.New(), antigravity.New()} {
		if _, err := a.Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("%s apply: %v", a.Name(), err)
		}
	}
	// Simulate `omp plugin install ohmypi-gortex` for the external OMP hook plugin.
	ompLock := ohmypi.PluginLockPath(home)
	if err := os.MkdirAll(filepath.Dir(ompLock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ompLock, []byte(`{"plugins":{"ohmypi-gortex":{"version":"0.1.0","enabled":true}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	runtime := collectRuntime(home, 7)
	byAgent := map[string]doctorAgentRuntime{}
	for _, a := range runtime.Agents {
		byAgent[a.Agent] = a
	}

	for _, tc := range []struct {
		agent     string
		wantMCP   bool
		hookProof string // the file that must name this agent's --agent value
	}{
		{codex.Name, true, filepath.Join(home, ".codex", "config.toml")},
		{hooks.AgentClaudeCode, true, ""},
		{copilotcli.Name, true, filepath.Join(home, ".copilot", "hooks", "gortex.json")},
		{opencode.Name, true, opencode.PluginPath(home)},
		{ohmypi.Name, true, ""},
		{antigravity.Name, true, antigravity.HookConfigPath(home)},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			got, ok := byAgent[tc.agent]
			if !ok {
				t.Fatalf("doctor reported nothing for %s", tc.agent)
			}
			if got.Install.MCPServer != tc.wantMCP {
				t.Errorf("MCPServer = %v, want %v", got.Install.MCPServer, tc.wantMCP)
			}
			if len(got.HookEvents) == 0 {
				t.Fatal("no hook events declared")
			}
			for _, event := range got.HookEvents {
				if got.Install.Hooks[event] == 0 {
					t.Errorf("hook %s reported 0 configured after a real install", event)
				}
			}
			if tc.hookProof == "" {
				return
			}
			// The other half of the agent-name contract: the adapter must
			// bake the very string the probe reads into its hook command,
			// or the probe reads an empty partition of the log forever.
			body, err := os.ReadFile(tc.hookProof)
			if err != nil {
				t.Fatalf("read %s: %v", tc.hookProof, err)
			}
			if !strings.Contains(string(body), "--agent="+tc.agent) {
				t.Errorf("%s does not invoke `gortex hook --agent=%s`", tc.hookProof, tc.agent)
			}
		})
	}

	// The stop-line: neither new host has a session transcript Gortex can
	// read, so their adoption slice stays at its zero value rather than
	// carrying an invented number.
	for _, agent := range []string{copilotcli.Name, opencode.Name, ohmypi.Name} {
		if got := byAgent[agent].Adoption; got.FilesFound != 0 || got.GortexCalls != 0 {
			t.Errorf("%s reports adoption data it cannot have: %+v", agent, got)
		}
	}

	// --json has to carry all hosts; it is what CI consumers read.
	blob, err := json.Marshal(map[string]any{"runtime": runtime})
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	for _, agent := range []string{codex.Name, hooks.AgentClaudeCode, copilotcli.Name, opencode.Name, ohmypi.Name, antigravity.Name} {
		if !strings.Contains(string(blob), `"agent":"`+agent+`"`) {
			t.Errorf("the --json report never names %s", agent)
		}
	}
}

// codexHomeWithHooksJSON writes a Codex home whose only Gortex hooks live in
// hooks.json.
func codexHomeWithHooksJSON(t *testing.T, home, configTOML string) string {
	t.Helper()
	dir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := filepath.Join(dir, "hooks.json")
	body := `{
  "hooks": {
    "SessionStart": [
      {"hooks": [{"type": "command", "command": "/tmp/test-gortex hook --agent=codex --mode=enrich"}]}
    ],
    "UserPromptSubmit": [
      {"hooks": [{"type": "command", "command": "/tmp/test-gortex hook --agent=codex --mode=enrich"}]}
    ]
  }
}
`
	if err := os.WriteFile(hooksJSON, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(configTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	// Everything else about this home is healthy, so any reinstall advice
	// doctor produces can only be about the hooks.
	rules := "<!-- gortex:rules:start -->\nMANDATORY: Use Gortex MCP\n<!-- gortex:rules:end -->\n"
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
	return hooksJSON
}

// TestDoctorCountsCodexHooksDeclaredInJSON is the reported false negative at
// the level the user sees it: a machine whose Codex hooks are configured in
// hooks.json was told it had none, and sent to `gortex install` — which would
// have added a second declaration of the hooks it already had.
func TestDoctorCountsCodexHooksDeclaredInJSON(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	hooksJSON := codexHomeWithHooksJSON(t, home, "[features]\nhooks = true\n")

	got := codexRuntime(t, collectRuntime(home, 7))

	if got.Install.Hooks["SessionStart"] == 0 {
		t.Errorf("SessionStart reported 0 configured while %s declares one", hooksJSON)
	}
	if got.Install.Hooks["UserPromptSubmit"] == 0 {
		t.Error("UserPromptSubmit reported 0 configured while hooks.json declares one")
	}
	assertNoDoctorFinding(t, got, "has no Gortex lifecycle hooks configured")
	assertNoDoctorRemedy(t, got, "gortex install")

	// The counts must also say which files they came from, so a zero can
	// never be read as "nothing anywhere".
	var buf bytes.Buffer
	printAgentRuntime(&buf, got, hooks.EffectivenessSummary{})
	if !strings.Contains(buf.String(), hooksJSON) {
		t.Errorf("the report does not name %s:\n%s", hooksJSON, buf.String())
	}
}

// TestDoctorWarnsAboutDuplicateCodexHookDeclarations — once both files declare
// the same hooks, Codex merges them and runs each one twice. Nothing else on
// the machine reports that except a Codex startup warning.
func TestDoctorWarnsAboutDuplicateCodexHookDeclarations(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	env := agents.Env{
		Root:         t.TempDir(),
		Home:         home,
		HookCommand:  "/tmp/test-gortex hook",
		Mode:         agents.ModeGlobal,
		InstallHooks: true,
	}
	if _, err := codex.New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// Only hooks.json is added here; config.toml keeps what Apply wrote.
	hooksJSON := filepath.Join(home, ".codex", "hooks.json")
	body := `{"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "/tmp/test-gortex hook --agent=codex --mode=enrich"}]}]}}`
	if err := os.WriteFile(hooksJSON, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	got := codexRuntime(t, collectRuntime(home, 7))

	found := doctorFinding(t, got, "in both")
	for _, want := range []string{"SessionStart", hooksJSON, filepath.Join(home, ".codex", "config.toml"), "once per declaration"} {
		if !strings.Contains(found.Summary, want) {
			t.Errorf("summary should name %q, got %q", want, found.Summary)
		}
	}
	// SessionStart is the only event in both files; the other four live only
	// in config.toml and are working configuration.
	for _, untouched := range []string{"PreToolUse", "PostToolUse", "Stop", "UserPromptSubmit"} {
		if strings.Contains(found.Summary, untouched) {
			t.Errorf("%s is declared once, so it is not a duplicate: %q", untouched, found.Summary)
		}
	}
	if !strings.Contains(found.Remedy, "one Gortex declaration of SessionStart") {
		t.Errorf("remedy must identify the duplicate while leaving the source choice to the user, got %q", found.Remedy)
	}
}

// TestDoctorDoesNotCallDisjointHookFilesADuplicate is the destructive case the
// per-file version of this finding produced: hooks split across the two files
// with no event in common. Nothing runs twice, and a remedy phrased around the
// files would have deleted every hook in one of them.
func TestDoctorDoesNotCallDisjointHookFilesADuplicate(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	dir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// hooks.json declares SessionStart only; config.toml declares PreToolUse only.
	hooksJSON := filepath.Join(dir, "hooks.json")
	body := `{"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "/tmp/test-gortex hook --agent=codex --mode=enrich"}]}]}}`
	if err := os.WriteFile(hooksJSON, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	config := "[features]\nhooks = true\n\n" +
		"[[hooks.PreToolUse]]\nmatcher = \"Bash\"\n\n" +
		"[[hooks.PreToolUse.hooks]]\ntype = \"command\"\n" +
		"command = \"/tmp/test-gortex hook --agent=codex --mode=enrich\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}

	got := codexRuntime(t, collectRuntime(home, 7))

	if got.Install.Hooks["SessionStart"] != 1 || got.Install.Hooks["PreToolUse"] != 1 {
		t.Fatalf("fixture is wrong: %+v", got.Install.Hooks)
	}
	assertNoDoctorFinding(t, got, "in both")
}

// TestDoctorReportsCodexHooksTurnedOff — hooks that are declared and switched
// off must not be diagnosed as untrusted; the remedy for the two is different.
func TestDoctorReportsCodexHooksTurnedOff(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	codexHomeWithHooksJSON(t, home, "[features]\nhooks = false\n")

	got := codexRuntime(t, collectRuntime(home, 7))

	found := doctorFinding(t, got, "hook execution is turned off")
	if !strings.Contains(found.Remedy, "[features]") {
		t.Errorf("remedy should name the feature switch, got %q", found.Remedy)
	}
	assertNoDoctorFinding(t, got, "none has run")
}

func codexRuntime(t *testing.T, runtime doctorRuntime) doctorAgentRuntime {
	t.Helper()
	for _, a := range runtime.Agents {
		if a.Agent == codex.Name {
			return a
		}
	}
	t.Fatal("doctor reported nothing for codex")
	return doctorAgentRuntime{}
}

func doctorFinding(t *testing.T, agent doctorAgentRuntime, substr string) doctor.Finding {
	t.Helper()
	for _, f := range agent.Findings {
		if strings.Contains(f.Summary, substr) {
			return f
		}
	}
	t.Fatalf("no finding containing %q in %+v", substr, agent.Findings)
	return doctor.Finding{}
}

func assertNoDoctorFinding(t *testing.T, agent doctorAgentRuntime, substr string) {
	t.Helper()
	for _, f := range agent.Findings {
		if strings.Contains(f.Summary, substr) {
			t.Fatalf("unexpected finding %q: %+v", substr, f)
		}
	}
}

func assertNoDoctorRemedy(t *testing.T, agent doctorAgentRuntime, remedy string) {
	t.Helper()
	for _, f := range agent.Findings {
		if f.Remedy == remedy {
			t.Fatalf("doctor recommended %q for %q", remedy, f.Summary)
		}
	}
}

func TestDoctorRuntimeOhMyPiMissingPluginRemedy(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("PI_CONFIG_DIR", "")
	t.Setenv("OMP_PROFILE", "")
	t.Setenv("PI_PROFILE", "")

	env := agents.Env{
		Root:         t.TempDir(),
		Home:         home,
		HookCommand:  "gortex hook",
		Mode:         agents.ModeGlobal,
		InstallHooks: true,
	}
	if _, err := ohmypi.New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
		t.Fatalf("ohmypi apply: %v", err)
	}

	rt := collectRuntime(home, 7)
	var found bool
	for _, a := range rt.Agents {
		if a.Agent != ohmypi.Name {
			continue
		}
		found = true
		if !a.Install.MCPServer {
			t.Fatal("expected Oh My Pi MCPServer=true")
		}
		var sawRemedy bool
		for _, f := range a.Findings {
			if strings.Contains(f.Summary, "no Gortex lifecycle hooks configured") && f.Remedy == ohmypi.PluginInstallCommand {
				sawRemedy = true
			}
		}
		if !sawRemedy {
			t.Fatalf("expected missing-hooks finding with remedy %q, got %+v", ohmypi.PluginInstallCommand, a.Findings)
		}
	}
	if !found {
		t.Fatal("oh-my-pi not reported by collectRuntime")
	}
}

func TestDoctorRuntimeOhMyPiHooksDisabledRemedies(t *testing.T) {
	t.Run("lockfile enforce:false points remedy at omp plugin config", func(t *testing.T) {
		home := t.TempDir()
		testenv.SandboxAt(t, home)
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("PI_CONFIG_DIR", "")
		t.Setenv("OMP_PROFILE", "")
		t.Setenv("PI_PROFILE", "")
		t.Setenv("XDG_DATA_HOME", "")

		env := agents.Env{Root: t.TempDir(), Home: home, HookCommand: "gortex hook", Mode: agents.ModeGlobal, InstallHooks: true}
		if _, err := ohmypi.New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("ohmypi apply: %v", err)
		}
		lockPath := ohmypi.PluginLockPath(home)
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
			t.Fatal(err)
		}
		lockBody := `{"plugins":{"ohmypi-gortex":{"enabled":true}},"settings":{"ohmypi-gortex":{"enforce":false}}}`
		if err := os.WriteFile(lockPath, []byte(lockBody), 0o644); err != nil {
			t.Fatal(err)
		}

		rt := collectRuntime(home, 7)
		for _, a := range rt.Agents {
			if a.Agent != ohmypi.Name {
				continue
			}
			f := doctorFinding(t, a, "hook execution is turned off")
			if f.Remedy == "gortex install" || !strings.Contains(f.Remedy, "omp plugin config") {
				t.Fatalf("expected omp plugin config remedy for lockfile enforce:false, got %q", f.Remedy)
			}
			return
		}
		t.Fatal("oh-my-pi not reported")
	})

	t.Run("sidecar enforce:false keeps gortex install remedy", func(t *testing.T) {
		home := t.TempDir()
		testenv.SandboxAt(t, home)
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("PI_CONFIG_DIR", "")
		t.Setenv("OMP_PROFILE", "")
		t.Setenv("PI_PROFILE", "")
		t.Setenv("XDG_DATA_HOME", "")

		env := agents.Env{Root: t.TempDir(), Home: home, HookCommand: "gortex hook", Mode: agents.ModeGlobal, InstallHooks: false}
		if _, err := ohmypi.New().Apply(env, agents.ApplyOpts{ForceDetect: true}); err != nil {
			t.Fatalf("ohmypi apply: %v", err)
		}
		lockPath := ohmypi.PluginLockPath(home)
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lockPath, []byte(`{"plugins":{"ohmypi-gortex":{"enabled":true}}}`), 0o644); err != nil {
			t.Fatal(err)
		}

		rt := collectRuntime(home, 7)
		for _, a := range rt.Agents {
			if a.Agent != ohmypi.Name {
				continue
			}
			f := doctorFinding(t, a, "hook execution is turned off")
			if f.Remedy != "gortex install" {
				t.Fatalf("expected gortex install remedy for sidecar enforce:false, got %q", f.Remedy)
			}
			return
		}
		t.Fatal("oh-my-pi not reported")
	})
}

func TestDuplicateHookDeclarationsAcrossClaudeScopes(t *testing.T) {
	events, files := duplicateHookDeclarations([]doctorHookSource{
		{Path: "~/.claude/settings.json", Hooks: map[string]int{"Stop": 1, "PreToolUse": 1}, Total: 2},
		{Path: ".claude/settings.local.json", Hooks: map[string]int{"Stop": 1}, Total: 1},
	})
	if len(events) != 1 || events[0] != "Stop" || len(files) != 2 {
		t.Fatalf("events=%v files=%v, want Stop duplicated across two files", events, files)
	}
}

func TestClaudeHookSourcesFromHomeCountsSettingsOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	settings := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/bin/gortex hook"}]}]}}`
	if err := os.WriteFile(settings, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(home)
	sources := claudeHookSources(home)
	if len(sources) != 1 {
		t.Fatalf("sources = %+v, want the one settings file once", sources)
	}
	if events, _ := duplicateHookDeclarations(sources); len(events) != 0 {
		t.Fatalf("single Stop reported as duplicate: %v", events)
	}
}

func TestClaudeHookSourcesFlagsStopInBothScopes(t *testing.T) {
	home, proj := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	body := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/bin/gortex hook"}]}]}}`
	for _, p := range []string{
		filepath.Join(home, ".claude", "settings.json"),
		filepath.Join(proj, ".claude", "settings.local.json"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(proj)
	events, files := duplicateHookDeclarations(claudeHookSources(home))
	if len(events) != 1 || events[0] != "Stop" || len(files) != 2 {
		t.Fatalf("events=%v files=%v, want Stop duplicated across two files", events, files)
	}
}

func writeClaudeSettings(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const (
	liveStopSettings   = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"gortex hook"}]}]}}`
	foreignStopSetting = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo hook"}]}]}}`
)

// staleStopSettings returns a Stop hook whose binary is missing. The path is
// built from a temp dir so it is absolute on every OS: a rooted path without a
// drive letter is not absolute on Windows, so it would count as a live hook.
// ToSlash keeps the JSON free of backslash escapes.
func staleStopSettings(t *testing.T) string {
	t.Helper()
	missing := filepath.ToSlash(filepath.Join(t.TempDir(), "gone", "gortex"))
	return `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + missing + ` hook"}]}]}}`
}

func claudeDoctorFindings(t *testing.T, home string) []doctor.Finding {
	t.Helper()
	probe := doctorAgentProbes(home)
	for _, p := range probe {
		if p.agent != hooks.AgentClaudeCode {
			continue
		}
		report := p.run(time.Now().Add(-time.Hour), hooks.EffectivenessSummary{}, time.Now())
		return report.Findings
	}
	t.Fatal("no claude-code probe")
	return nil
}

func stopFindings(findings []doctor.Finding) []doctor.Finding {
	var out []doctor.Finding
	for _, f := range findings {
		if strings.Contains(f.Summary, "Stop hook declared in both") {
			out = append(out, f)
		}
	}
	return out
}

// install and init write identical handlers for every event by design; the
// generic duplicate finding must stay silent for Claude Code.
func TestDoctorClaudeIdenticalHooksWithoutStopAreNotFlagged(t *testing.T) {
	home, proj := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	for _, p := range []string{
		filepath.Join(home, ".claude", "settings.json"),
		filepath.Join(proj, ".claude", "settings.local.json"),
	} {
		writeClaudeSettings(t, p, `{"hooks":{`+
			`"PreToolUse":[{"matcher":"Read","hooks":[{"type":"command","command":"gortex hook"}]}],`+
			`"SessionStart":[{"hooks":[{"type":"command","command":"gortex hook"}]}],`+
			`"UserPromptSubmit":[{"hooks":[{"type":"command","command":"gortex hook"}]}]}}`)
	}
	t.Chdir(proj)
	for _, f := range claudeDoctorFindings(t, home) {
		if strings.Contains(f.Summary, "in both") || strings.Contains(f.Remedy, "consolidate user-layer") ||
			strings.Contains(f.Summary, "same layer") {
			t.Errorf("unexpected duplicate finding: %+v", f)
		}
	}
}

func TestDoctorClaudeStopInBothScopesIsOneFinding(t *testing.T) {
	home, proj := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	user := filepath.Join(home, ".claude", "settings.json")
	local := filepath.Join(proj, ".claude", "settings.local.json")
	writeClaudeSettings(t, user, liveStopSettings)
	writeClaudeSettings(t, local, liveStopSettings)
	t.Chdir(proj)
	findings := claudeDoctorFindings(t, home)
	got := stopFindings(findings)
	if len(got) != 1 {
		t.Fatalf("Stop findings = %+v, want exactly one", got)
	}
	for _, want := range []string{user, local, "user and project scope"} {
		if !strings.Contains(got[0].Summary, want) {
			t.Errorf("summary %q does not mention %q", got[0].Summary, want)
		}
	}
	if !strings.Contains(got[0].Remedy, "remove the Gortex Stop entry from one of those files") {
		t.Errorf("remedy = %q", got[0].Remedy)
	}
	for _, f := range findings {
		if strings.Contains(f.Summary, "same layer") || strings.Contains(f.Remedy, "consolidate user-layer") {
			t.Errorf("Codex duplicate text leaked into Claude Code: %+v", f)
		}
	}
}

func TestDoctorClaudeStopFindingRedactsPaths(t *testing.T) {
	home, proj := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	user := filepath.Join(home, ".claude", "settings.json")
	local := filepath.Join(proj, ".claude", "settings.local.json")
	writeClaudeSettings(t, user, liveStopSettings)
	writeClaudeSettings(t, local, liveStopSettings)
	t.Chdir(proj)

	origPath, origRedact := doctorPath, doctorRedact
	t.Cleanup(func() { doctorPath, doctorRedact = origPath, origRedact })
	doctorRedact = true
	doctorPath = func(p string) string {
		p = strings.ReplaceAll(p, home, "<home>")
		return strings.ReplaceAll(p, proj, "<repo>")
	}

	got := stopFindings(claudeDoctorFindings(t, home))
	if len(got) != 1 {
		t.Fatalf("Stop findings = %+v, want exactly one", got)
	}
	for _, leak := range []string{home, proj} {
		if strings.Contains(got[0].Summary, leak) || strings.Contains(got[0].Remedy, leak) {
			t.Errorf("finding exposes %q:\nsummary: %s\nremedy: %s", leak, got[0].Summary, got[0].Remedy)
		}
	}
	if !strings.Contains(got[0].Summary, "<home>") || !strings.Contains(got[0].Summary, "<repo>") {
		t.Errorf("summary %q lacks the redacted paths", got[0].Summary)
	}
}

func TestDoctorClaudeStopInSharedProjectSettingsIsFlagged(t *testing.T) {
	home, proj := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	writeClaudeSettings(t, filepath.Join(home, ".claude", "settings.json"), liveStopSettings)
	writeClaudeSettings(t, filepath.Join(proj, ".claude", "settings.json"), liveStopSettings)
	t.Chdir(proj)
	if got := stopFindings(claudeDoctorFindings(t, home)); len(got) != 1 {
		t.Fatalf("Stop findings = %+v, want one", got)
	}
}

func TestDoctorClaudeBrokenStopIsNotADeclaration(t *testing.T) {
	for name, broken := range map[string]func(*testing.T) string{
		"missing binary": staleStopSettings,
		"not gortex":     func(*testing.T) string { return foreignStopSetting },
	} {
		t.Run(name, func(t *testing.T) {
			home, proj := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			writeClaudeSettings(t, filepath.Join(home, ".claude", "settings.json"), broken(t))
			writeClaudeSettings(t, filepath.Join(proj, ".claude", "settings.local.json"), liveStopSettings)
			t.Chdir(proj)
			if got := stopFindings(claudeDoctorFindings(t, home)); len(got) != 0 {
				t.Fatalf("Stop findings = %+v, want none", got)
			}
		})
	}
}

// Hooks written with a quoted binary path are counted like any other.
func TestDoctorClaudeCountsQuotedHookCommands(t *testing.T) {
	home, proj := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	cmd := `'/home/Jane Doe/go/bin/gortex' hook`
	writeClaudeSettings(t, filepath.Join(home, ".claude", "settings.json"),
		`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"`+cmd+`"}]}]}}`)
	t.Chdir(proj)
	sources := claudeHookSources(home)
	if len(sources) != 1 || sources[0].Hooks["SessionStart"] != 1 {
		t.Fatalf("sources = %+v, want the quoted SessionStart counted", sources)
	}
}

func runClaudeInitHooksOnly(t *testing.T, home, proj string) string {
	t.Helper()
	savedAgents, savedSkip, savedMode, savedDry, savedForce := initAgents, initAgentsSkip, initHookMode, initDryRun, initForce
	t.Cleanup(func() {
		initAgents, initAgentsSkip, initHookMode, initDryRun, initForce = savedAgents, savedSkip, savedMode, savedDry, savedForce
	})
	initAgents, initAgentsSkip, initHookMode, initDryRun, initForce = "claude-code", "", "enrich", false, false
	var stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)
	if err := runInitHooksOnly(cmd, proj); err != nil {
		t.Fatal(err)
	}
	return stderr.String()
}

// init --hooks-only always installs Stop; with a Stop already in the user
// settings it warns naming both files and removes nothing, including on a
// re-run.
func TestInitHooksOnlyKeepsStopAndWarnsWhenUserScopeHasOne(t *testing.T) {
	home, proj := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	user := filepath.Join(home, ".claude", "settings.json")
	writeClaudeSettings(t, user, liveStopSettings)
	local := filepath.Join(proj, ".claude", "settings.local.json")

	for run := 1; run <= 2; run++ {
		out := runClaudeInitHooksOnly(t, home, proj)
		for _, want := range []string{user, local, "remove the Gortex Stop entry"} {
			if !strings.Contains(out, want) {
				t.Errorf("run %d: warning does not mention %q:\n%s", run, want, out)
			}
		}
		data, err := os.ReadFile(local)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `"Stop"`) {
			t.Fatalf("run %d: init --hooks-only left Stop out:\n%s", run, data)
		}
		if got, _ := os.ReadFile(user); string(got) != liveStopSettings {
			t.Fatalf("run %d: user settings were modified:\n%s", run, got)
		}
	}
}

// A Codex MCP entry whose command an upgrade removed cannot start the server.
// Doctor names the entry's state in the report, raises a blocker with the
// reinstall remedy, and shows it in the install section.
func TestDoctorReportsCodexMCPStanzaStatus(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	config := filepath.Join(home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	gone := filepath.ToSlash(filepath.Join(t.TempDir(), "removed", "gortex"))
	body := "[mcp_servers.gortex]\ncommand = \"" + gone + "\"\nargs = [\"mcp\"]\n"
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	got := codexRuntime(t, collectRuntime(home, 7))

	if got.Install.MCPStanza != codex.MCPStanzaStaleCommandMissing {
		t.Fatalf("mcp_stanza = %q, want %q", got.Install.MCPStanza, codex.MCPStanzaStaleCommandMissing)
	}
	found := doctorFinding(t, got, "no longer exists")
	if found.Severity != doctor.SeverityBlocker || !strings.Contains(found.Remedy, "gortex install --agents=codex") {
		t.Fatalf("finding = %+v, want a blocker with the reinstall remedy", found)
	}
	var buf bytes.Buffer
	printAgentRuntime(&buf, got, hooks.EffectivenessSummary{})
	if !strings.Contains(buf.String(), "mcp server entry stale_command_missing") {
		t.Fatalf("install section does not show the entry's state:\n%s", buf.String())
	}
}

// Somebody with two Codex accounts has two Codex folders. Doctor counts the
// sessions of both, whichever one CODEX_HOME names, and checks both configs.
func TestDoctorReadsEveryCodexHome(t *testing.T) {
	home := t.TempDir()
	testenv.SandboxAt(t, home)
	write := func(path, body string) {
		t.Helper()
		path = filepath.Join(home, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const session = `{"type":"response_item","payload":{"type":"function_call","namespace":"mcp__gortex__","name":"explore","arguments":"{}"}}` + "\n"
	gone := filepath.ToSlash(filepath.Join(t.TempDir(), "removed", "gortex"))
	write(".codex/config.toml", "")
	write(".codex/sessions/2026/07/20/rollout-a.jsonl", session)
	write(".codex-work2/config.toml", "[features]\nhooks = false\n[mcp_servers.gortex]\ncommand = \""+gone+"\"\nargs = [\"mcp\"]\n")
	write(".codex-work2/sessions/2026/07/20/rollout-b.jsonl", session+session)
	write(".codex-new/sessions/2026/07/20/rollout-c.jsonl", session)

	for _, active := range []string{"", ".codex-work2"} {
		if active != "" {
			active = filepath.Join(home, active)
		}
		t.Setenv("CODEX_HOME", active)
		got := codexRuntime(t, collectRuntime(home, 7))
		if got.Adoption.GortexCalls != 3 || got.Adoption.InWindow != 2 {
			t.Fatalf("CODEX_HOME=%q: adoption = %+v, want the sessions of both folders", active, got.Adoption)
		}
		if len(got.OtherInstalls) != 1 || !got.OtherInstalls[0].MCPServer || got.Install.MCPServer {
			t.Fatalf("CODEX_HOME=%q: install = %+v, others = %+v", active, got.Install, got.OtherInstalls)
		}
		if found := doctorFinding(t, got, "no longer exists"); !strings.Contains(found.Summary, ".codex-work2") || !strings.Contains(found.Remedy, ".codex-work2") {
			t.Errorf("finding = %+v, want it to name the second folder", found)
		}
		doctorFinding(t, got, "turns hook execution off")
		var buf bytes.Buffer
		printAgentRuntime(&buf, got, hooks.EffectivenessSummary{})
		if !strings.Contains(buf.String(), "also uses "+filepath.Join(home, ".codex-work2", "config.toml")) || !strings.Contains(buf.String(), "counted in") {
			t.Errorf("report doesn't name the second folder:\n%s", buf.String())
		}
	}

	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex-new"))
	got := codexRuntime(t, collectRuntime(home, 7))
	if got.Adoption.GortexCalls != 4 {
		t.Errorf("gortex calls = %d, want the active folder counted too", got.Adoption.GortexCalls)
	}
	if found := doctorFinding(t, got, "has no gortex entry"); !strings.Contains(found.Summary, ".codex-new") {
		t.Errorf("finding = %+v, want it to name the active folder", found)
	}

	origPath, origRedact := doctorPath, doctorRedact
	t.Cleanup(func() { doctorPath, doctorRedact = origPath, origRedact })
	doctorPath, doctorRedact = newDoctorPathRedactor(home, ""), true
	blob, err := json.Marshal(codexRuntime(t, collectRuntime(home, 7)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), filepath.ToSlash(home)) {
		t.Errorf("a redacted report still names the home folder:\n%s", blob)
	}
}
