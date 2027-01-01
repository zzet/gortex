package resolver

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// A store checkpoint is a copy of the pending questions, never an authority
// for the edges themselves. The live graph is checked again on replay.
type deferredLSPStore interface {
	LoadDeferredLSP(context.Context) ([][]byte, error)
	SaveDeferredLSP(context.Context, [][]byte) error
}

const (
	// Bump when changing the wire representation or its page and row limits.
	lspCheckpointFormat   = 1
	lspCheckpointPageRows = 512
	// Bound the snapshot even if a provider leaves an unusually large queue.
	// The in-process spool keeps all rows; persist the next questions first.
	lspCheckpointMaxRows = 256 * 1024
)

type lspCheckpointKey struct {
	FilePath string
	Line     int
	From     string
	Kind     graph.EdgeKind
	Target   string
}

type lspCheckpointHeader struct {
	Format int
	Rows   int
	Next   *lspCheckpointKey
}

type lspCheckpointQuestion struct {
	Target string
	Edge   persistedEdgeSpoolSnapshot
}

func (q lspCheckpointQuestion) record() lspSpoolRecord {
	e := q.Edge
	return lspSpoolRecord{
		key:       deferredLSPWorkKey{filePath: e.FilePath, line: e.Line, from: e.From, kind: e.Kind, target: q.Target},
		currentTo: e.To, carried: true, payload: e.snapshot(),
	}
}

// Number pages from the tail. Removing the first few thousand questions
// leaves every complete suffix page byte-identical, so SQLite only writes
// the changed prefix and the cursor. Compress before taking the writer.
func (s *deferredLSPSpool) checkpoint(ctx context.Context, next *deferredLSPWorkKey) ([][]byte, int, error) {
	if s == nil {
		return nil, 0, nil
	}
	count, err := s.pendingCount()
	if err != nil || count == 0 {
		return nil, 0, err
	}
	n := min(count, lspCheckpointMaxRows)
	var start *deferredLSPWorkKey
	if count > n {
		// Above the cap the window moves with the cursor. New rows enter at
		// its tail, so even a short advance can rewrite every saved page.
		start = next
	}
	it := s.iterator(start)
	header := lspCheckpointHeader{Format: lspCheckpointFormat, Rows: n}
	if next != nil {
		header.Next = &lspCheckpointKey{FilePath: next.filePath, Line: next.line, From: next.from, Kind: next.kind, Target: next.target}
	}
	pages := make([][]byte, 1+(n+lspCheckpointPageRows-1)/lspCheckpointPageRows)
	pages[0], err = json.Marshal(header)
	if err != nil {
		return nil, 0, err
	}
	var buf bytes.Buffer
	compressor, err := zlib.NewWriterLevel(&buf, zlib.BestSpeed)
	if err != nil {
		return nil, 0, err
	}
	batch := make([]lspCheckpointQuestion, 0, min(n, lspCheckpointPageRows))
	remaining := n
	for page := len(pages) - 1; page > 0; page-- {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		// Only the first page may be short. A cursor can wrap mid-page.
		size := remaining - (page-1)*lspCheckpointPageRows
		batch = batch[:0]
		for len(batch) < size {
			rows, _, err := it.next(size - len(batch))
			if err != nil {
				return nil, 0, err
			}
			if len(rows) == 0 {
				return nil, 0, fmt.Errorf("deferred LSP spool ended before %d rows", n)
			}
			for _, row := range rows {
				p := row.payload
				batch = append(batch, lspCheckpointQuestion{Target: row.key.target, Edge: persistedEdgeSpoolSnapshot{
					From: p.from, To: p.to, Kind: p.kind, FilePath: p.filePath, Line: p.line, Confidence: p.confidence, ConfidenceLabel: p.confidenceLabel, Origin: p.origin, Tier: p.tier, CrossRepo: p.crossRepo, Meta: p.meta,
				}})
			}
		}
		buf.Reset()
		compressor.Reset(&buf)
		if err := json.NewEncoder(compressor).Encode(batch); err != nil {
			return nil, 0, err
		}
		if err := compressor.Close(); err != nil {
			return nil, 0, err
		}
		pages[page] = bytes.Clone(buf.Bytes())
		remaining -= size
	}
	return pages, count - n, nil
}

func restoreLSPPages(ctx context.Context, s *deferredLSPSpool, pages [][]byte) (*deferredLSPWorkKey, error) {
	var h lspCheckpointHeader
	if err := json.Unmarshal(pages[0], &h); err != nil {
		return nil, err
	}
	if h.Format != lspCheckpointFormat {
		return nil, fmt.Errorf("unsupported deferred LSP checkpoint format %d", h.Format)
	}
	if h.Rows <= 0 || h.Rows > lspCheckpointMaxRows || len(pages) != 1+(h.Rows+lspCheckpointPageRows-1)/lspCheckpointPageRows {
		return nil, fmt.Errorf("invalid deferred LSP checkpoint: %d rows in %d pages", h.Rows, len(pages))
	}
	for i, page := range pages[1:] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reader, err := zlib.NewReader(bytes.NewReader(page))
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(reader)
		closeErr := reader.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		var batch []lspCheckpointQuestion
		if err := json.Unmarshal(raw, &batch); err != nil {
			return nil, err
		}
		if len(batch) != min(h.Rows-i*lspCheckpointPageRows, lspCheckpointPageRows) {
			return nil, fmt.Errorf("invalid deferred LSP checkpoint page %d: %d rows", i+1, len(batch))
		}
		if err := s.appendRecords(len(batch), func(i int) lspSpoolRecord { return batch[i].record() }); err != nil {
			return nil, err
		}
	}
	if h.Next == nil {
		return nil, nil
	}
	k := h.Next
	return &deferredLSPWorkKey{filePath: k.FilePath, line: k.Line, from: k.From, kind: k.Kind, target: k.Target}, nil
}

// restore installs a checkpoint only after all pages decode and commit to the
// private spool. A failed restore never exposes part of the old queue.
func (c *LSPContinuation) restore(ctx context.Context, g graph.Store, logger *zap.Logger) error {
	store, ok := g.(deferredLSPStore)
	if !ok || c.spool != nil {
		return nil
	}
	// This is a cache, not a prerequisite for resolving the graph. A canceled
	// reader, however, has not proved anything about the saved pages.
	discard := func(cause error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
			return cause
		}
		logger.Warn("resolver: discarding unreadable deferred LSP checkpoint", zap.Error(cause))
		if err := store.SaveDeferredLSP(ctx, nil); err != nil {
			logger.Warn("resolver: clearing deferred LSP checkpoint failed", zap.Error(err))
		}
		c.persisted = false
		return ctx.Err()
	}
	pages, err := store.LoadDeferredLSP(ctx)
	if err != nil {
		return discard(err)
	}
	if len(pages) == 0 {
		return nil
	}
	s, err := newDeferredLSPSpool()
	if err != nil {
		return err
	}
	next, err := restoreLSPPages(ctx, s, pages)
	if err != nil {
		s.close()
		return discard(err)
	}
	c.spool = s
	c.cursorSet = next != nil
	if next != nil {
		c.cursor = *next
	}
	c.persisted = true
	return nil
}

// A checkpoint failure must not turn committed edge writes into a failed
// resolve. The continuation still owns the working spool for the next pass.
func (r *Resolver) saveLSPCheckpoint(ctx context.Context) {
	c := r.lspContinuation
	if c == nil || r.lspHelper == nil || (!c.persisted && r.lspDeferredSpool == nil) {
		return
	}
	store, ok := r.graph.(deferredLSPStore)
	if !ok {
		return
	}
	var next *deferredLSPWorkKey
	if r.lspDeferredCursorSet {
		next = &r.lspDeferredCursor
	}
	pages, omitted, err := r.lspDeferredSpool.checkpoint(ctx, next)
	if omitted > 0 {
		r.logger.Warn("resolver: deferred LSP checkpoint row limit", zap.Int("in_process_only", omitted))
	}
	if err == nil {
		err = store.SaveDeferredLSP(ctx, pages)
	}
	if err != nil {
		if ctx.Err() == nil {
			r.logger.Warn("resolver: saving deferred LSP checkpoint failed", zap.Error(err))
		}
		return
	}
	c.persisted = len(pages) > 0
}

// lockWholePass serializes both entry points across graph-lock yields. Load
// the disk copy before taking the graph lock; only the continuation owner
// can see the temporary spool until this pass unlocks.
func (r *Resolver) lockWholePass(ctx context.Context) error {
	c := r.lspContinuation
	if c == nil || r.lspHelper == nil {
		r.mu.Lock()
		return nil
	}
	if err := c.acquire(ctx); err != nil {
		return err
	}
	if err := c.restore(ctx, r.graph, r.logger); err != nil {
		c.mu.Lock()
		close(c.busy)
		c.busy = nil
		c.mu.Unlock()
		return err
	}
	r.mu.Lock()
	r.lspDeferredSpool = c.spool
	r.lspDeferredCursor, r.lspDeferredCursorSet = c.cursor, c.cursorSet
	return nil
}

func (r *Resolver) unlockWholePass() {
	if c := r.lspContinuation; c != nil && r.lspHelper != nil {
		c.release(r)
	}
	r.finishLSPSpoolLocked()
	r.mu.Unlock()
}

// ResumeStartupLSP processes only saved questions on a fresh startup master.
// This does not open the unresolved scan or repeat the global resolve tails.
func (r *Resolver) ResumeStartupLSP(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.lspContinuation == nil || r.lspHelper == nil {
		return nil
	}
	if err := r.lockWholePass(ctx); err != nil {
		return err
	}
	defer r.unlockWholePass()
	if r.lspDeferredSpool == nil {
		return nil
	}
	r.passLSPHelper = r.newPassLSPHelper()
	defer r.clearPassIndexes()
	r.placeholderSrcIdx.beginPass()
	stats := &ResolveStats{}
	defer r.trackPassWriteRefused(&stats.WriteRefused)()
	bridge := r.beginRetryBridgeLocked(RetryTakeOpts{}, func() bool { return stats.WriteRefused })
	defer bridge.finish()
	result, err := r.runDeferredLSP(ctx, stats, true)
	r.logger.Info("resolver: resumed startup LSP questions", zap.Int("attempted", result.attempted), zap.Int("resolved", result.resolved), zap.Duration("elapsed", result.elapsed))
	if err != nil {
		return err
	}
	if stats.WriteRefused {
		return stats.bindingWriteError()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.saveLSPCheckpoint(ctx)
	return ctx.Err()
}
