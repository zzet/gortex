package indexer

import "maps"

func observeContractFillCensusJoin(c *contractConvergence, path string) {
	census := maps.Clone(c.clock.lastCensus)
	census[path] = true
	c.clock.observe(c.clock.last, census)
}
