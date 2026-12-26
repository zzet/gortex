// eval_quality.go — `gortex eval quality tune` subcommand. Thin CLI
// veneer over internal/eval/quality; the actual analysis logic lives
// there so tests don't need cobra.
package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/eval/quality"
)

var evalQualityCmd = &cobra.Command{
	Use:   "quality",
	Short: "Measurement infrastructure: rerank weight tuning",
	Long: `Surface-level analysis over the retrieval substrate:

  tune        — propose per-signal rerank weight adjustments based
                on the feedback log; operator decides whether to apply`,
}

func init() {
	evalCmd.AddCommand(evalQualityCmd)

	evalQualityCmd.AddCommand(evalQualityTuneCmd)
}

// --- tune -----------------------------------------------------------

var evalQualityTuneCmd = &cobra.Command{
	Use:   "tune",
	Short: "Propose per-signal rerank weight adjustments from the feedback log (suggestion only; operator decides)",
	RunE: func(cmd *cobra.Command, _ []string) error {
		out := cmd.OutOrStdout()
		// The feedback log is exposed via the `feedback` MCP tool;
		// a future CLI integration would pull it in. For now,
		// surface the tuning API + emit an empty-state report.
		rows := quality.SuggestWeights(nil, 1.0)
		md := quality.RenderTuningMarkdown(rows)
		fmt.Fprintln(out, md)
		fmt.Fprintln(out)
		fmt.Fprintln(out, "_The tuner ships as `quality.SuggestWeights(rows, nudge)` — wire the rows from your feedback log (`feedback action:query`) and pipe the markdown into a PR for review._")
		return nil
	},
}
