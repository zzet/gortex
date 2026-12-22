package indexer

import (
	"context"
	"errors"
	"github.com/zzet/gortex/internal/graph"
)

type endpointDeclarationReader struct {
	*endpointReplayRowsReader
	declarationCalls int
	fullCalls        int
}

func (r *endpointDeclarationReader) VisitNodeDeclarationsByNamesContext(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	r.declarationCalls++
	return r.visit(ctx, names, yield)
}
func (r *endpointDeclarationReader) VisitNodesByNamesContext(context.Context, []string, func(*graph.Node) bool) error {
	r.fullCalls++
	return errors.New("endpoint replay requested unconsumed full metadata")
}
