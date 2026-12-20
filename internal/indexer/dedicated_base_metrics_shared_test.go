package indexer

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// metricsBarrierPrefix names a repository that deliberately does not exist, and
// the sequence keeps each barrier's prefix unique so one barrier can never
// coalesce with another in the publisher's pending map (enqueueLocked replaces
// by prefix).
const metricsBarrierPrefix = "gortex-metrics-barrier-"

var metricsBarrierSeq atomic.Int64

// settlePublisher joins every queued publication AND every completion callback
// the worker has run for one, so everything the trigger records is visible when
// it returns.
func (f *advanceFixture) settlePublisher(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// The publisher's own accounting first: every queued publication attempted.
	require.NoError(t, f.publisher.Wait(ctx))
	// Then the barrier, which cannot be reached until the callback of every
	// request queued before it has returned.
	settled := make(chan struct{})
	prefix := metricsBarrierPrefix + strconv.FormatInt(metricsBarrierSeq.Add(1), 10)
	require.True(t, f.publisher.enqueueAdvance(basePublishRequest{
		prefix: prefix,
		done:   func(InitialBasePublication) { close(settled) },
	}), "the publisher refused the barrier request %s", prefix)
	select {
	case <-settled:
	case <-ctx.Done():
		t.Fatalf("the publisher never settled the barrier request %s: %v", prefix, ctx.Err())
	}
}

// dispatchAndSettle drives ONE observed HEAD movement through the trigger's
// production entry point and returns only once the trigger has RECORDED it.
//
// It is advanceFixture.dispatchAndWait plus the barrier. dispatchAndWait joins
// InitialBasePublisher.Wait and reads Advances() immediately, which is the race
// described above; this file needs the stronger join because two of its tests
// read state the trigger writes in its callback — the advance itself, and the
// accepted-commit memo a repeat observation is classified against.
func (f *advanceFixture) dispatchAndSettle(t *testing.T, root, commitOID string) DedicatedBaseAdvance {
	t.Helper()
	before := len(f.trigger.Advances())
	f.trigger.HeadChanged(f.prefix, root, commitOID)
	f.settlePublisher(t)
	advances := f.trigger.Advances()
	require.Greater(t, len(advances), before,
		"the production dispatch recorded no advance for %s", shortCommit(commitOID))
	return advances[len(advances)-1]
}
