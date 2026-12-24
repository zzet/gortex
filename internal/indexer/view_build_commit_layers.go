package indexer

import "slices"

// commitLayerNote is one checkout whose commit layer is being built, or waits
// for the lane or for WAL headroom.
type commitLayerNote struct{ familyID, checkoutID string }

// NoteCommitLayer declares that a checkout's commit layer is being built, or
// waits for the lane or for WAL headroom, until done is called (once or more).
// Unlike NoteHolder it needs no lane, and a build that only follows a save is
// never noted.
//
// A family's first committed base is neither copied nor read again while the
// family has such a build (ClaimedDedicatedBaseRequest.HeldBy): both write for a
// long time, a copy starts over whenever another writer queues, a re-parse
// leaves the layer no log space to finish in, and a base published first would
// make the layer obsolete before it is routed.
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

// CommitLayers names the checkouts of a family that NoteCommitLayer noted.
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

// noteCommitLayer notes that this checkout has a commit layer to build, or
// withdraws the note.
func (c *CheckoutCoordinator) noteCommitLayer(owed bool) {
	c.commitLayerMu.Lock()
	defer c.commitLayerMu.Unlock()
	switch {
	case owed && c.commitLayerDone == nil:
		c.commitLayerDone = c.gate.NoteCommitLayer(c.familyID, c.checkoutID)
	case !owed && c.commitLayerDone != nil:
		c.commitLayerDone()
		c.commitLayerDone = nil
	}
}
