package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/indexer"
)

type fakeCheckoutMutationLifecycle struct {
	prepare func(context.Context) error
	refresh func(context.Context) (indexer.CheckoutCycle, error)
}

func (f *fakeCheckoutMutationLifecycle) Prepare(ctx context.Context) error {
	if f.prepare != nil {
		return f.prepare(ctx)
	}
	return nil
}

func (f *fakeCheckoutMutationLifecycle) Refresh(ctx context.Context) (indexer.CheckoutCycle, error) {
	if f.refresh != nil {
		return f.refresh(ctx)
	}
	return indexer.CheckoutCycle{CommitGenerationID: 4, DirtyGenerationID: 5}, nil
}
