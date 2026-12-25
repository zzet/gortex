package main

import (
	"os"
	"strings"
	"testing"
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
			got, warning := resolveHookMode(tc.flag, tc.flagSet, !tc.notPlugin, tc.env, tc.agent)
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

// TestInstalledDenyHookIgnoresHookModeEnv runs the hook command the way
// `gortex install --hook-mode deny` writes it (bare `gortex hook`) with
// GORTEX_HOOK_MODE set, and checks the posture stays the deny default.
func TestInstalledDenyHookIgnoresHookModeEnv(t *testing.T) {
	t.Setenv(hookModeEnv, "enrich")
	t.Setenv(hookPluginEnv, "")
	if err := hookCmd.ParseFlags(nil); err != nil {
		t.Fatal(err)
	}
	mode, warning := resolveHookMode(hookMode, hookCmd.Flags().Changed("mode"), os.Getenv(hookPluginEnv) != "", os.Getenv(hookModeEnv), hookAgent)
	if mode != "" || warning != "" {
		t.Fatalf("installed deny hook: mode = %q, warning = %q; want default posture", mode, warning)
	}

	// Claude Code exports this to hooks that come from a plugin.
	t.Setenv("CLAUDE_PLUGIN_ROOT", "/plugins/gortex")
	mode, _ = resolveHookMode(hookMode, hookCmd.Flags().Changed("mode"), os.Getenv(hookPluginEnv) != "", os.Getenv(hookModeEnv), hookAgent)
	if mode != "enrich" {
		t.Fatalf("plugin hook: mode = %q, want enrich", mode)
	}
}
