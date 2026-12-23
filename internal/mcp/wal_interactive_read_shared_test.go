package mcp

import (
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

type interactiveReadStoreSpy struct {
	graph.Store
	active  atomic.Int32
	entered chan struct{}
	once    sync.Once
}

func (s *interactiveReadStoreSpy) AnnounceInteractiveRead() func() {
	s.active.Add(1)
	s.once.Do(func() { close(s.entered) })
	return sync.OnceFunc(func() { s.active.Add(-1) })
}
