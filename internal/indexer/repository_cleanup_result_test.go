//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/zzet/gortex/internal/reconcile"
)

func TestRepositoryCleanupPendingPreservesDurableWriteFailure(t *testing.T) {
	writeFailure := errors.New("journal write failure")
	for _, test := range []struct {
		name      string
		err       error
		pending   bool
		wantError error
	}{
		{"direct", ErrRepositoryCleanupPending, true, nil},
		{"wrapped", fmt.Errorf("graph: %w", ErrRepositoryCleanupPending), true, nil},
		{"nested pending", errors.Join(ErrRepositoryCleanupPending, errors.Join(fmt.Errorf("nested: %w", ErrRepositoryCleanupPending))), true, nil},
		{"joined write failure", errors.Join(ErrRepositoryCleanupPending, writeFailure), true, writeFailure},
		{"ordinary write failure", writeFailure, false, writeFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			out, err := repositoryCleanupUntrackResult(UntrackResult{Prefix: "repo"}, test.err)
			if out.Prefix != "repo" || out.Pending != test.pending {
				t.Fatalf("result=%+v", out)
			}
			if test.wantError == nil && err != nil {
				t.Fatalf("pure deferral became error: %v", err)
			}
			if test.wantError != nil && !errors.Is(err, test.wantError) {
				t.Fatalf("durable failure suppressed: %v", err)
			}
		})
	}
}

func TestRepositoryCleanupRetryWaitsForOuterAttemptAndOwnedDrain(t *testing.T) {
	state := &repositoryCleanupState{graphID: "graph", initialized: true, attemptDone: make(chan struct{}), waitReady: make(chan struct{})}
	runtime := &repositoryCleanupRuntime{states: map[string]*repositoryCleanupState{"graph": state}, wake: make(chan struct{}, 1)}
	lifecycle := &CheckoutLifecycle{repositoryCleanup: runtime}
	hooks := cleanupHooks{l: lifecycle}
	finish, err := hooks.BeginGraphCleanupAttempt(context.Background(), "graph")
	if err != nil || finish == nil {
		t.Fatalf("capture completion: finish_nil=%v err=%v", finish == nil, err)
	}
	close(state.waitReady)
	if runtime.actionable(lifecycle.repositoryCleanupHeldFor) {
		t.Fatal("drain completion raced outer journal persistence")
	}
	finish()
	if !runtime.actionable(lifecycle.repositoryCleanupHeldFor) {
		t.Fatal("completed outer attempt did not become retryable")
	}
	select {
	case <-runtime.wake:
	default:
		t.Fatal("missing targeted first wake")
	}
	for n := 0; n < 100; n++ {
		finish()
	}
	select {
	case <-runtime.wake:
		t.Fatal("retry completion created a self-wake loop")
	default:
	}
}

func TestRepositoryCleanupPartialInitializationRemainsRetryable(t *testing.T) {
	state := &repositoryCleanupState{graphID: "graph", attemptDone: make(chan struct{}), waitReady: make(chan struct{})}
	runtime := &repositoryCleanupRuntime{states: map[string]*repositoryCleanupState{"graph": state}}
	notHeld := (&CheckoutLifecycle{}).repositoryCleanupHeldFor
	if runtime.actionable(notHeld) {
		t.Fatal("partial close retried before original journal write")
	}
	close(state.attemptDone)
	if !runtime.actionable(notHeld) {
		t.Fatal("partial close failure has no retry owner")
	}
}

// TestRepositoryCleanupHoldOnlyCoversConfigRemovingCauses keeps the startup
// hold to untracks, forgets and reload removals. A cleanup whose cause keeps
// the configuration entry (an availability or reconcile teardown) is recorded
// again as soon as it finishes, and a demotion runs its own config step from
// resumeModeTransitions through evictRepoChecked during Seed; both are left
// out of the hold.
//
// Revert-red: drop the unhold in BeginGraphCleanupAttempt and the kept-config
// or demotion graph stays held.
func TestRepositoryCleanupHoldOnlyCoversConfigRemovingCauses(t *testing.T) {
	for _, test := range []struct {
		cause    string
		wantHeld bool
	}{
		{reconcile.CauseUntrack, true},
		{reconcile.CauseForget, true},
		{reconcile.CauseReloadRemoved, true},
		{reconcile.CauseDemotion, false},
		{reconcile.CauseReconcileAvailability, false},
		{reconcile.CauseReconcileRemoval, false},
	} {
		t.Run(test.cause, func(t *testing.T) {
			state := &repositoryCleanupState{graphID: "graph", initialized: true, attemptDone: make(chan struct{}), waitReady: make(chan struct{})}
			runtime := &repositoryCleanupRuntime{states: map[string]*repositoryCleanupState{"graph": state}, wake: make(chan struct{}, 1)}
			lifecycle := &CheckoutLifecycle{repositoryCleanup: runtime, repositoryCleanupHeld: map[string]string{"graph": "repo"}}
			if _, err := (cleanupHooks{l: lifecycle}).BeginGraphCleanupAttempt(context.Background(), "graph", test.cause); err != nil {
				t.Fatalf("begin attempt: %v", err)
			}
			if got := lifecycle.repositoryCleanupHeldFor("graph"); got != test.wantHeld {
				t.Fatalf("cause %q: held=%v, want %v", test.cause, got, test.wantHeld)
			}
		})
	}
}
