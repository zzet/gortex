package store_sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"
)

// Unused keys.
//
// An edge that is deleted, or gets another target, leaves its texts behind in
// the dictionaries (edge_dictionary.go). The sweep deletes the keys no edge
// names any more:
//
//  1. It reads the keys of every edge, one generation at a time. No writer waits
//     for that.
//  2. It deletes the others in short transactions. What it read is out of date by
//     then, so the statement that deletes a key asks the edge indexes for it once
//     more, in every generation. Nothing has to tell the sweep about a write.
//
// A text that is written again gets a new key, so texts in memory
// (edge_text_cache.go) stay right. They are loaded again to forget the old ones.
//
// The sweep gives way to every write. The keys it has left are kept for its next
// turn.
type edgeKeySweep struct {
	seen  int64 // edgeRowsWritten at the last look
	swept int64 // edgeRowsWritten at the last sweep, or when the store was opened
	edges int64 // how many edges there were at the last sweep, or at the first look
	known bool  // swept counts what earlier processes left

	// unused is what is left to delete. until is the row number to record when it
	// is all gone.
	reading time.Time
	unused  []unusedEdgeKeys
	until   int64
	removed int64
}

type unusedEdgeKeys struct {
	table string
	keys  []int64
}

// newEdgeKeySweep is for a store that is being opened.
func newEdgeKeySweep() edgeKeySweep {
	return edgeKeySweep{seen: -1, swept: edgeRowsWritten.Load()}
}

var (
	// edgeKeySweepPoll is how often the worker looks whether a sweep is due. It
	// starts one after a whole interval without a written edge.
	edgeKeySweepPoll = 30 * time.Second
	// edgeKeySweepMinRows is how many edge rows are written before a sweep pays.
	// On a store with many edges it is one in edgeKeySweepShare of them.
	edgeKeySweepMinRows int64 = 50_000
)

const (
	edgeKeySweepShare = 8

	// One delete aims at half of edgeKeySweepHold and gets as many keys as that
	// takes.
	edgeKeySweepHold     = 10 * time.Millisecond
	edgeKeySweepMinBatch = 32
	edgeKeySweepMaxBatch = 8192
	// edgeKeySweepLimit bounds one delete that hits a cold cache.
	edgeKeySweepLimit = time.Second
)

// edgeKeySweepTableSQL records the last sweep: the row number the last edge had
// and how many edges there were. The next process finds from them how many were
// added and how many deleted since.
const edgeKeySweepTableSQL = `CREATE TABLE IF NOT EXISTS edge_key_sweep (
    id        INTEGER PRIMARY KEY CHECK (id = 1),
    edge_seq  INTEGER NOT NULL,
    edge_rows INTEGER NOT NULL
);
`

const edgeSeqSQL = `(SELECT coalesce(max(seq), 0) FROM sqlite_sequence WHERE name = 'edges')`

// deleteUnusedKeysSQL deletes the bound keys of a dictionary that no edge of any
// generation names.
var deleteUnusedKeysSQL = map[string]string{
	"symbol_ids": `DELETE FROM symbol_ids WHERE key IN (SELECT value FROM json_each(?))
 AND NOT EXISTS (SELECT 1 FROM edges INDEXED BY edges_by_to WHERE view_gen IN ` + edgeGenerationsSQL + ` AND to_key = symbol_ids.key)
 AND NOT EXISTS (SELECT 1 FROM edges INDEXED BY edges_by_from WHERE view_gen IN ` + edgeGenerationsSQL + ` AND from_key = symbol_ids.key)`,
	"edge_paths": `DELETE FROM edge_paths WHERE key IN (SELECT value FROM json_each(?))
 AND NOT EXISTS (SELECT 1 FROM edges INDEXED BY edges_by_file WHERE view_gen IN ` + edgeGenerationsSQL + ` AND file_key = edge_paths.key)`,
}

// due reports whether enough edges were written since the last sweep, and none
// since the last look.
func (w *edgeKeySweep) due(ctx context.Context, s *Store) bool {
	written := edgeRowsWritten.Load()
	quiet := written == w.seen
	w.seen = written
	if !quiet || s.bulkWindowOpen.Load() || s.writeWanted() || s.buildLaneBusy() {
		return false
	}
	if len(w.unused) > 0 {
		return true
	}
	if !w.known {
		var seq, sweptSeq, sweptRows int64
		if err := s.backgroundDB.QueryRowContext(ctx, `SELECT `+edgeSeqSQL+`, (SELECT count(*) FROM edges),
 coalesce((SELECT edge_seq FROM edge_key_sweep), 0), coalesce((SELECT edge_rows FROM edge_key_sweep), 0)`).Scan(&seq, &w.edges, &sweptSeq, &sweptRows); err != nil {
			return false
		}
		// An edge that got another target counts only in the process that wrote it.
		added := seq - sweptSeq
		deleted := max(sweptRows+added-w.edges, 0)
		w.known, w.swept = true, min(w.swept, written-added-deleted)
	}
	return written-w.swept >= max(edgeKeySweepMinRows, w.edges/edgeKeySweepShare)
}

// sweepEdgeKeys runs a sweep, or what the last one left of it, on the
// maintenance lane. It returns ErrMaintenanceBusy when it gave way.
func (s *Store) sweepEdgeKeys(ctx context.Context, w *edgeKeySweep) error {
	return s.runMaintenance(ctx, maintenanceEdgeKeySweep, true, func(runCtx context.Context) error {
		if len(w.unused) == 0 {
			if err := w.read(runCtx, s); err != nil {
				return err
			}
		}
		batch := edgeKeySweepMinBatch
		for len(w.unused) > 0 {
			next := &w.unused[0]
			if len(next.keys) == 0 {
				w.unused = w.unused[1:]
				continue
			}
			count := min(batch, len(next.keys))
			started := time.Now()
			removed, err := s.deleteUnusedKeys(ctx, runCtx, next.table, next.keys[:count])
			if err != nil {
				return err
			}
			took := time.Since(started)
			w.removed += removed
			next.keys = next.keys[count:]
			switch {
			case took < edgeKeySweepHold/2:
				batch = min(2*batch, edgeKeySweepMaxBatch)
			case took > edgeKeySweepHold:
				batch = max(batch/2, edgeKeySweepMinBatch)
			}
			// As long for the others as for the sweep.
			select {
			case <-runCtx.Done():
				return runCtx.Err()
			case <-time.After(max(took, edgeKeySweepHold/2)):
			}
		}
		return w.finish(ctx, runCtx, s)
	})
}

// read finds the keys no edge names. One that is interrupted changes nothing, so
// the sweep stays due.
func (w *edgeKeySweep) read(ctx context.Context, s *Store) error {
	next := edgeKeySweep{seen: w.seen, swept: edgeRowsWritten.Load(), known: true, reading: time.Now()}
	var symbols, paths int64
	if err := s.backgroundDB.QueryRowContext(ctx, `SELECT `+edgeSeqSQL+`,
 (SELECT max(key) FROM symbol_ids), (SELECT max(key) FROM edge_paths)`).Scan(&next.until, &symbols, &paths); err != nil {
		return err
	}
	namedSymbols, namedPaths := newKeySet(symbols), newKeySet(paths)
	var generations []int64
	if err := s.scanKeys(ctx, `SELECT view_gen FROM `+edgeGenerationsSQL, func(key int64) { generations = append(generations, key) }); err != nil {
		return err
	}
	for _, generation := range generations {
		if err := next.readGeneration(ctx, s, generation, namedSymbols, namedPaths); err != nil {
			return err
		}
	}
	for _, dictionary := range []struct {
		table string
		last  int64
		named keySet
	}{{"symbol_ids", symbols, namedSymbols}, {"edge_paths", paths, namedPaths}} {
		unused := unusedEdgeKeys{table: dictionary.table}
		if err := s.scanKeys(ctx, `SELECT key FROM `+dictionary.table+` WHERE key BETWEEN 1 AND ? ORDER BY key`, func(key int64) {
			if !dictionary.named.has(key) {
				unused.keys = append(unused.keys, key)
			}
		}, dictionary.last); err != nil {
			return err
		}
		next.unused = append(next.unused, unused)
	}
	*w = next
	return nil
}

func (w *edgeKeySweep) readGeneration(ctx context.Context, s *Store, generation int64, symbols, paths keySet) error {
	rows, err := s.backgroundDB.QueryContext(ctx, `SELECT from_key, to_key, file_key FROM edges INDEXED BY edges_by_from_line_kind WHERE view_gen = ?`, generation)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var from, to, file int64
	for rows.Next() {
		if err := rows.Scan(&from, &to, &file); err != nil {
			return err
		}
		symbols.add(from)
		symbols.add(to)
		paths.add(file)
		w.edges++
	}
	return rows.Err()
}

func (s *Store) scanKeys(ctx context.Context, query string, yield func(int64), args ...any) error {
	rows, err := s.backgroundDB.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var key int64
	for rows.Next() {
		if err := rows.Scan(&key); err != nil {
			return err
		}
		yield(key)
	}
	return rows.Err()
}

func (s *Store) deleteUnusedKeys(ctx, runCtx context.Context, table string, keys []int64) (int64, error) {
	payload, err := json.Marshal(keys)
	if err != nil {
		return 0, err
	}
	var removed int64
	err = s.sweepWrite(ctx, runCtx, func(ctx context.Context) error {
		// Before the delete: one that was cancelled may still have committed, and
		// the sweep may give way after any of them.
		s.edgeTextLoader.removed.Store(true)
		result, err := s.writerDB.ExecContext(ctx, deleteUnusedKeysSQL[table], string(payload))
		if err != nil {
			return err
		}
		removed, err = result.RowsAffected()
		return err
	})
	return removed, err
}

// sweepWrite runs one short write unless somebody else wants to.
func (s *Store) sweepWrite(ctx, runCtx context.Context, write func(context.Context) error) error {
	if err := s.boundIncrementalVacuumWAL(ctx, runCtx); err != nil {
		return err
	}
	if err := s.lockWriterForReclaim(ctx, runCtx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if s.writerContendedLocked() || len(s.denseIndexesMissingNames()) > 0 {
		return fmt.Errorf("%w: %s: writer wanted", ErrMaintenanceBusy, maintenanceEdgeKeySweep)
	}
	yielded, err := s.boundedStep(runCtx, edgeKeySweepLimit, write)
	if err != nil && ctx.Err() == nil && (yielded || runCtx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || isSQLiteBusyErr(err)) {
		return fmt.Errorf("%w: %s: %w", ErrMaintenanceBusy, maintenanceEdgeKeySweep, err)
	}
	return err
}

func (w *edgeKeySweep) finish(ctx, runCtx context.Context, s *Store) error {
	if err := s.sweepWrite(ctx, runCtx, func(ctx context.Context) error {
		_, err := s.writerDB.ExecContext(ctx, `INSERT INTO edge_key_sweep(id, edge_seq, edge_rows) VALUES (1, ?, ?)
ON CONFLICT (id) DO UPDATE SET edge_seq = excluded.edge_seq, edge_rows = excluded.edge_rows`, w.until, w.edges)
		return err
	}); err != nil {
		return err
	}
	if w.removed > 0 {
		log.Printf("store_sqlite: unused edge keys deleted keys=%d edges=%d duration=%s", w.removed, w.edges, time.Since(w.reading).Round(time.Millisecond))
	}
	return nil
}

// keySet is a set of the keys from 0 to a last one.
type keySet []uint64

func newKeySet(last int64) keySet { return make(keySet, last/64+1) }

// add ignores a key after the last one.
func (k keySet) add(key int64) {
	if at := key / 64; key >= 0 && at < int64(len(k)) {
		k[at] |= 1 << (key % 64)
	}
}

func (k keySet) has(key int64) bool { return k[key/64]&(1<<(key%64)) != 0 }
