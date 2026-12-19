package indexer

// The identity a dedicated graph's own base generation is minted under. Both
// halves are spelled as literals by the builders that write it
// (builder_dedicated_claimed.go:90, builder_dedicated_delta.go:98), and spelled
// the same way here so a rename that misses one of them shows up as a failure
// rather than as a silently different classification.
const (
	dedicatedBaseGenerationKind = "dedicated"
	dedicatedBaseOwnerKind      = "dedicated_graph"
)
