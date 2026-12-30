package resolver

import (
	"slices"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// maxIncomingPages is how many pages one pass resolves. What is left then waits
// in the backlog. A save runs two passes, that of the repository and the
// cross-repository one, and each has this limit for itself. Four pages hold
// every refused leg that a day's log of a large workspace had (at most 49,538
// references).
const maxIncomingPages = 4

// IncomingBacklog keeps the parked references that a pass owes and did not come
// to, for the next pass of the same repository. Passes run on resolvers that
// live for one pass, so the resolvers of a workspace share one backlog. It is in
// memory only: while a repository owes something its resolution is not
// certified, and a start without the certificate resolves it again.
type IncomingBacklog struct {
	mu    sync.Mutex
	debt  map[incomingLeg]incomingDebt
	pages int // see SetPagesForTest
}

// incomingLeg is the repository whose passes owe, and which of its two passes.
// What a pass owes that names no repository goes to whichever pass comes next.
type incomingLeg struct {
	repo      string
	crossRepo bool
}

type incomingDebt struct {
	keys []owedKey
	// definitions are the files that declared the keys of a cross-repository
	// leg. The pass that binds the rest materializes their edges.
	definitions []string
}

// owedKey is a stub key whose references a pass has yet to attempt. The pages go
// from at to the end of the list and then, unless they started at its
// beginning, from there to until.
type owedKey struct {
	parkedKey
	at, until graph.InEdgeCursor
	wrapped   bool
}

// owe adds a key whose references all have to be attempted. A key that is
// already owed goes on where it stands, for one whole round from there: starting
// over on each save would never get to the end of a list longer than a pass.
func owe(owed []owedKey, key parkedKey) []owedKey {
	for i := range owed {
		if owed[i].key == key.key {
			owed[i] = owedKey{parkedKey: key, at: owed[i].at, until: owed[i].at}
			return owed
		}
	}
	return append(owed, owedKey{parkedKey: key})
}

// passed moves the key behind a page of n references and reports whether the
// round goes on.
func (k *owedKey) passed(next graph.InEdgeCursor, n int, more bool) bool {
	k.at, k.rows = next, max(k.rows-n, 1)
	switch {
	case k.wrapped:
		return more && next.Before(k.until)
	case more:
		return true
	case k.until == (graph.InEdgeCursor{}):
		return false
	}
	k.wrapped, k.at = true, graph.InEdgeCursor{}
	return true
}

func NewIncomingBacklog() *IncomingBacklog { return &IncomingBacklog{} }

// SetPagesForTest replaces maxIncomingPages.
func (b *IncomingBacklog) SetPagesForTest(pages int) { b.pages = pages }

func (b *IncomingBacklog) pagesPerPass() int {
	if b.pages > 0 {
		return b.pages
	}
	return maxIncomingPages
}

// take removes and returns what a leg owes, and what no repository was named for.
func (b *IncomingBacklog) take(leg incomingLeg) incomingDebt {
	b.mu.Lock()
	defer b.mu.Unlock()
	if unnamed := (incomingLeg{crossRepo: leg.crossRepo}); unnamed != leg {
		b.putLocked(leg, b.debt[unnamed])
		delete(b.debt, unnamed)
	}
	debt := b.debt[leg]
	delete(b.debt, leg)
	return debt
}

// pool moves what the legs of a kind owe to the one without a repository, for a
// pass that goes on with all of it.
func (b *IncomingBacklog) pool(crossRepo bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	unnamed := incomingLeg{crossRepo: crossRepo}
	for leg, debt := range b.debt {
		if leg.crossRepo == crossRepo && leg != unnamed {
			delete(b.debt, leg)
			b.putLocked(unnamed, debt)
		}
	}
}

// put adds debt to what a leg owes.
func (b *IncomingBacklog) put(leg incomingLeg, debt incomingDebt) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.putLocked(leg, debt)
}

func (b *IncomingBacklog) putLocked(leg incomingLeg, debt incomingDebt) {
	if len(debt.keys) == 0 {
		return
	}
	if old, ok := b.debt[leg]; ok {
		for _, key := range old.keys {
			if slices.ContainsFunc(debt.keys, func(k owedKey) bool { return k.key == key.key }) {
				debt.keys = owe(debt.keys, key.parkedKey)
			} else {
				debt.keys = append(debt.keys, key)
			}
		}
		debt.definitions = append(debt.definitions, old.definitions...)
	}
	slices.Sort(debt.definitions)
	debt.definitions = slices.Compact(debt.definitions)
	if b.debt == nil {
		b.debt = make(map[incomingLeg]incomingDebt)
	}
	b.debt[leg] = debt
}

// Owes reports whether passes of repo left references to a later one.
func (b *IncomingBacklog) Owes(repo string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for leg := range b.debt {
		if leg.repo == repo || leg.repo == "" {
			return true
		}
	}
	return false
}

// OwesAny reports whether a pass of any repository left references to a later
// one, among the cross-repository passes or among the others.
func (b *IncomingBacklog) OwesAny(crossRepo bool) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for leg := range b.debt {
		if leg.crossRepo == crossRepo {
			return true
		}
	}
	return false
}

// Drop forgets what repo owes, for a repository that is not tracked any more.
func (b *IncomingBacklog) Drop(repo string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.debt, incomingLeg{repo: repo})
	delete(b.debt, incomingLeg{repo: repo, crossRepo: true})
}

// settle hands the debt of a kind of leg to a whole-graph pass, which attempts
// every parked reference that can bind in the repositories of scope, or in any
// without one. The result gives back what a pass that failed still owes.
func (b *IncomingBacklog) settle(crossRepo bool, scope map[string]struct{}) (restore func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	taken := make(map[incomingLeg]incomingDebt)
	for leg, debt := range b.debt {
		if _, inScope := scope[leg.repo]; leg.crossRepo == crossRepo && (inScope || len(scope) == 0) {
			taken[leg] = debt
			delete(b.debt, leg)
		}
	}
	return func() {
		for leg, debt := range taken {
			b.put(leg, debt)
		}
	}
}

// SetIncomingBacklog makes r share the backlog of a workspace.
func (r *Resolver) SetIncomingBacklog(backlog *IncomingBacklog) { r.incomingBacklog = backlog }

// OwesIncoming reports whether passes of r's repository left parked references
// to a later pass.
func (r *Resolver) OwesIncoming() bool {
	return r != nil && r.incomingBacklog.Owes(r.retryRepoPrefix)
}

// ResolveOwedIncoming is a pass over nothing but what earlier passes left in the
// backlog, whatever their repository, for a caller that cannot leave it to the
// next save.
func (r *Resolver) ResolveOwedIncoming() *ResolveStats {
	r.incomingBacklog.pool(false)
	stats := &ResolveStats{pageIncoming: true}
	r.finishIncomingLeg(stats, nil, func() RetryTakeOpts { return r.retryOptsForNamesLocked(nil) }, nil, 0)
	return stats
}

// ResolveOwedIncoming is Resolver.ResolveOwedIncoming for the cross-repository
// passes.
func (cr *CrossRepoResolver) ResolveOwedIncoming() *CrossRepoStats {
	cr.incomingBacklog.pool(true)
	stats := newCrossRepoStats()
	cr.finishIncomingPages(mutationFrontiers{}, stats, &CrossRepoIncomingAdmission{}, nil, 0)
	return stats
}

// SetIncomingBacklog makes cr share the backlog of a workspace.
func (cr *CrossRepoResolver) SetIncomingBacklog(backlog *IncomingBacklog) {
	cr.incomingBacklog = backlog
}

// SetMutation names the repository whose mutation the next pass over files
// catches up, and what its own pass learned about the incoming references (nil
// without evidence).
func (cr *CrossRepoResolver) SetMutation(repo string, evidence *IncomingEvidence) {
	cr.mutationRepo, cr.incomingEvidence = repo, evidence
}

// IncomingEvidence names the stub keys on which a mutation can have changed what
// a parked reference binds to: their declarations changed, or the re-parse
// unlinked a reference that did not come back to its target.
type IncomingEvidence struct{ changed map[string]struct{} }

func (e *IncomingEvidence) covers(key string) bool {
	if e == nil {
		return true
	}
	_, ok := e.changed[key]
	return ok
}

// IncomingEvidence is what a pass over the files of a mutation learned, or nil
// if it had no evidence of the declarations before the mutation or did not
// finish.
func (s *ResolveStats) IncomingEvidence() *IncomingEvidence {
	if s == nil || s.changedKeys == nil || s.WriteRefused || len(s.DroppedFiles) > 0 {
		return nil
	}
	return &IncomingEvidence{changed: s.changedKeys}
}

// noteChangedKeys records which keys of a frontier the carry does not cover.
func (s *ResolveStats) noteChangedKeys(frontier incrementalFileFrontier) {
	if frontier.carry == nil {
		return
	}
	s.changedKeys = make(map[string]struct{})
	for _, key := range frontier.stubKeys {
		if !frontier.carry.carried(key) {
			s.changedKeys[key] = struct{}{}
		}
	}
}
