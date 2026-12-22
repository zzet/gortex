package indexer

func phaseOffsets(snapshot PublicationPhaseSnapshot) map[PublicationPhase]int64 {
	out := make(map[PublicationPhase]int64, len(snapshot.Phases))
	for _, phase := range snapshot.Phases {
		out[phase.Phase] = phase.OffsetNS
	}
	return out
}
