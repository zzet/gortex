package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

type failedContractAnalysisRegistry struct {
	graph.Reader
	failure error
}

func (r failedContractAnalysisRegistry) LoadContractRepoProjectionContext(context.Context, string) (graph.ContractFileProjection, error) {
	return graph.ContractFileProjection{ScalarNodes: []*graph.Node{{ID: "partial", Kind: graph.KindContract}}}, r.failure
}
