//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"testing"
	"time"
)

func TestRefViewBuildIdentifiesItsLaneHolder(t *testing.T) {
	f := newRefViewFixture(t)
	commit, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commit)
	parked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	gate := NewViewBuildGate()
	gate.Open()
	manager := f.managerTuned(t, func() { close(parked); <-release }, func(cfg *RefViewManagerConfig) { cfg.Gate = gate })
	defer func() { close(release); <-done }()
	go func() {
		defer close(done)
		_, _ = manager.EnsureRefView(context.Background(), f.request("refs/heads/feature"))
	}()
	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		t.Fatal("ref build did not reach publication barrier")
	}
	stats := manager.gate.Stats()
	if !stats.Active || stats.Holder == nil || stats.Holder.Kind != "ref_view" {
		t.Fatalf("active ref-view build has no attributable holder: %+v", stats)
	}
	if stats.Holder.Root == "" || stats.Holder.Reason == "" {
		t.Fatalf("ref-view holder omits root or identity: %+v", stats.Holder)
	}
}
