package store_sqlite

import (
	"context"
	"sync/atomic"
	"time"
	"unsafe"

	modernsqlite "modernc.org/sqlite"
)

// The writer connection's page-cache counters.
//
// Every write runs on the writer pool's one connection under the write gate,
// so the gate's release is the end of a write: the holder has committed and
// handed the connection back. There, still holding the gate, the counters of
// that connection are read with reset and added to the store's sums
// (ReaderWaitMark.WriterCache*). The writer's page cache is cache_size
// -32768: 32 MiB, 8,192 pages of 4 KiB.
//
// The connection is taken without waiting: when a holder still has it (a
// transaction or a *sql.Conn kept past the gate, a bulk window's pinned
// connection), the sample is skipped and counted in the next one.

type writerCacheCounters struct {
	hits, misses, spills atomic.Int64
	skipped              atomic.Int64
	releases             atomic.Uint64
}

// Counter status is cumulative/reset-on-read. Sampling less often preserves
// totals while avoiding a context/timer + SQL pool acquisition on every short
// write. An explicit collector bypasses this cadence to support catch-up and
// tests; the first power-of-two interval remains bounded to 16 releases.
const writerCacheSampleEvery = 16

// writerCacheTakeWait bounds the wait for the writer connection at a release:
// a free connection is taken at once, a held one is not waited for.
var writerCacheTakeWait = 100 * time.Microsecond

func (s *Store) installWriterCacheCounters() {
	if s.coreless() || s.writerDB == nil || s.writerDB == s.db {
		return
	}
	f := s.collectWriterCacheCounters
	s.writeMu.onRelease.Store(&f)
	// Identify the writer connection before the first write, so a writer
	// attribution can key that write's hold (writer_attribution.go). Nothing
	// else uses the connection while the store opens.
	ctx, cancel := context.WithTimeout(context.Background(), writerTLSSampleWait)
	defer cancel()
	if conn, err := s.writerDB.Conn(ctx); err == nil {
		_ = conn.Raw(func(dc any) error {
			s.noteWriterTLS(dc)
			return nil
		})
		_ = conn.Close()
	}
}

// writerTLSSampleWait bounds the open-time wait for the idle writer
// connection.
var writerTLSSampleWait = time.Second

// noteWriterTLS records the writer connection's libc TLS, the key of its VFS
// calls: process-wide, and on this store's write gate.
func (s *Store) noteWriterTLS(dc any) {
	if _, tls, ok := driverConnHandles(dc); ok {
		vfsWriterTLS.Store(uintptr(unsafe.Pointer(tls)))
		s.writeMu.writerTLS.Store(uintptr(unsafe.Pointer(tls)))
	}
}

func (s *Store) collectWriterCacheCounters() {
	if s.bulkConn != nil {
		// A bulk window keeps the writer connection pinned across its
		// holds; its counters are read when the window ends.
		return
	}
	if s.writerDB.Stats().Idle == 0 {
		s.writerCache.skipped.Add(1)
		return
	}
	if s.writerCache.releases.Add(1)%writerCacheSampleEvery != 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), writerCacheTakeWait)
	defer cancel()
	s.collectWriterCacheCountersContext(ctx)
}

// collectWriterCacheCountersContext samples under the caller-held write gate.
// The release hook supplies its best-effort acquisition deadline; an explicit
// sampler can use its own context when it knows the writer has been returned.
// A failed acquisition leaves SQLite's counters intact for the next sample.
func (s *Store) collectWriterCacheCountersContext(ctx context.Context) {
	if s.bulkConn != nil {
		return
	}
	conn, err := s.writerDB.Conn(ctx)
	if err != nil {
		s.writerCache.skipped.Add(1)
		return
	}
	defer func() { _ = conn.Close() }()
	_ = conn.Raw(func(dc any) error {
		s.noteWriterTLS(dc)
		st, ok := dc.(modernsqlite.DBStatus)
		if !ok {
			return nil
		}
		if n, _, err := st.Status(modernsqlite.DBStatusCacheHit, true); err == nil {
			s.writerCache.hits.Add(int64(n))
		}
		if n, _, err := st.Status(modernsqlite.DBStatusCacheMiss, true); err == nil {
			s.writerCache.misses.Add(int64(n))
		}
		if n, _, err := st.Status(modernsqlite.DBStatusCacheSpill, true); err == nil {
			s.writerCache.spills.Add(int64(n))
		}
		return nil
	})
}
