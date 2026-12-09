package main

import "testing"

// Exercise the production warmup owner with the direct cold route forced on.
// Its base-publication queue must remain behind the cold completion barrier.
func TestDaemonWarmupDirectColdPublishesCompletedBase(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	TestDaemonWarmupPublishesTheInitialCommittedBase(t)
}

func TestDaemonWarmupDirectColdBaseCarriesDerivedEdges(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	TestDaemonWarmupCommittedBaseCarriesTheDerivedEdges(t)
}
