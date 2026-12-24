package indexer

import "slices"

// commitLayerNote is one checkout whose commit layer is being built or waits
// for the lane.
type commitLayerNote struct{ familyID, checkoutID string }

// NoteCommitLayer declares that a checkout's commit layer is being built or
// waits for the lane, until done is called (once or more). Unlike NoteHolder it
// needs no lane, and a build that only follows a save is never noted.
//
// The copy of a family's first committed base does not start while the family
// has such a build (ClaimedDedicatedBaseRequest.CopyHeldBy): both write for a
// long time, the copy starts over whenever another writer queues, and a base
// published first would make the layer obsolete before it is routed.
func (g *ViewBuildGate) NoteCommitLayer(familyID, checkoutID string) (done func()) {
	if g == nil {
		return func() {}
	}
	note := &commitLayerNote{familyID: familyID, checkoutID: checkoutID}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.commitLayers == nil {
		g.commitLayers = map[*commitLayerNote]struct{}{}
	}
	g.commitLayers[note] = struct{}{}
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.commitLayers, note)
	}
}

// CommitLayers names the checkouts of a family whose commit layer is being
// built or waits for the lane.
func (g *ViewBuildGate) CommitLayers(familyID string) []string {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var checkouts []string
	for note := range g.commitLayers {
		if note.familyID == familyID {
			checkouts = append(checkouts, note.checkoutID)
		}
	}
	slices.Sort(checkouts)
	return checkouts
}

// commitLayerMark is one cycle's note of its checkout's commit layer.
type commitLayerMark struct {
	c    *CheckoutCoordinator
	done func()
}

// set notes that the cycle has a commit layer to build, or withdraws the note.
func (m *commitLayerMark) set(owed bool) {
	switch {
	case owed && m.done == nil:
		m.done = m.c.gate.NoteCommitLayer(m.c.familyID, m.c.checkoutID)
	case !owed && m.done != nil:
		m.done()
		m.done = nil
	}
}
