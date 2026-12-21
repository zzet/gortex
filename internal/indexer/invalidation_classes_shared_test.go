package indexer

// dirtyD is a body-only edit of d: one local binding, no signature change.
const invalidationDirtyD = `package d

// D is the bottom of the chain.
func D() int {
	v := 1
	return v
}
`
