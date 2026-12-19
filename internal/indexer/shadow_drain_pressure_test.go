//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func TestLargeShadowDrainNeedsRelief(t *testing.T) {
	tests := []struct {
		name string
		est  graph.RepoMemoryEstimate
		want bool
	}{
		{name: "ordinary", est: graph.RepoMemoryEstimate{NodeBytes: 64 << 20, EdgeBytes: 64 << 20, NodeCount: 20_000, EdgeCount: 100_000}},
		{name: "bytes", est: graph.RepoMemoryEstimate{NodeBytes: largeShadowDrainBytes}, want: true},
		{name: "rows", est: graph.RepoMemoryEstimate{NodeCount: 250_000, EdgeCount: largeShadowDrainRows - 250_000}, want: true},
		{name: "just below edge checkpoint", est: graph.RepoMemoryEstimate{NodeCount: 58_000, EdgeCount: largeShadowEdgeReliefRows - 1}},
		{name: "edge checkpoint", est: graph.RepoMemoryEstimate{NodeCount: 58_000, EdgeCount: largeShadowEdgeReliefRows}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := largeShadowDrainNeedsRelief(tt.est); got != tt.want {
				t.Fatalf("largeShadowDrainNeedsRelief(%+v) = %v, want %v", tt.est, got, tt.want)
			}
		})
	}
}

func TestShadowDrainPressureReclaimsOncePerPhase(t *testing.T) {
	var releases atomic.Int64
	p := &shadowDrainPressure{
		enabled: true,
		release: func() { releases.Add(1) },
	}
	unlock := beginShadowPressure(t, p)
	defer unlock()
	if got := releases.Load(); got != 1 {
		t.Fatalf("pre-drain releases = %d, want 1", got)
	}

	p.afterNodeBatch(largeShadowNodeReliefRows - 1)
	if got := releases.Load(); got != 1 {
		t.Fatalf("premature node release count = %d, want 1", got)
	}
	p.afterNodeBatch(1)
	p.afterNodeBatch(largeShadowNodeReliefRows)
	if got := releases.Load(); got != 2 {
		t.Fatalf("node release count = %d, want 2", got)
	}

	p.afterEdgeBatch(largeShadowEdgeReliefRows - 1)
	if got := releases.Load(); got != 2 {
		t.Fatalf("premature edge release count = %d, want 2", got)
	}
	p.afterEdgeBatch(1)
	p.afterEdgeBatch(largeShadowEdgeReliefRows)
	if got := releases.Load(); got != 3 {
		t.Fatalf("edge release count = %d, want 3", got)
	}
}

func TestLargeShadowDrainsSerialize(t *testing.T) {
	first := &shadowDrainPressure{enabled: true, release: func() {}}
	unlockFirst := beginShadowPressure(t, first)

	acquired := make(chan func(), 1)
	go func() {
		second := &shadowDrainPressure{enabled: true, release: func() {}}
		release, err := second.begin(context.Background())
		if err != nil {
			panic(err)
		}
		acquired <- release
	}()
	select {
	case unlockSecond := <-acquired:
		unlockSecond()
		unlockFirst()
		t.Fatal("second large shadow drain acquired guard concurrently")
	case <-time.After(50 * time.Millisecond):
	}

	unlockFirst()
	select {
	case unlockSecond := <-acquired:
		unlockSecond()
	case <-time.After(2 * time.Second):
		t.Fatal("second large shadow drain did not acquire guard after release")
	}
}

func TestOrdinaryShadowDrainBypassesPressure(t *testing.T) {
	var releases atomic.Int64
	p := &shadowDrainPressure{release: func() { releases.Add(1) }}
	unlock := beginShadowPressure(t, p)
	p.afterNodeBatch(largeShadowNodeReliefRows)
	p.afterEdgeBatch(largeShadowEdgeReliefRows)
	unlock()
	if got := releases.Load(); got != 0 {
		t.Fatalf("ordinary shadow triggered %d releases, want 0", got)
	}
}

func beginShadowPressure(t *testing.T, p *shadowDrainPressure) func() {
	t.Helper()
	finish, err := p.begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return finish
}

func TestShadowDrainUsesFinalEdgeCountForRelief(t *testing.T) {
	est := graph.RepoMemoryEstimate{NodeCount: 1, EdgeCount: largeShadowEdgeReliefRows - 1}
	if largeShadowDrainNeedsRelief(est) {
		t.Fatal("parse-time estimate already qualifies for relief")
	}
	if !newShadowDrainPressure(est, est.NodeCount, est.EdgeCount+1, "repo", nil).enabled {
		t.Fatal("resolution added enough edges to require relief")
	}
}

func TestEdgeOnlyShadowDrainWaitCanBeCanceled(t *testing.T) {
	first := &shadowDrainPressure{enabled: true}
	finishFirst := beginShadowPressure(t, first)
	defer finishFirst()
	second := newShadowDrainPressure(graph.RepoMemoryEstimate{}, 1, largeShadowEdgeReliefRows, "edge-only", nil)
	var releases atomic.Int64
	second.release = func() { releases.Add(1) }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		finish, err := second.begin(ctx)
		if finish != nil {
			finish()
		}
		done <- err
	}()
	<-started
	select {
	case err := <-done:
		t.Fatalf("edge-only waiter acquired a held permit: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter did not return while permit remained held")
	}
	if releases.Load() != 0 {
		t.Fatal("canceled waiter started heap relief")
	}
}
