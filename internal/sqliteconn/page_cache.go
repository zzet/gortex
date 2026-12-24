package sqliteconn

import (
	"errors"
	"log"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// The driver builds SQLite with SQLITE_ENABLE_MEMORY_MANAGEMENT, which makes
// every connection in the process share one page-cache group: one LRU list, one
// limit (the sum of all cache_size values) and one mutex. That has three costs:
//   - a connection at its cache_size recycles the oldest page of any
//     connection, so it can grow far past its own limit. Once the group is
//     full, a connection below its limit drops every page right after using
//     it, until an unrelated connection closes or gives pages back;
//   - PRAGMA shrink_memory on one connection empties the caches of all;
//   - every cached page a reader touches takes the same mutex, so parallel
//     readers do not scale.
//
// SQLite's default is one group per connection. The build option buys only
// sqlite3_release_memory, which gortex does not use, so go back to the default.
//
//go:linkname pageCacheGlobals modernc.org/sqlite/lib._pcache1_g
var pageCacheGlobals sqlite3.TPCacheGlobal

// A cache keeps the group it was created with, so this has to run before the
// program opens its first connection. It initializes SQLite, after which
// sqlite3_config, and with it the driver's RegisterPageCache, returns
// SQLITE_MISUSE: a caller that needs either must run before this init.
func init() {
	if err := separatePageCaches(); err != nil {
		log.Printf("sqliteconn: WARN SQLite connections share one page cache: %v", err)
	}
}

func separatePageCaches() error {
	tls := libc.NewTLS()
	defer tls.Close()
	if rc := sqlite3.Xsqlite3_initialize(tls); rc != sqlite3.SQLITE_OK {
		return errors.New("sqlite3_initialize failed")
	}
	// SQLite just set this flag. A zero means the driver renamed its variable
	// and the linkname above no longer reaches it, which also fails
	// TestConnectionsKeepTheirOwnPages.
	if pageCacheGlobals.FisInit != 1 {
		return errors.New("the driver's page cache state moved")
	}
	pageCacheGlobals.FseparateCache = 1
	return nil
}

// PageCacheBytes reports how many bytes the page caches of every SQLite
// connection in the process hold now, and the most they have held since the
// process started. The memory comes from SQLite's C allocator, outside the Go
// heap and its accounting.
//
// The pinned driver builds SQLite with SQLITE_DEFAULT_MEMSTATUS=0, so
// sqlite3_memory_used stays 0; turning the allocator statistics on would put
// a mutex on every SQLite allocation for the life of the process. The page
// cache keeps its own counter regardless: with no SQLITE_CONFIG_PAGECACHE
// buffer every page is an "overflow" allocation, counted under the page-cache
// mutex.
func PageCacheBytes() (current, peak int64) {
	tls := libc.NewTLS()
	defer tls.Close()
	out := tls.Alloc(16)
	defer tls.Free(16)
	high := out + 8
	if sqlite3.Xsqlite3_status64(tls, sqlite3.SQLITE_STATUS_PAGECACHE_OVERFLOW, out, high, 0) != sqlite3.SQLITE_OK {
		return 0, 0
	}
	return **(**int64)(unsafe.Pointer(&out)), **(**int64)(unsafe.Pointer(&high))
}
