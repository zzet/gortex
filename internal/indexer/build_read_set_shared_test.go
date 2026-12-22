package indexer

func readSetCounts() (confirmed, fallback uint64) {
	return readSetConfirmations.confirmed.Load(), readSetConfirmations.fallback.Load()
}
