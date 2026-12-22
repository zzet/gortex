package semantic

import (
	"context"
	"testing"
	"time"
)

func TestApplyFenceWithdrawWaitsForAdmittedWritesOnly(t *testing.T) {
	if release, ok := BeginApply(context.Background()); !ok {
		t.Fatal("a context without a fence must always write")
	} else {
		release()
	}
	if !AdmitApply(context.Background(), func() {}) {
		t.Fatal("a context without a fence must always write")
	}

	// The pass's compute is not waited for: with no write admitted,
	// Withdraw returns at once.
	returnsWithin(t, NewApplyFence().Withdraw, time.Second)

	// Admitted writes, under the resolve mutex or not, finish before
	// Withdraw returns, and the pass context is cancelled first.
	f := NewApplyFence()
	underMutex, ok := BeginApply(f.Context())
	if !ok {
		t.Fatal("an open fence refused a write")
	}
	admitted := make(chan struct{})
	releaseAdmitted := make(chan struct{})
	go AdmitApply(f.Context(), func() {
		close(admitted)
		<-releaseAdmitted
	})
	<-admitted
	withdrawn := make(chan struct{})
	go func() {
		f.Withdraw()
		close(withdrawn)
	}()
	select {
	case <-f.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("Withdraw did not cancel the pass context")
	}
	// A write under the resolve mutex must never block on the fence.
	returnsWithin(t, func() {
		if _, ok := BeginApply(f.Context()); ok {
			t.Error("a withdrawing fence admitted a write")
		}
	}, time.Second)
	underMutex()
	select {
	case <-withdrawn:
		t.Fatal("Withdraw returned while an admitted write was running")
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseAdmitted)
	returnsWithin(t, func() { <-withdrawn }, time.Second)

	if !f.Withdrawn() {
		t.Fatal("a withdrawn fence reported open")
	}
	if AdmitApply(f.Context(), func() { t.Error("a withdrawn fence admitted a write") }) {
		t.Fatal("AdmitApply reported a refused write as run")
	}
	if _, err := admitLegacyEnrich(f.Context(), func() (*EnrichResult, error) {
		t.Error("a withdrawn fence ran a legacy provider call")
		return nil, nil
	}); err != ErrApplyWithdrawn {
		t.Fatalf("legacy call under a withdrawn fence: err = %v, want ErrApplyWithdrawn", err)
	}
	returnsWithin(t, f.Withdraw, time.Second)
}

func returnsWithin(t *testing.T, fn func(), limit time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("did not return within %s", limit)
	}
}
