package main

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// The SQLite store must keep the capability, or the daemon's hold silently
// stops reaching it.
var _ lazyIndexBuildHoldReceiver = (*store_sqlite.Store)(nil)

type lazyIndexBuildHoldStore struct {
	graph.Store
	hold func() bool
}

func (s *lazyIndexBuildHoldStore) SetLazyIndexBuildHold(hold func() bool) { s.hold = hold }

// The store's optional index build is held from daemon start until the
// warm-up producer has run to its end, and released then.
func TestInstallLazyIndexBuildHoldReleasesWhenWarmupFinishes(t *testing.T) {
	warmup := newDaemonWarmup(t.Context())
	store := &lazyIndexBuildHoldStore{}
	installLazyIndexBuildHold(store, warmup)
	if store.hold == nil {
		t.Fatal("no hold installed")
	}
	if !store.hold() {
		t.Fatal("released before the warm-up started")
	}
	release := make(chan struct{})
	if !warmup.start(func(context.Context) { <-release }) {
		t.Fatal("warm-up did not start")
	}
	if !store.hold() {
		t.Fatal("released while the warm-up runs")
	}
	close(release)
	warmup.wait()
	if store.hold() {
		t.Fatal("still held after the warm-up finished")
	}
}
