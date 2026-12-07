package codex

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func TestCodexInstallReusesJSONHookSource(t *testing.T) {
	env := codexGlobalEnv(t)
	env.HookCommand = "gortex hook"
	jsonPath, configPath := UserHookFiles(env.Home)
	writeCodexHookFixture(t, jsonPath, `{
	  "hooks": {
	    "SessionStart": [
	      {"matcher":"startup","hooks":[{"type":"command","command":"fixture first"},{"type":"command","command":"fixture second"}]},
	      {"matcher":"resume","hooks":[{"type":"command","command":"fixture third"}]}
	    ]
	  }
	}`)
	writeCodexHookFixture(t, configPath, `[hooks.state."synthetic:session_start:0:1"]
enabled = false
trusted_hash = "fixture-hash"
`)
	userGroups := codexHookFixtureGroups(t, jsonPath)
	trust := readCodexConfig(t, env)["hooks"]
	a := New()
	plan, err := a.Plan(env)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan.Files, func(f agents.FileAction) bool { return f.Path == jsonPath }) {
		t.Fatalf("JSON hook source missing from plan: %#v", plan.Files)
	}
	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Files, func(f agents.FileAction) bool { return f.Path == jsonPath && f.Action == agents.ActionMerge }) {
		t.Fatalf("JSON hook merge missing from result: %#v", res.Files)
	}
	assertCodexHookFixtureSource(t, env.Home, jsonPath)
	if cfg := readCodexConfig(t, env); !reflect.DeepEqual(cfg["hooks"], trust) || cfg["mcp_servers"] == nil {
		t.Fatalf("TOML trust or MCP stanza changed unexpectedly: %#v", cfg)
	}
	groups := codexHookFixtureGroups(t, jsonPath)
	if len(groups) != len(userGroups)+1 || !reflect.DeepEqual(groups[:len(userGroups)], userGroups) {
		t.Fatalf("JSON user hook groups changed: %#v", groups)
	}
	before := readCodexHookFixture(t, jsonPath)
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	if after := readCodexHookFixture(t, jsonPath); after != before {
		t.Fatal("reinstall rewrote the JSON hook source")
	}
	moved := env
	moved.HookCommand = "/other/gortex hook"
	if stale := a.StaleConfigs(moved); len(stale) != 1 || stale[0].Path != jsonPath {
		t.Fatalf("expected the installed JSON hook source to be reported stale: %#v", stale)
	}
	if readCodexHookFixture(t, jsonPath) != before {
		t.Fatal("stale-config check rewrote the JSON hook source")
	}
	if !slices.Contains(GlobalArtifacts(env.Home), jsonPath) {
		t.Fatal("uninstall plan omitted the JSON hook source")
	}
	if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
		t.Fatalf("uninstall: %v", failures)
	}
	if groups := codexHookFixtureGroups(t, jsonPath); !reflect.DeepEqual(groups, userGroups) {
		t.Fatalf("uninstall changed JSON user hook groups: %#v", groups)
	}
	if cfg := readCodexConfig(t, env); !reflect.DeepEqual(cfg["hooks"], trust) {
		t.Fatalf("uninstall changed user trust: %#v", cfg["hooks"])
	}
}

func TestCodexHooksOnlyLeavesMixedSourcesForUser(t *testing.T) {
	env := codexGlobalEnv(t)
	jsonPath, configPath := UserHookFiles(env.Home)
	const json = `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"fixture JSON"}]}]}}`
	const config = `[[hooks.SessionStart]]
[[hooks.SessionStart.hooks]]
type = "command"
command = "fixture TOML"
`
	writeCodexHookFixture(t, jsonPath, json)
	writeCodexHookFixture(t, configPath, config)
	var report strings.Builder
	action, err := InstallHooksOnly(&report, configPath, env, agents.ApplyOpts{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if action.Action != agents.ActionSkip || !strings.Contains(report.String(), "single representation") {
		t.Fatalf("want a skipped hook update with consolidation guidance, got %#v and %q", action, report.String())
	}
	if readCodexHookFixture(t, jsonPath) != json || readCodexHookFixture(t, configPath) != config {
		t.Fatal("mixed hook sources changed")
	}
}

func TestCodexHooksOnlyLeavesUnsafeJSONForUser(t *testing.T) {
	for _, test := range []struct {
		name string
		seed string
		want string
	}{
		{
			name: "malformed JSON",
			seed: `{"hooks":`,
			want: "fix ",
		},
		{
			name: "managed group before a user group",
			seed: `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"/old/gortex hook --agent=codex --mode=enrich","timeout":5,"statusMessage":"Loading Gortex graph orientation..."}],"matcher":"startup|resume|clear|compact"},{"hooks":[{"type":"command","command":"fixture user"}]}]}}`,
			want: "user hook positions",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := codexGlobalEnv(t)
			env.HookCommand = "gortex hook"
			jsonPath, configPath := UserHookFiles(env.Home)
			writeCodexHookFixture(t, jsonPath, test.seed)
			var report strings.Builder
			action, err := InstallHooksOnly(&report, configPath, env, agents.ApplyOpts{})
			if err != nil || action.Action != agents.ActionSkip || !strings.Contains(report.String(), test.want) {
				t.Fatalf("expected a skipped hook update with %q, got %#v %v and %q", test.want, action, err, report.String())
			}
			if readCodexHookFixture(t, jsonPath) != test.seed {
				t.Fatal("existing JSON hook source changed")
			}
			if _, err := os.Stat(configPath); !os.IsNotExist(err) {
				t.Fatalf("hooks-only unexpectedly created config.toml: %v", err)
			}
		})
	}
}

func TestCodexPreservesManuallyScopedHook(t *testing.T) {
	for _, format := range []string{"json", "toml"} {
		for _, customization := range []string{"matcher", "command_windows", "commandWindows", "timeout", "onFailure", "command", "relative command", "drive-relative command"} {
			t.Run(format+"/"+customization, func(t *testing.T) {
				env := codexGlobalEnv(t)
				env.HookCommand = "gortex hook"
				jsonPath, configPath := UserHookFiles(env.Home)
				path, encode, read := configPath, toml.Marshal, readCodexTOMLHooks
				if format == "json" {
					path, encode, read = jsonPath, json.Marshal, readCodexJSONHooks
				}
				group := codexPreToolUseHookEntry(env)
				handler := group["hooks"].([]any)[0].(map[string]any)
				switch customization {
				case "matcher":
					group["matcher"] = "^mcp__tenant__read$"
				case "command_windows", "commandWindows":
					handler[customization] = "fixture Windows override"
				case "timeout":
					handler["timeout"] = 45
				case "onFailure":
					handler["onFailure"] = "block"
				case "command":
					handler["command"] = "echo gortex hook --agent=codex"
				case "relative command":
					handler["command"] = "./tools/gortex hook --agent=codex --mode=enrich"
				case "drive-relative command":
					handler["command"] = "C:tools/gortex.exe hook --agent=codex --mode=enrich"
				}
				seed, err := encode(map[string]any{"hooks": map[string]any{"PreToolUse": []any{group}}})
				if err != nil {
					t.Fatal(err)
				}
				writeCodexHookFixture(t, path, string(seed))
				before, err := read(path)
				if err != nil {
					t.Fatal(err)
				}
				assertUserHook := func() {
					t.Helper()
					after, err := read(path)
					if err != nil {
						t.Fatal(err)
					}
					if got := preToolUseEntries(t, after); !reflect.DeepEqual(got, preToolUseEntries(t, before)) {
						t.Fatalf("user PreToolUse group changed: %#v", got)
					}
				}
				a := New()
				result, err := a.Apply(env, agents.ApplyOpts{})
				if err != nil {
					t.Fatal(err)
				}
				assertUserHook()
				if !strings.Contains(strings.Join(result.Warnings, " "), "PreToolUse") {
					t.Fatalf("install did not report the user-authored Gortex hook: %v", result.Warnings)
				}
				if _, err := a.Apply(env, agents.ApplyOpts{Force: true}); err != nil {
					t.Fatal(err)
				}
				assertUserHook()
				if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
					t.Fatalf("uninstall: %v", failures)
				}
				assertUserHook()
			})
		}
	}
}

func TestCodexOwnsGeneratedSuffixedBinary(t *testing.T) {
	for _, command := range []string{
		"/opt/bin/gortex.dev hook",
		"'/opt/fixture tools/gortex.dev' hook",
		"'C:/Program Files/Gortex/gortex.exe' hook",
		"'//fixture-share/Program Files/Gortex/gortex.dev' hook",
	} {
		t.Run(command, func(t *testing.T) {
			env := codexGlobalEnv(t)
			env.HookCommand = command
			a := New()
			if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
				t.Fatal(err)
			}
			config := codexConfigPath(env)
			assertCodexHookFixtureSource(t, env.Home, config)
			if _, failures := a.RemoveGlobal(env, agents.ApplyOpts{}); len(failures) != 0 {
				t.Fatalf("uninstall: %v", failures)
			}
			if got := Inspect(env.Home).HookCountIn(config); got != 0 {
				t.Fatalf("%d generated hooks remained after uninstall", got)
			}
		})
	}
}

func TestCodexUninstallReportsHookRetainedForTrust(t *testing.T) {
	env := codexGlobalEnv(t)
	env.HookCommand = "gortex hook"
	jsonPath, _ := UserHookFiles(env.Home)
	userGroup := map[string]any{"matcher": "startup", "hooks": []any{map[string]any{"type": "command", "command": "fixture user hook"}}}
	seed, err := json.Marshal(map[string]any{"hooks": map[string]any{"SessionStart": []any{codexSessionStartHookEntry(env), userGroup}}})
	if err != nil {
		t.Fatal(err)
	}
	writeCodexHookFixture(t, jsonPath, string(seed))
	if got := GlobalArtifacts(env.Home); !slices.Equal(got, []string{jsonPath}) {
		t.Fatalf("uninstall preview omitted the retained hook source: %v", got)
	}
	removed, failures := New().RemoveGlobal(env, agents.ApplyOpts{})
	if removed != 0 || !strings.Contains(strings.Join(failures, " "), "user hook positions") {
		t.Fatalf("uninstall removed=%d failures=%v, want the retained hook reason", removed, failures)
	}
	if got := readCodexHookFixture(t, jsonPath); got != string(seed) {
		t.Fatal("uninstall modified the JSON hook source")
	}
}

func assertCodexHookFixtureSource(t *testing.T, profile, wantedPath string) {
	t.Helper()
	state := Inspect(profile)
	for _, event := range HookEvents {
		if state.Hooks[event] != 1 {
			t.Errorf("event %s has %d Gortex hooks, want 1", event, state.Hooks[event])
		}
	}
	if count := state.HookCountIn(wantedPath); count != len(HookEvents) {
		t.Fatalf("%s has %d Gortex hooks, want %d", wantedPath, count, len(HookEvents))
	}
}

func writeCodexHookFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readCodexHookFixture(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func codexHookFixtureGroups(t *testing.T, path string) []any {
	t.Helper()
	root := agentstest.ReadJSON(t, path)
	return sessionStartEntries(t, root)
}
