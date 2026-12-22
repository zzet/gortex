package mcp

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/config"
)

// A value snapshot belongs to the source operation, including every physical
// file and publication admission in a frontier. Configuration cannot change it
// between writes or while an admitted ticket is completing.
type sourceAckPolicy struct {
	owner     *Server
	mode      config.EditAckMode
	freshness requestFreshness
}

type sourceAckPolicyKey struct{}

func (s *Server) sourceAckPolicy(ctx context.Context) sourceAckPolicy {
	if policy, ok := ctx.Value(sourceAckPolicyKey{}).(sourceAckPolicy); ok && policy.owner == s {
		return policy
	}
	mode := s.editAckMode
	if mode == "" {
		mode = config.EditAckLocal
	}
	return sourceAckPolicy{owner: s, mode: mode}
}

func (p sourceAckPolicy) local() bool {
	return p.mode == config.EditAckLocal && !p.freshness.requireFresh
}

// Explicit tier waits reuse the single freshness producer. They never turn a
// file/relations stamp into whole-patch completion, and own no source locks.
func (s *Server) awaitSourceAckTier(ctx context.Context, policy sourceAckPolicy, paths []string, published <-chan struct{}, sourceReceipts ...*mutationReceipt) error {
	return s.awaitSourceAckTierUntil(ctx, policy, paths, published, policy.freshness.effectiveDeadline(time.Now(), ctx), sourceReceipts...)
}

func (s *Server) awaitSourceAckTierUntil(ctx context.Context, policy sourceAckPolicy, paths []string, published <-chan struct{}, deadline time.Time, sourceReceipts ...*mutationReceipt) error {
	scope := policy.freshness.scope
	if scope == "" {
		scope = "file"
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	resumeIntent := suspendSourceMutationWriteIntent(ctx)
	defer resumeIntent()
	check := func() relationFreshness {
		label := s.freshnessFor(waitCtx, scope, nil, paths)
		// An unstarted watcher cannot contribute this exact receipt to its
		// tier list. Wait for the real reconcile when no earlier file tier
		// was proved, without comparing its ownership to watcher generations.
		if scope != "file" || !label.projected {
			for _, receipt := range sourceReceipts {
				if receipt.batchPending == nil && receipt.reconcileCommitSeq == 0 {
					continue
				}
				outcome := receipt.outcome(true)
				if receipt.batchPending != nil && !outcome.Pending && (outcome.Err != nil || !outcome.Reindexed) {
					label.state = "failed" // only the owning ACK observes this terminal result
					break
				}
				if outcome.Pending {
					label.state = "pending"
				}
			}
		}
		return label
	}
	label := check()
	if label.state == "" || label.state == "failed" || !deadline.After(time.Now()) {
		return editGateCheckoutACKSeed(ctx, s)
	}
	lap := s.beginAcknowledgementLap(ctx, editAckReindexWait)
	defer lap.finish()
	if err := editGateACKSeed(ctx, s); err != nil {
		return err
	}
	if !s.releaseDispatchSlotForWait(waitCtx, published) {
		return nil
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		label = check()
		if label.state == "" || label.state == "failed" {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
