package indexer

import (
	"context"

	"github.com/zzet/gortex/internal/thirdparty/fswatcher"
)

type startupBarrierFakeWatcher struct {
	events  chan fswatcher.WatchEvent
	dropped chan fswatcher.WatchEvent
}

func newStartupBarrierFakeWatcher() *startupBarrierFakeWatcher {
	return &startupBarrierFakeWatcher{
		events:  make(chan fswatcher.WatchEvent, 16),
		dropped: make(chan fswatcher.WatchEvent, 1),
	}
}

func (*startupBarrierFakeWatcher) Watch(context.Context) error { return nil }
func (*startupBarrierFakeWatcher) AddPath(string, ...fswatcher.PathOption) error {
	return nil
}
func (*startupBarrierFakeWatcher) DropPath(string) error                  { return nil }
func (w *startupBarrierFakeWatcher) Events() <-chan fswatcher.WatchEvent  { return w.events }
func (w *startupBarrierFakeWatcher) Dropped() <-chan fswatcher.WatchEvent { return w.dropped }
func (*startupBarrierFakeWatcher) IsRunning() bool                        { return true }
func (*startupBarrierFakeWatcher) Stats() fswatcher.WatcherStats          { return fswatcher.WatcherStats{} }
func (*startupBarrierFakeWatcher) Paths() []string                        { return nil }
func (*startupBarrierFakeWatcher) Log(fswatcher.Severity, string, ...any) {}
func (*startupBarrierFakeWatcher) Close()                                 {}
