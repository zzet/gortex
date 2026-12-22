package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

func selectExploreCausalConsumerTargetForTest(
	task string,
	targets []exploreTarget,
	reader graph.Reader,
) (exploreCausalChangeCandidate, bool) {
	return selectExploreCausalConsumerTarget(context.Background(), task, targets, reader)
}
