package mcp

import "github.com/zzet/gortex/internal/indexer"

func publicationOffsets(snapshot indexer.PublicationPhaseSnapshot) map[indexer.PublicationPhase]int64 {
	out := map[indexer.PublicationPhase]int64{}
	for _, phase := range snapshot.Phases {
		out[phase.Phase] = phase.OffsetNS
	}
	return out
}
