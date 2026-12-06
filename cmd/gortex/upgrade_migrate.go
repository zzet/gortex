package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/claudecode"
	"github.com/zzet/gortex/internal/agents/ohmypi"
	"github.com/zzet/gortex/internal/agents/opencode"
	"github.com/zzet/gortex/internal/agents/pi"
)

// upgrade_migrate.go re-applies agent configuration after a successful binary
// upgrade.
//
// Config shapes drift between releases — an MCP stanza gains a field, a hook
// command changes, an instructions block is rewritten. Until now the only
// thing that noticed was `gortex doctor`, which told the user to go run
// `gortex install`. That reads as a chore handed back: upgrading is exactly
// when the configs should be brought current, and the user already asked for
// the new version by running this command.
//
// Two constraints shape the implementation.
//
// First, the migration must run from the NEW binary. This process is the old
// one — the package manager replaced the file underneath it — so re-applying
// adapters in-process would faithfully write the shapes we are trying to
// migrate away from. We re-exec instead.
//
// Second, re-applying can rewrite a hook definition, and Codex records trust
// against each hook's hash: a changed hook is skipped until the user
// re-approves it in /hooks. Silently re-trusting is not an option, so the
// migration deliberately runs through `gortex install`, whose summary already
// carries that notice, rather than a bespoke quieter migrator.

// upgradeNoMigrate opts out of the post-upgrade config refresh.
var upgradeNoMigrate bool

// upgradeMigrateCommand builds the re-exec. A package var so tests can assert
// on the invocation without running an installer.
var upgradeMigrateCommand = func(ctx context.Context, bin string) *exec.Cmd {
	return exec.CommandContext(ctx, bin, "install", "--yes", "--upgrade-migration")
}

// upgradeInstallEnv preserves the posture in the host's own config.
func upgradeInstallEnv(name string, env agents.Env) agents.Env {
	claude, haveClaude := claudecode.InstalledHookMode(env.Home)
	openCode, haveOpenCode := opencode.InstalledHookMode(env.Home)
	if name == ohmypi.Name {
		return ohmypi.PreserveHookSettings(env)
	}
	switch {
	case name == claudecode.Name && haveClaude:
		env.HookMode = claude
	case name == opencode.Name && haveOpenCode:
		env.HookMode = openCode
	case haveClaude && (!haveOpenCode || claude == openCode):
		env.HookMode = claude
	case haveOpenCode && !haveClaude:
		env.HookMode = openCode
	}
	if name == pi.Name {
		// Pi persists its own sidecar, including independent hook opt-outs.
		var config struct {
			Mode    string `json:"hook_mode"`
			Enforce *bool  `json:"enforce"`
		}
		if data, err := os.ReadFile(pi.GlobalSidecarPath(env.Home)); err == nil && json.Unmarshal(data, &config) == nil {
			env.HookMode = config.Mode
			if env.HookMode == "" {
				env.HookMode = "deny"
			}
			if config.Enforce != nil {
				env.InstallHooks = *config.Enforce
			}
		}
	}
	return env
}

// resolveUpgradedBinary finds the gortex that the upgrade just installed.
// PATH first: `go install` can land the new binary somewhere other than where
// the old one ran from, and re-execing the stale path would migrate using the
// very code we replaced. os.Executable is the fallback for the common case
// where the package manager overwrote the file in place.
func resolveUpgradedBinary() (string, error) {
	if p, err := exec.LookPath("gortex"); err == nil {
		if abs, aerr := filepath.Abs(p); aerr == nil {
			return abs, nil
		}
		return p, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate the upgraded gortex binary: %w", err)
	}
	return exe, nil
}

// migrateAgentConfigs re-applies every detected adapter's user-level config
// with the freshly installed binary. Best-effort by design: the upgrade
// itself has already succeeded, so a migration that cannot run is a warning
// with a manual command, never a failed upgrade.
func migrateAgentConfigs(ctx context.Context, out, errw io.Writer) {
	bin, err := resolveUpgradedBinary()
	if err != nil {
		fmt.Fprintf(errw, "warning: %v — run `gortex install` to refresh agent config.\n", err)
		return
	}

	fmt.Fprintln(out, "\nRefreshing agent configuration with the new binary:")
	cmd := upgradeMigrateCommand(ctx, bin)
	cmd.Stdout, cmd.Stderr = out, errw
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(errw, "warning: agent config refresh failed (%v) — run `gortex install` by hand.\n", err)
	}
}

const upgradeFollowUpReindex = "gortex call workspace_admin --arg operation=reindex"

// upgradeFollowUps renders what still has to happen after the binary lands.
// The reindex advisory is unconditional (a new binary may carry newer
// extractors, so an indexed graph can be stale). The config step is listed
// only when we did not just perform it.
func upgradeFollowUps(out io.Writer, ran, migrated bool) {
	var steps []string
	if !migrated {
		// Either a dry run (we only printed the upgrade command) or --no-migrate.
		steps = append(steps, "gortex install    # refresh agent config for the new version")
	}
	steps = append(steps, upgradeFollowUpReindex+"    # run from the repo to pick up extractor changes")

	lead := "After upgrading:"
	if ran {
		lead = "Next:"
	}
	fmt.Fprintf(out, "\n%s\n", lead)
	for _, s := range steps {
		fmt.Fprintf(out, "  %s\n", s)
	}
}

// upgradeMigrationSkipped explains a --no-migrate run so the omission is
// visible rather than silent.
func upgradeMigrationSkipped(out io.Writer) {
	fmt.Fprintln(out, "\nSkipping the agent config refresh (--no-migrate).")
}

// postUpgradeSteps runs what has to happen once the new binary is on disk and
// reports whether the config refresh was performed. Split out from runUpgrade
// so the decision is testable without a real install method, a real release
// check, or a real package manager.
func postUpgradeSteps(ctx context.Context, out, errw io.Writer, noMigrate bool) bool {
	if noMigrate {
		upgradeMigrationSkipped(out)
		return false
	}
	migrateAgentConfigs(ctx, out, errw)
	return true
}
