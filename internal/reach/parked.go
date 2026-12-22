package reach

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// parkedRepo names a repository of one store. Every handle of a store shares
// its resolver mutex, so the mutex identifies the store.
type parkedRepo struct {
	store  *sync.Mutex
	prefix string
}

// ParkRepoTopology records that a mutation of repository prefix is about to
// give its topology gates back although some of its relations are not caught
// up. Until UnparkRepoTopology, impact lookups of prefix and of the
// repositories coupled with it still answer at once, and report Pending. The
// caller holds the gates.
func ParkRepoTopology(g graph.Store, prefix string) {
	if !WritesBaseTopology(g) {
		return
	}
	t := topology
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.parked == nil {
		t.parked = make(map[parkedRepo]graph.Store)
	}
	t.parked[parkedRepo{g.ResolveMutex(), prefix}] = g
}

// UnparkRepoTopology ends ParkRepoTopology once the relations are caught up,
// or their owner is gone.
func UnparkRepoTopology(g graph.Store, prefix string) {
	if !WritesBaseTopology(g) {
		return
	}
	t := topology
	t.mu.Lock()
	defer t.mu.Unlock()
	key := parkedRepo{g.ResolveMutex(), prefix}
	if _, parked := t.parked[key]; parked {
		delete(t.parked, key)
		t.wakeWaiters()
	}
}

// parkedIn reports whether relations a read of scope may cross are parked. It
// covers the repositories the parked mutation's gates covered: those coupled
// with its own, or all of them while the coupling is unknown. t.mu is held.
func (t *topologyState) parkedIn(g graph.Store, scope []string) bool {
	if len(t.parked) == 0 || !WritesBaseTopology(g) {
		return false
	}
	store := g.ResolveMutex()
	for repo, writer := range t.parked {
		if repo.store != store {
			continue
		}
		covered, _ := t.writeScope(writer, repo.prefix)
		if scope == nil || covered == nil || slices.ContainsFunc(scope, func(prefix string) bool { return slices.Contains(covered, prefix) }) {
			return true
		}
	}
	return false
}

func topologyParked(g graph.Store, scope []string) bool {
	t := topology
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.parkedIn(g, scope)
}

type parkedWaitKey struct{}

type parkedWait struct {
	deadline time.Time
	pending  atomic.Bool
}

// WithParkedWait makes lookups descended from ctx wait until deadline for
// parked relations in their scope, for a caller that asked for a fresh answer.
// One that is still parked at the deadline answers with Pending; the returned
// function reports whether any did.
func WithParkedWait(ctx context.Context, deadline time.Time) (context.Context, func() bool) {
	wait := &parkedWait{deadline: deadline}
	return context.WithValue(ctx, parkedWaitKey{}, wait), wait.pending.Load
}

// MarkParkedRead records on ctx's WithParkedWait, if any, that a read answered
// while relations it may cross were parked.
func MarkParkedRead(ctx context.Context) {
	if wait, ok := ctx.Value(parkedWaitKey{}).(*parkedWait); ok {
		wait.pending.Store(true)
	}
}

// beginSettledRead takes the read gates of scope and reports whether relations
// the read may cross are parked, after the wait WithParkedWait asks for. No
// mutation runs while the gates are held.
func beginSettledRead(ctx context.Context, g graph.Store, scope []string) (release func(), parked, ok bool) {
	for {
		settled := awaitUnparked(ctx, g, scope)
		release, ok = observedTopologyRead(ctx, scope)
		if !ok {
			return nil, false, false
		}
		if parked = topologyParked(g, scope); !parked {
			return release, false, true
		}
		if !settled {
			MarkParkedRead(ctx)
			return release, true, true
		}
		// Another edit parked between the wait and the gates.
		release()
	}
}

// awaitUnparked reports whether ctx asks for the wait and it succeeded.
func awaitUnparked(ctx context.Context, g graph.Store, scope []string) bool {
	wait, ok := ctx.Value(parkedWaitKey{}).(*parkedWait)
	if !ok {
		return false
	}
	deadline := wait.deadline
	if limit, bounded := ctx.Deadline(); bounded {
		// Leave the lookup time to answer.
		if latest := limit.Add(-time.Until(limit) / 4); latest.Before(deadline) {
			deadline = latest
		}
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	t := topology
	t.mu.Lock()
	defer t.mu.Unlock()
	for t.parkedIn(g, scope) {
		if !t.wait(waitCtx) {
			return false
		}
	}
	return waitCtx.Err() == nil
}
