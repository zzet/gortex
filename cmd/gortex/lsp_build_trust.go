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
// when the config cannot be read.
func currentLSPBuildTrust(root string) string {
	gc, err := config.LoadGlobal()
	if err != nil || gc == nil {
		return config.LSPBuildTrustModeOff
	}
	return gc.LSPBuildTrustMode(root)
}

// applyLSPBuildTrust writes a build trust mode for root into the user config
// (~/.gortex/config.yaml) and says what it did. dryRun only reports.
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
	if err := gc.SetLSPBuildTrust(mode, root); err != nil {
		return err
	}
	what := map[string]string{
		config.LSPBuildTrustModeOff:     "build-running language servers are off for " + root,
		config.LSPBuildTrustModeProject: "build-running language servers are on for " + root,
		config.LSPBuildTrustModeGlobal:  "build-running language servers are on for every repository",
	}[mode]
	if dryRun {
		fmt.Fprintf(w, "[dry-run] would record in %s: %s\n", gc.ConfigPath(), what)
		return nil
	}
	if err := gc.Save(); err != nil {
		return err
	}
	fmt.Fprintf(w, "  %s (recorded in %s; restart the daemon to apply it to servers already running)\n", what, gc.ConfigPath())
	return nil
}

var configLSPBuildTrustCmd = &cobra.Command{
	Use:   "lsp-build-trust [off|project|global|status] [path]",
	Short: "Turn language servers that run project build code on or off",
	Long: lspBuildTrustBenefit + "\n\n" + lspBuildTrustRisk + `

Modes:
  status   show the setting for path (default: the current directory)
  off      turn them off for path, and clear the setting for every repository
  project  turn them on for path and everything below it
  global   turn them on for every repository

The setting lives in your own config (~/.gortex/config.yaml, lsp.build_trust),
which a repository's .gortex.yaml cannot change and agent sessions cannot
write. Each server's GORTEX_LSP_<SERVER>_TRUST_BUILD variable, or
GORTEX_LSP_TRUST_BUILD for all of them, in the daemon's environment turns it
on as well.`,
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
			fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", abs, currentLSPBuildTrust(abs))
			if servers := lspBuildServersOnPath(); len(servers) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "installed: %s\n", strings.Join(servers, ", "))
			}
			return nil
		}
		return applyLSPBuildTrust(cmd.OutOrStdout(), mode, abs, false)
	},
}

func init() {
	configCmd.AddCommand(configLSPBuildTrustCmd)
}
