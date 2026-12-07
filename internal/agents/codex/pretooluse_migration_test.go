package codex

import (
	"os"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/agents"
)

func TestCodexPreToolUseMigrationPreservesCoLocatedUserHandlers(t *testing.T) {
	managed := `
[[hooks.PreToolUse.hooks]]
type = "command"
command = "` + testCodexHookCommand + `"
timeout = 5
statusMessage = "Loading Gortex Bash guidance..."
`
	user := `
[[hooks.PreToolUse.hooks]]
type = "command"
command = "echo colocated-user-pretooluse"
statusMessage = "User PreToolUse"
`
	for _, tt := range []struct {
		name     string
		handlers string
		force    bool
	}{
		{name: "managed first", handlers: managed + user},
		{name: "user first", handlers: user + managed},
		{name: "force", handlers: managed + user, force: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := codexGlobalEnv(t)
			path := codexConfigPath(env)
			seed := `[[hooks.PreToolUse]]
matcher = "^Bash$"
` + tt.handlers
			if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
				t.Fatalf("seed config: %v", err)
			}

			before := preToolUseEntries(t, readCodexConfig(t, env))
			for _, opts := range []agents.ApplyOpts{{Force: tt.force}, {}} {
				if _, err := InstallHooksOnly(env.Stderr, path, env, opts); err != nil {
					t.Fatalf("apply mixed PreToolUse group: %v", err)
				}
				if got := preToolUseEntries(t, readCodexConfig(t, env)); !reflect.DeepEqual(got, before) {
					t.Fatalf("co-located user and Gortex handlers changed: %#v", got)
				}
			}
		})
	}
}

func TestCodexPreToolUseMigrationCollapsesCoLocatedManagedHandlers(t *testing.T) {
	const staleCommand = "/stale/gortex hook --agent=codex --mode=enrich"
	current := `
[[hooks.PreToolUse.hooks]]
type = "command"
command = "` + testCodexHookCommand + `"
timeout = 5
statusMessage = "Loading Gortex tool guidance..."
`
	stale := `
[[hooks.PreToolUse.hooks]]
type = "command"
command = "` + staleCommand + `"
timeout = 5
statusMessage = "Loading Gortex tool guidance..."
`
	for _, tt := range []struct {
		name     string
		handlers string
		force    bool
	}{
		{name: "duplicate current", handlers: current + current},
		{name: "current then stale", handlers: current + stale},
		{name: "stale then current", handlers: stale + current},
		{name: "force duplicate current", handlers: current + current, force: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := codexGlobalEnv(t)
			path := codexConfigPath(env)
			seed := `[[hooks.PreToolUse]]
matcher = ".*"
` + tt.handlers
			if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
				t.Fatalf("seed config: %v", err)
			}

			assertNormalized := func(stage string, cfg map[string]any) {
				t.Helper()
				if count := codexPreToolUseManagedHandlerCount(t, cfg); count != 1 {
					t.Fatalf("%s managed handler invocations=%d want 1: %#v", stage, count, preToolUseEntries(t, cfg))
				}
				if count := hookMatcherCommandCount(t, cfg, "PreToolUse", codexPreToolUseMatcher, testCodexHookCommand); count != 1 {
					t.Fatalf("%s current match-all handler count=%d want 1: %#v", stage, count, preToolUseEntries(t, cfg))
				}
				if hasHookCommand(t, cfg, "PreToolUse", staleCommand) {
					t.Fatalf("%s stale managed handler survived: %#v", stage, preToolUseEntries(t, cfg))
				}
				assertGortexPreToolUseHooks(t, cfg)
			}

			if _, err := InstallHooksOnly(env.Stderr, path, env, agents.ApplyOpts{Force: tt.force}); err != nil {
				t.Fatalf("collapse co-located managed handlers: %v", err)
			}
			assertNormalized("initial migration", readCodexConfig(t, env))

			if _, err := InstallHooksOnly(env.Stderr, path, env, agents.ApplyOpts{}); err != nil {
				t.Fatalf("reapply hooks: %v", err)
			}
			assertNormalized("idempotent reapply", readCodexConfig(t, env))
		})
	}
}

func codexPreToolUseManagedHandlerCount(t *testing.T, cfg map[string]any) int {
	t.Helper()
	count := 0
	for _, entry := range preToolUseEntries(t, cfg) {
		group, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		handlers, ok := codexHookList(group["hooks"])
		if !ok {
			continue
		}
		for _, handler := range handlers {
			fields, ok := handler.(map[string]any)
			if !ok {
				continue
			}
			command, _ := fields["command"].(string)
			if codexCommandInvokesCodexHook(command) {
				count++
			}
		}
	}
	return count
}
