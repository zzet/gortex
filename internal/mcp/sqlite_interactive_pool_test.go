package mcp

import "runtime"

// sqliteInteractivePoolCapacity mirrors the on-disk interactive pool opened by
// store_sqlite.Open. Its configured limit is private to the SQLite store.
func sqliteInteractivePoolCapacity() int {
	return min(runtime.NumCPU(), 8)
}
