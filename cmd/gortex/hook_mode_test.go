package main

import (
	"strings"
	"testing"
)

func TestResolveHookMode(t *testing.T) {
	cases := []struct {
		name        string
		flag        string
		flagSet     bool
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, warning := resolveHookMode(tc.flag, tc.flagSet, tc.env, tc.agent)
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
