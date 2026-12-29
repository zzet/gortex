package store_sqlite

import (
	"context"
	"strings"
	"sync"
	"time"
)

// Claims are durable; these waiters are not. Keep the rendezvous on the store
// core so managers sharing a writer also share adoption and retirement fences.
type refPayloadFlights struct {
	mu   sync.Mutex
	live map[string]*RefPayloadFlight
}

// RefPayloadFlight holds one build result until every enrolled selector has
// independently checked its route. No lock spans a Git or SQLite call.
type RefPayloadFlight struct {
	registry *refPayloadFlights
	token    string
	owner    string
	ready    chan struct{}
	id       int64
	err      error
	users    int
	peers    map[string]int64 // selector -> most recent enrolled epoch
	adopted  bool
	recheck  bool
	progress func() (phase string, place int, since time.Time)
}

// A queued build deliberately writes no heartbeats. Its flight, unlike the
// selector's key or its manager, is common to every alias of this claim.
func (r *refPayloadFlights) abandoned(build RefViewBuild, before int64) bool {
	if before <= 0 || build.LastProgress >= before {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.live[build.BuildToken] == nil
}

// SetProgress lets a follower on another manager report the owner's lane.
func (f *RefPayloadFlight) SetProgress(progress func() (string, int, time.Time)) {
	f.registry.mu.Lock()
	f.progress = progress
	f.registry.mu.Unlock()
}

// RefPayloadProgress consults the owner's gate outside the registry lock.
func (c *Catalog) RefPayloadProgress(token string) (string, int, time.Time) {
	r := &c.store.refFlights
	r.mu.Lock()
	var progress func() (string, int, time.Time)
	if f := r.live[token]; f != nil {
		progress = f.progress
	}
	r.mu.Unlock()
	if progress == nil {
		return "", 0, time.Time{}
	}
	return progress()
}

// RegisterRefPayload precedes claiming: a reader can see the token as soon as
// SQLite commits. Unsuccessful claimants release their registration immediately.
func (c *Catalog) RegisterRefPayload(build RefViewBuild) *RefPayloadFlight {
	if !strings.HasPrefix(build.BuildFingerprint, RefPayloadPrefix) {
		return nil
	}
	r := &c.store.refFlights
	f := &RefPayloadFlight{registry: r, token: build.BuildToken, owner: build.RefViewID, ready: make(chan struct{}), users: 1}
	r.mu.Lock()
	if r.live == nil {
		r.live = make(map[string]*RefPayloadFlight)
	}
	r.live[f.token] = f
	r.mu.Unlock()
	return f
}

// JoinRefPayload returns nil for a poll of an existing participant, a remote
// worker or a claim that finished since the lookup. Polls never spawn workers.
func (c *Catalog) JoinRefPayload(token string, view RefView) *RefPayloadFlight {
	r := &c.store.refFlights
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.live[token]
	if f == nil || f.owner == view.RefViewID {
		return nil
	}
	if epoch, ok := f.peers[view.RefViewID]; ok && epoch >= view.RouteEpoch {
		return nil
	}
	if f.peers == nil {
		f.peers = make(map[string]int64)
	}
	f.peers[view.RefViewID] = view.RouteEpoch
	f.users++
	return f
}

// Publish wakes the selectors before the initiating selector re-resolves.
func (f *RefPayloadFlight) Publish(id int64) {
	f.registry.mu.Lock()
	f.publishLocked(id, nil)
	f.registry.mu.Unlock()
}

func (f *RefPayloadFlight) publishLocked(id int64, err error) {
	select {
	case <-f.ready:
		return
	default:
		f.id, f.err = id, err
		close(f.ready)
	}
}

// Wait returns the physical build error, independent of any selector failure.
func (f *RefPayloadFlight) Wait(ctx context.Context) (int64, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-f.ready:
		return f.id, f.err
	}
}

// Leave returns a payload to recheck only when its final participant leaves
// and either nobody adopted it or a concurrent release deferred supersession.
func (f *RefPayloadFlight) Leave(view RefView, adopted bool, buildErr error) int64 {
	if f == nil {
		return 0
	}
	r := f.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if view.RefViewID == f.owner {
		f.publishLocked(0, buildErr)
	}
	if f.peers[view.RefViewID] == view.RouteEpoch {
		delete(f.peers, view.RefViewID)
	}
	f.adopted = f.adopted || adopted
	f.users--
	if f.users != 0 {
		return 0
	}
	delete(r.live, f.token)
	if !f.adopted || f.recheck {
		return f.id
	}
	return 0
}

// The owner row also owns the claim via ON DELETE CASCADE. Protect it until
// the last follower has presented the token, even if the owner finished first.
func (r *refPayloadFlights) selecting(viewID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.live {
		if _, joined := f.peers[viewID]; joined || f.owner == viewID {
			return true
		}
	}
	return false
}

func (r *refPayloadFlights) hold(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.live {
		if f.id == id {
			f.recheck = true
			return true
		}
	}
	return false
}
