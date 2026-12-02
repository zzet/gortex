package codex

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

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
			seed: `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"gortex hook --agent=codex --mode=enrich"}]},{"hooks":[{"type":"command","command":"fixture user"}]}]}}`,
			want: "user hook positions",
		},
		{
			name: "user command resembling Gortex",
			seed: `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo gortex hook --agent=codex"}]}]}}`,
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
