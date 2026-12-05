package indexer

import "context"

// PublicationWaitSnapshot identifies the last explicitly instrumented wait.
// Waiting distinguishes a current blocker from a wait already left when the
// deadline firewall takes its snapshot; the latter is not causal attribution.
type PublicationWaitSnapshot struct {
	CheckoutID    string `json:"checkout_id"`
	BlockingPhase string `json:"blocking_phase"`
	Waiting       bool   `json:"waiting"`
}

// BeginPublicationWait records a queue boundary on the request's existing
// phase collector. Requests without a collector incur no state allocation.
func BeginPublicationWait(ctx context.Context, checkoutID, phase string) func() {
	stamps := PublicationStampsFrom(ctx)
	if stamps == nil {
		return func() {}
	}
	wait := &PublicationWaitSnapshot{CheckoutID: checkoutID, BlockingPhase: phase, Waiting: true}
	stamps.mu.Lock()
	stamps.checkoutID = checkoutID
	stamps.wait = wait
	stamps.mu.Unlock()
	return func() { stamps.mu.Lock(); wait.Waiting = false; stamps.mu.Unlock() }
}

// PublicationWaitFrom returns a race-safe copy, including a completed wait if
// the worker unwound just before the deadline response was constructed.
func PublicationWaitFrom(ctx context.Context) PublicationWaitSnapshot {
	stamps := PublicationStampsFrom(ctx)
	if stamps == nil {
		return PublicationWaitSnapshot{BlockingPhase: "not_observed"}
	}
	stamps.mu.Lock()
	defer stamps.mu.Unlock()
	if stamps.wait != nil {
		return *stamps.wait
	}
	return PublicationWaitSnapshot{CheckoutID: stamps.checkoutID, BlockingPhase: "not_observed"}
}
