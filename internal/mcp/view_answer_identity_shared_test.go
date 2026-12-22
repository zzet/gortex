package mcp

import (
	"context"
	"sync/atomic"

	"github.com/zzet/gortex/internal/indexer"
)

// provingFreshnessWaiter is the lifecycle's two halves: the proof and the
// ticket.
type provingFreshnessWaiter struct {
	*fakeFreshnessWaiter
	proofs atomic.Int32
	prove  func(checkoutID, root string) (indexer.CheckoutFreshProof, error)
}

func (p *provingFreshnessWaiter) ProveCheckoutFresh(_ context.Context, checkoutID, root string) (indexer.CheckoutFreshProof, error) {
	p.proofs.Add(1)
	return p.prove(checkoutID, root)
}
