package indexer

// laneHeld reports whether the lane has an owner, including a waiter it was
// handed to that has not woken yet.
func (c *repositoryMutationCoordinator) laneHeld() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.laneBusy
}
