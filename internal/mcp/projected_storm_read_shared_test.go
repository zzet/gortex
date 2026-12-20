package mcp

type projectedStormWatcher struct {
	mutationTestWatcher
	path string
}

func (w projectedStormWatcher) StormActiveForFile(path string) bool { return path == w.path }
