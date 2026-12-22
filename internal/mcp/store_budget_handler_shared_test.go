package mcp

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

type handlerBudgetStore struct {
	graph.Store
	budgetRead  bool
	legacyReads int
}

func (s *handlerBudgetStore) WithFileEditingContextReader(ctx context.Context, _ func(context.Context, graph.FileEditingContextRows) error) error {
	deadline, ok := ctx.Deadline()
	s.budgetRead = ok && time.Until(deadline) <= 30*time.Millisecond
	<-ctx.Done()
	return ctx.Err()
}

func (s *handlerBudgetStore) GetFileNodes(path string) []*graph.Node {
	s.legacyReads++
	return s.Store.GetFileNodes(path)
}
