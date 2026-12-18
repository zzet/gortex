package indexer

// newRecordKeys returns the records of checkoutID opened since before.
func newRecordKeys(checkoutID string, before []PublicationPhaseSnapshot) []PublicationPhaseSnapshot {
	seen := map[string]bool{}
	for _, r := range before {
		seen[r.Key] = true
	}
	var out []PublicationPhaseSnapshot
	for _, r := range DefaultPublicationPhases().Snapshot(checkoutID) {
		if !seen[r.Key] {
			out = append(out, r)
		}
	}
	return out
}

func phaseNames(r PublicationPhaseSnapshot) []PublicationPhase {
	var out []PublicationPhase
	for _, p := range r.Phases {
		out = append(out, p.Phase)
	}
	return out
}
