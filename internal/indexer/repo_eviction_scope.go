package indexer

import (
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

// evictRepoCurrentGeneration is the replacement path. An older backend that
// does not expose generations has only one logical generation, so its ordinary
// Store eviction is the compatible fallback. The links other repositories keep
// into this one are parked first.
func evictRepoCurrentGeneration(target graph.Store, repoPrefix string) (nodesRemoved, edgesRemoved int, err error) {
	if err := restubTrackedNpmRepoIncoming(target, repoPrefix); err != nil {
		return 0, 0, err
	}
	if _, err := parkRepoIncoming(target, repoPrefix); err != nil {
		return 0, 0, err
	}
	if scoped, ok := target.(graph.CurrentGenerationRepoEvicter); ok {
		nodesRemoved, edgesRemoved = scoped.EvictRepoCurrentGeneration(repoPrefix)
	} else {
		nodesRemoved, edgesRemoved = target.EvictRepo(repoPrefix)
	}
	return nodesRemoved, edgesRemoved, nil
}

// evictRepoAllGenerations is reserved for authoritative repository removal.
// It fails closed unless the backend declares the destructive capability: the
// ordinary Store eviction is generation-scoped and must never masquerade as a
// complete purge through a capability-hiding wrapper.
func evictRepoAllGenerations(target graph.Store, repoPrefix string) (nodesRemoved, edgesRemoved int, err error) {
	if repoPrefix == "" {
		return 0, 0, fmt.Errorf("all-generation repository eviction refuses an empty repo prefix")
	}
	if checked, ok := target.(graph.CheckedAllGenerationsRepoEvicter); ok {
		return checked.EvictRepoAllGenerationsChecked(repoPrefix)
	}
	destructive, ok := target.(graph.AllGenerationsRepoEvicter)
	if !ok {
		return 0, 0, fmt.Errorf("store %T does not expose all-generation repository eviction", target)
	}
	nodesRemoved, edgesRemoved = destructive.EvictRepoAllGenerations(repoPrefix)
	return nodesRemoved, edgesRemoved, nil
}
