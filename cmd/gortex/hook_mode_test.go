package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents/claudecode"
)

func TestResolveHookMode(t *testing.T) {
	cases := []struct {
		name        string
		flag        string
		flagSet     bool
		notPlugin   bool
		env         string
		agent       string
		want        string
		wantWarning bool
	}{
		{name: "nothing set keeps default", want: ""},
		{name: "env selects enrich", env: "enrich", want: "enrich"},
		{name: "env selects consult-unlock", env: "consult-unlock", want: "consult-unlock"},
		{name: "env selects nudge", env: "nudge", want: "nudge"},
		{name: "env selects deny", env: "deny", want: "deny"},
		{name: "env is trimmed and case-folded", env: "  Enrich ", want: "enrich"},
		{name: "whitespace-only env keeps default", env: "   ", want: ""},
		{name: "explicit flag wins over env", flag: "nudge", flagSet: true, env: "enrich", want: "nudge"},
		{name: "explicit empty flag wins over env", flag: "", flagSet: true, env: "enrich", want: ""},
		{name: "explicit flag is not checked against env", flag: "deny", flagSet: true, env: "bogus", want: "deny"},
		{name: "invalid env warns and keeps default", env: "bogus", want: "", wantWarning: true},
		{name: "codex posture rejected for claude", env: "rewrite", want: "", wantWarning: true},
		{name: "claude agent name uses claude postures", env: "enrich", agent: "claude", want: "enrich"},
		{name: "codex accepts rewrite", env: "rewrite", agent: "codex", want: "rewrite"},
		{name: "codex rejects consult-unlock", env: "consult-unlock", agent: "codex", want: "", wantWarning: true},
		// `gortex install --hook-mode deny` writes a bare `gortex hook`
		// (no --mode, no plugin marker); it must stay in deny.
		{name: "installed deny hook ignores env", env: "enrich", notPlugin: true, want: ""},
		{name: "installed hook ignores invalid env silently", env: "bogus", notPlugin: true, want: ""},
		{name: "installed nudge hook ignores env", flag: "nudge", flagSet: true, env: "enrich", notPlugin: true, want: "nudge"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, warning := resolveHookMode(tc.flag, tc.flagSet, !tc.notPlugin, hookModeEnv, tc.env, tc.agent)
			if got != tc.want {
				t.Errorf("mode = %q, want %q", got, tc.want)
			}
			if tc.wantWarning {
				if !strings.Contains(warning, "GORTEX_HOOK_MODE") || !strings.Contains(warning, tc.env) {
					t.Errorf("warning = %q, want it to name GORTEX_HOOK_MODE and %q", warning, tc.env)
				}
			} else if warning != "" {
				t.Errorf("unexpected warning %q", warning)
			}
		})
	}
}

// TestHookModeEnvIsReadForPluginHooksOnly checks who gets to use
// GORTEX_HOOK_MODE. `gortex install --hook-mode deny` writes a bare
// `gortex hook`, which must stay in the deny default even when it inherits
// CLAUDE_PLUGIN_ROOT from a process that a plugin started.
func TestHookModeEnvIsReadForPluginHooksOnly(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wrapper    string
		pluginRoot string
		want       string
	}{
		{name: "installed hook"},
		{name: "installed hook below a plugin process", pluginRoot: "/plugins/gortex"},
		{name: "plugin hook", args: []string{claudecode.PluginHookMarker}, want: "enrich"},
		{name: "plugin hook of an older plugin", wrapper: "1", want: "enrich"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(hookModeEnv, "enrich")
			t.Setenv("GORTEX_HOOK_PLUGIN", tc.wrapper)
			t.Setenv("CLAUDE_PLUGIN_ROOT", tc.pluginRoot)
			mode, warning := resolveHookMode("", false, hookFromPlugin(tc.args), hookModeEnv, os.Getenv(hookModeEnv), "")
			if mode != tc.want || warning != "" {
				t.Errorf("mode = %q, warning = %q; want mode %q", mode, warning, tc.want)
			}
		})
	}
}

// TestPluginHookModeSetting checks which setting a plugin hook takes its
// posture from. GORTEX_HOOK_MODE predates the plugin's hook_mode option, so a
// value people already export has to win.
func TestPluginHookModeSetting(t *testing.T) {
	cases := []struct {
		name, env, option, wantSetting, wantMode string
		wantWarning                              bool
	}{
		{name: "neither", wantSetting: hookModeEnv},
		{name: "option", option: "enrich", wantSetting: hookModeOptionEnv, wantMode: "enrich"},
		{name: "variable wins over the option", env: "nudge", option: "deny", wantSetting: hookModeEnv, wantMode: "nudge"},
		{name: "blank variable leaves the option", env: "  ", option: "enrich", wantSetting: hookModeOptionEnv, wantMode: "enrich"},
		{name: "invalid option warns by its own name", option: "bogus", wantSetting: hookModeOptionEnv, wantWarning: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(hookModeEnv, tc.env)
			t.Setenv(hookModeOptionEnv, tc.option)
			setting, value := pluginHookModeSetting()
			if setting != tc.wantSetting {
				t.Errorf("setting = %q, want %q", setting, tc.wantSetting)
			}
			mode, warning := resolveHookMode("", false, true, setting, value, "")
			if mode != tc.wantMode {
				t.Errorf("mode = %q, want %q", mode, tc.wantMode)
			}
			if tc.wantWarning != strings.Contains(warning, tc.wantSetting) {
				t.Errorf("warning = %q, want one naming %s: %v", warning, tc.wantSetting, tc.wantWarning)
			}
			// A hook written by `gortex install` ignores both.
			if mode, warning := resolveHookMode("", false, false, setting, value, ""); mode != "" || warning != "" {
				t.Errorf("installed hook: mode = %q, warning = %q; want neither", mode, warning)
			}
		})
	}
}

// TestHookAcceptsPluginMarker pins what the marker relies on: `gortex hook`
// takes an extra argument. With a validator every plugin hook would fail.
func TestHookAcceptsPluginMarker(t *testing.T) {
	cmd, args, err := rootCmd.Find([]string{"hook", claudecode.PluginHookMarker})
	if err != nil {
		t.Fatal(err)
	}
	if cmd != hookCmd || !slices.Equal(args, []string{claudecode.PluginHookMarker}) {
		t.Fatalf("found %q with args %v", cmd.CommandPath(), args)
	}
	if err := cmd.ValidateArgs(args); err != nil {
		t.Fatal(err)
	}
}
