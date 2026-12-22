package indexer

import (
	"context"
	"testing"
	"time"
)

type promotionTestAcquisition struct {
	done    chan struct{}
	release func()
	err     error
	cancel  context.CancelFunc
}

func queuePromotionTestAcquisition(t *testing.T, g *ViewBuildGate, priority ViewBuildPriority, demand <-chan struct{}) *promotionTestAcquisition {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	acquisition := &promotionTestAcquisition{done: make(chan struct{}), cancel: cancel}
	go func() {
		acquisition.release, acquisition.err = g.AcquirePromotable(ctx, priority, demand)
		close(acquisition.done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-acquisition.done:
			if acquisition.release != nil {
				acquisition.release()
			}
		case <-time.After(5 * time.Second):
			t.Error("gate acquisition did not stop after cancellation")
		}
	})
	return acquisition
}

func waitPromotionTestQueued(t *testing.T, g *ViewBuildGate, count int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		stats := g.Stats()
		if stats.InteractiveQueued+stats.BackgroundQueued == count {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("queue never reached %d: %+v", count, g.Stats())
}

func (a *promotionTestAcquisition) admitted(t *testing.T) func() {
	t.Helper()
	select {
	case <-a.done:
		if a.err != nil || a.release == nil {
			t.Fatalf("acquisition failed: %v", a.err)
		}
		return a.release
	case <-time.After(5 * time.Second):
		t.Fatal("acquisition was not admitted")
		return nil
	}
}

func (a *promotionTestAcquisition) stillQueued(t *testing.T) {
	t.Helper()
	select {
	case <-a.done:
		t.Fatalf("acquisition admitted early: %v", a.err)
	default:
	}
}

func holdPromotionTestGate(t *testing.T, g *ViewBuildGate) func() {
	t.Helper()
	g.Open()
	release, err := g.Acquire(context.Background(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return release
}

func assertPromotionTestDrained(t *testing.T, g *ViewBuildGate) {
	t.Helper()
	stats := g.Stats()
	g.mu.Lock()
	promotable := g.promotableQueued
	g.mu.Unlock()
	if stats.Active || stats.InteractiveQueued != 0 || stats.BackgroundQueued != 0 || promotable != 0 {
		t.Fatalf("gate not drained: %+v promotable=%d", stats, promotable)
	}
}
