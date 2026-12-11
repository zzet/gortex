package graphview

// ReplaceDrainedOwner atomically exchanges the drained registration and keeps a private replacement closed during recovery.
func (m *LeaseManager) ReplaceDrainedOwner(drain *RepositoryDrain, owner RepositoryOwner, private bool, prepare func() error) (*RepositoryDrain, error) {
	if m == nil || drain == nil || drain.mgr != m || !owner.valid() {
		return nil, ErrRepositoryDrainInvalid
	}
	r := &m.repositories
	r.registerMu.Lock()
	defer r.registerMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return nil, ErrRepositoryAdmissionsStopped
	}
	old, err := m.dedicatedRegistrationLocked(drain.Registration())
	if err != nil {
		return nil, err
	}
	if old.drain != drain || !old.closing || !old.drained || old.readers != 0 || r.broadReaders != 0 {
		return nil, ErrRepositoryLeaseInUse
	}
	if old.owner.GraphID != owner.GraphID || old.owner.RepoPrefix != owner.RepoPrefix {
		return nil, ErrRepositoryOwnerConflict
	}
	if prepare != nil {
		if err := prepare(); err != nil {
			return nil, err
		}
	}
	next := &repositoryOwnerState{owner: owner}
	if old.owner == owner {
		next.rawData = old.rawData
	}
	old.finalized = true
	delete(r.closing, old)
	r.byGraph[owner.GraphID], r.byPrefix[owner.RepoPrefix] = next, next
	if private {
		r.closeLocked(m, next)
		next.drain.private = true
		next.drain.transfer = true
		r.drainLocked(next, nil)
	}
	return next.drain, nil
}

// Called with the repository lease mutex held. Cleanup drains never grant rebuild access.
func (d *RepositoryDrain) privateFor(m *LeaseManager) bool {
	return d != nil && d.private && d.mgr == m && !d.state.finalized && d.state.drain == d
}
