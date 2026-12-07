package main

import (
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/zzet/gortex/internal/config"
)

func init() { rootCmd.AddCommand(newFileGrantCmd()) }

func newFileGrantCmd() *cobra.Command {
	// Inspecting one path must not migrate profiles, refresh agent files, or write telemetry.
	inspectOnly := func(*cobra.Command, []string) {}
	return &cobra.Command{
		PersistentPreRun:  inspectOnly,
		PersistentPostRun: inspectOnly,
		Use:               "file-grant <absolute-path>",
		Short:             "Print an exact file grant for an operator's repository configuration",
		Args:              cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			grant, err := config.InspectFileGrant(args[0])
			if err != nil {
				return err
			}
			return yaml.NewEncoder(cmd.OutOrStdout()).Encode([]config.FileGrant{grant})
		},
	}
}
