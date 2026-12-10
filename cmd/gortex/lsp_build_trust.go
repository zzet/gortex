package main

import (
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// lspBuildTrustBenefit and lspBuildTrustRisk are the plain-language
// explanation shown wherever the user is asked to turn build-running
// language servers on.
const (
	lspBuildTrustBenefit = "These language servers make Gortex's answers better for their languages: " +
		"cross-file references, types and diagnostics."
	lspBuildTrustRisk = "To work, they run the project's own build code — package manifests, build scripts, " +
		"compile-time code. Any agent with access to Gortex can edit a repository and then, with an ordinary " +
		"question, make one of these servers run code as you. Turn them on only for code you trust, and only " +
		"if you accept that risk."
	lspBuildTrustLater = "Off is the default. Change it later with `gortex config lsp-build-trust off|project|global [path]`."
)

// lspBuildServersOnPath lists the build-running language servers installed
// on this machine as "name (languages)", sorted.
func lspBuildServersOnPath() []string {
	var out []string
	for _, spec := range lsp.BuildRunningServers() {
		if !lsp.SpecInstalled(spec) {
			continue
		}
		out = append(out, fmt.Sprintf("%s (%s)", spec.Name, strings.Join(spec.Languages, ", ")))
	}
	sort.Strings(out)
	return out
}

// validLSPBuildTrustMode reports whether mode is an accepted setting.
func validLSPBuildTrustMode(mode string) bool {
	switch mode {
	case config.LSPBuildTrustModeOff, config.LSPBuildTrustModeProject, config.LSPBuildTrustModeGlobal:
		return true
	}
	return false
}

// currentLSPBuildTrust returns the user config's setting for root, "off"
// when the config cannot be read or is not used (userConfigInsideRepository).
func currentLSPBuildTrust(root string) string {
	gc, err := config.LoadGlobal()
	if err != nil || gc == nil || userConfigInsideRepository(gc, root) != "" {
		return config.LSPBuildTrustModeOff
	}
	return gc.LSPBuildTrustMode(root)
}

// userConfigInsideRepository returns the directory that contains the user
// config gc when it lies inside a repository — root, a repository it tracks,
// or the working directory — and so is not used for build trust or embedded
// mode; "" otherwise.
func userConfigInsideRepository(gc *config.GlobalConfig, root string) string {
	return config.UserConfigInsideRoot(gc.ConfigPath(), append(gc.ConfiguredRepoRoots(), root)...)
}

// applyLSPBuildTrust writes a build trust mode for root into the user config
// (~/.gortex/config.yaml), then reports the setting now in effect for root.
// dryRun only reports.
func applyLSPBuildTrust(w io.Writer, mode, root string, dryRun bool) error {
	if !validLSPBuildTrustMode(mode) {
		return fmt.Errorf("--lsp-build-trust: want off, project or global, got %q", mode)
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	gc, err := config.LoadGlobal()
	if err != nil {
		return err
	}
	before := gc.LSPBuildTrustMode(root)
	removed, err := gc.SetLSPBuildTrustReport(mode, root)
	if err != nil {
		return err
	}
	if dryRun {
		fmt.Fprintf(w, "[dry-run] would record in %s: build-running language servers for %s: %s\n",
			gc.ConfigPath(), root, gc.LSPBuildTrustMode(root))
		return nil
	}
	if err := gc.Save(); err != nil {
		return err
	}
	for _, r := range removed {
		if r != root {
			fmt.Fprintf(w, "  removed the trust entry for %s, which covered %s\n", r, root)
		}
	}
	fmt.Fprintf(w, "  recorded in %s\n", gc.ConfigPath())
	reportLSPBuildTrust(w, root, gc.LSPBuildTrustMode(root))
	if before != config.LSPBuildTrustModeOff && mode == config.LSPBuildTrustModeOff {
		fmt.Fprintln(w, "  servers already running keep running until the daemon restarts (`gortex daemon restart`); no new file is opened in them")
	} else if mode != config.LSPBuildTrustModeOff {
		fmt.Fprintln(w, "  applies the next time Gortex starts or uses one of these servers; no restart needed")
	}
	return nil
}

// reportLSPBuildTrust prints the setting in effect for root: the user config
// mode ("off" when that config is not used because it lies inside a
// repository), and any trust variable set in this environment, which turns
// servers on in a daemon started with it whatever the config says.
func reportLSPBuildTrust(w io.Writer, root, mode string) {
	var ignored string
	if gc, err := config.LoadGlobal(); err == nil && gc != nil {
		if inside := userConfigInsideRepository(gc, root); inside != "" {
			mode = config.LSPBuildTrustModeOff
			ignored = fmt.Sprintf("  the config %s lies inside %s; a Gortex config inside a repository is not used for build trust or embedded mode\n",
				gc.ConfigPath(), inside)
		}
	}
	fmt.Fprintf(w, "  build-running language servers for %s: %s\n", root, mode)
	fmt.Fprint(w, ignored)
	if envs := lsp.TrustBuildEnvsSet(); len(envs) > 0 {
		fmt.Fprintf(w, "  warning: %s set in this environment; a daemon started with it keeps those servers on regardless of this setting\n",
			strings.Join(envs, ", "))
	}
}

var configLSPBuildTrustCmd = &cobra.Command{
	Use:   "lsp-build-trust [off|project|global|status] [path]",
	Short: "Turn language servers that run project build code on or off",
	Long: lspBuildTrustBenefit + "\n\n" + lspBuildTrustRisk + `

Modes:
  status   show the setting for path (default: the current directory)
  off      turn them off for path: clears the global setting and removes
           every project entry covering path (a parent's included)
  project  turn them on for path and everything below it, and clear the
           global setting
  global   turn them on for every repository

Turning servers on applies the next time Gortex uses them. Turning them off
stops new files reaching them at once; a server already running keeps running
until the daemon restarts.

The setting lives in your own config (~/.gortex/config.yaml, or
$XDG_CONFIG_HOME/gortex/config.yaml, lsp.build_trust), which neither a
repository's .gortex.yaml nor a --config server file can change and agent
sessions cannot write. A config that lies inside a repository (reached through
XDG_CONFIG_HOME, HOME or a symbolic link) is not used. Each server's
GORTEX_LSP_<SERVER>_TRUST_BUILD variable, or GORTEX_LSP_TRUST_BUILD for all of
them, in the daemon's environment turns it on as well; an embedded
` + "`gortex mcp`" + ` ignores these variables.`,
	Args: cobra.RangeArgs(0, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		mode := "status"
		if len(args) > 0 {
			mode = args[0]
		}
		root := "."
		if len(args) > 1 {
			root = args[1]
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			return err
		}
		if mode == "status" {
			reportLSPBuildTrust(cmd.OutOrStdout(), abs, currentLSPBuildTrust(abs))
			fmt.Fprintf(cmd.OutOrStdout(), "  config: %s\n", config.DefaultGlobalConfigPath())
			if servers := lspBuildServersOnPath(); len(servers) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "  installed: %s\n", strings.Join(servers, ", "))
			}
			return nil
		}
		return applyLSPBuildTrust(cmd.OutOrStdout(), mode, abs, false)
	},
}

func init() {
	configCmd.AddCommand(configLSPBuildTrustCmd)
}
