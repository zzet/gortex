package indexer

func openTestViewBuildGate() *ViewBuildGate {
	g := NewViewBuildGate()
	g.Open()
	return g
}

func yieldFired(yield <-chan struct{}) bool {
	if yield == nil {
		return false
	}
	select {
	case <-yield:
		return true
	default:
		return false
	}
}
