package mcp

type projectionSourceEventWatcher struct {
	mutationTestWatcher
	onSourceEvent func(string)
}

func (w *projectionSourceEventWatcher) OnSourceEvent(cb func(string)) {
	w.onSourceEvent = cb
}
