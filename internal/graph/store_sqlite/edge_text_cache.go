package store_sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/zzet/gortex/internal/graph"
)

// Dictionary texts in memory.
//
// An edge row holds keys (edge_dictionary.go). Looking up two or three texts per
// row costs more than reading the row, so edgeTextCache keeps the texts of the first
// keys in memory. A query returns those keys as they are and looks up the rest:
//
//	CASE WHEN to_key > <last key in memory> THEN (SELECT text ...) ELSE to_key END
//
// Nothing has to be invalidated. Keys only grow and are never used again, so a
// commit neither changes a text in memory nor adds one below the last key, and a
// key that was removed stays readable until no row can name it. The texts must
// have been loaded before the query's snapshot began: use them for autocommit
// reads, and the plain columns inside a transaction that was already open.
//
// Loading may stop at any key, so a dictionary over the memory limit costs its
// last keys their speed and nothing else.
type edgeTextCache struct {
	symbols, paths edgeTextTable
	// full is set when the memory limit kept texts out.
	full bool

	// edgeColsLight and qualifiedEdgeColsLight, looking up later keys only.
	cols, qualifiedCols string
}

const (
	edgeTextChunkKeys = 256
	// edgeTextRemoved marks a key without a text.
	edgeTextRemoved = math.MaxUint32
	// edgeTextLoadChunks is how much one load statement reads. No key at or
	// below the highest one can appear later, so the statements need not share a
	// snapshot, and none holds one for long.
	edgeTextLoadChunks = 64
	// edgeTextLoadAfter is how many texts queries look up before loading pays.
	edgeTextLoadAfter = 4096
	// defaultEdgeTextBytes holds about 1.3 million node ids.
	defaultEdgeTextBytes = 64 << 20
)

// edgeTextChunk packs the texts of consecutive keys. Most node ids start with
// the path of a file that records edges, so a text is a path key and the rest.
type edgeTextChunk struct {
	path  [edgeTextChunkKeys]uint32 // 0 for none, or edgeTextRemoved
	start [edgeTextChunkKeys + 1]uint32
	text  string
}

type edgeTextTable struct {
	chunks []*edgeTextChunk // nil when no key of the chunk has a text
	last   int64            // the last key in memory; -1 before loading
}

// noEdgeTextCache looks up every text.
var noEdgeTextCache = &edgeTextCache{symbols: edgeTextTable{last: -1}, paths: edgeTextTable{last: -1},
	cols: edgeColsLight, qualifiedCols: qualifiedEdgeColsLight}

// edgeTextBytes is the memory limit per open store. GORTEX_SQLITE_EDGE_TEXTS_MB
// overrides it, and 0 looks up every text.
func edgeTextBytes() int64 {
	mb, err := strconv.ParseUint(strings.TrimSpace(os.Getenv("GORTEX_SQLITE_EDGE_TEXTS_MB")), 10, 20)
	if err != nil {
		return defaultEdgeTextBytes
	}
	return int64(mb) << 20
}

// load returns t extended by the keys that were added since, or a new copy
// without the removed ones when fresh is set. Paths come first: they are few,
// every row needs one, and node ids refer to them.
func (t *edgeTextCache) load(ctx context.Context, db *sql.DB, limit int64, fresh bool) (*edgeTextCache, error) {
	if fresh {
		t = noEdgeTextCache
	}
	next := new(edgeTextCache)
	paths, used, err := t.paths.load(ctx, db, "edge_paths", nil, limit)
	if err != nil {
		return nil, err
	}
	next.paths = paths.edgeTextTable
	keptSymbols := t.symbols
	if t.paths.lost(&next.paths) {
		// A text in memory may start with a path that no longer is.
		keptSymbols = noEdgeTextCache.symbols
	}
	pathKeys := make(map[string]uint32)
	for key := int64(1); key <= next.paths.last; key++ {
		if _, text, ok := next.paths.raw(key); ok && text != "" && key < edgeTextRemoved {
			pathKeys[text] = uint32(key)
		}
	}
	symbols, _, err := keptSymbols.load(ctx, db, "symbol_ids", pathKeys, limit-used)
	if err != nil {
		return nil, err
	}
	next.symbols, next.full = symbols.edgeTextTable, paths.full || symbols.full
	symbolBound, pathBound := strconv.FormatInt(next.symbols.last, 10), strconv.FormatInt(next.paths.last, 10)
	next.cols = lookUpLaterKeys(edgeColsLight, symbolBound, pathBound)
	next.qualifiedCols = lookUpLaterKeys(qualifiedEdgeColsLight, symbolBound, pathBound)
	return next, nil
}

type loadedEdgeTextTable struct {
	edgeTextTable
	full bool
}

// load returns t extended up to the last key of table, or up to the last chunk
// that fits limit, and the memory it uses.
func (t edgeTextTable) load(ctx context.Context, db *sql.DB, table string, paths map[string]uint32, limit int64) (next loadedEdgeTextTable, used int64, err error) {
	var last int64
	if err := db.QueryRowContext(ctx, `SELECT coalesce(max(key), 0) FROM `+table).Scan(&last); err != nil {
		return next, 0, err
	}
	chunks := make([]*edgeTextChunk, 0, last/edgeTextChunkKeys+1)
	// add takes the next chunk unless it is over the limit.
	add := func(chunk *edgeTextChunk) bool {
		if used+chunk.bytes() > limit {
			next.chunks, next.last, next.full = chunks, int64(len(chunks))*edgeTextChunkKeys-1, true
			return false
		}
		used += chunk.bytes()
		chunks = append(chunks, chunk)
		return true
	}
	// The last chunk may have been loaded half full. Read it again.
	kept := (t.last + 1) / edgeTextChunkKeys
	for _, chunk := range t.chunks[:min(kept, int64(len(t.chunks)))] {
		if !add(chunk) {
			return next, used, nil
		}
	}
	for int64(len(chunks))*edgeTextChunkKeys <= last {
		batch := make([]*edgeTextChunk, min(edgeTextLoadChunks, last/edgeTextChunkKeys+1-int64(len(chunks))))
		if err := loadEdgeTextChunks(ctx, db, table, batch, int64(len(chunks))*edgeTextChunkKeys, last, paths); err != nil {
			return next, 0, err
		}
		for _, chunk := range batch {
			if !add(chunk) {
				return next, used, nil
			}
		}
	}
	next.chunks, next.last = chunks, max(last, t.last)
	return next, used, nil
}

// loadEdgeTextChunks reads the keys from first up to last, or up to the end of
// chunks.
func loadEdgeTextChunks(ctx context.Context, db *sql.DB, table string, chunks []*edgeTextChunk, first, last int64, paths map[string]uint32) error {
	rows, err := db.QueryContext(ctx, `SELECT key, text FROM `+table+` WHERE key BETWEEN ? AND ? ORDER BY key`,
		first, min(last, first+int64(len(chunks))*edgeTextChunkKeys-1))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var (
		chunk *edgeTextChunk
		index = int64(-1)
		slot  int // the first one whose start is not set
		text  []byte
		key   int64
		raw   sql.RawBytes
	)
	finish := func() {
		if chunk == nil {
			return
		}
		for ; slot < len(chunk.start); slot++ {
			chunk.start[slot] = uint32(len(text))
		}
		chunk.text = string(text)
	}
	for rows.Next() {
		if err := rows.Scan(&key, &raw); err != nil {
			return err
		}
		if at := (key - first) / edgeTextChunkKeys; at != index {
			finish()
			chunk, index, slot, text = new(edgeTextChunk), at, 0, text[:0]
			for i := range chunk.path {
				chunk.path[i] = edgeTextRemoved
			}
			chunks[at] = chunk
		}
		at := int((key - first) % edgeTextChunkKeys)
		for ; slot <= at; slot++ {
			chunk.start[slot] = uint32(len(text))
		}
		chunk.path[at] = 0
		if n := bytes.Index(raw, []byte("::")); n > 0 {
			if path := paths[string(raw[:n])]; path != 0 {
				chunk.path[at], raw = path, raw[n:]
			}
		}
		text = append(text, raw...)
	}
	finish()
	return rows.Err()
}

// lost reports whether next, which was loaded from t, misses a text of t.
func (t *edgeTextTable) lost(next *edgeTextTable) bool {
	for at, chunk := range t.chunks {
		if at < len(next.chunks) && next.chunks[at] == chunk {
			continue
		}
		for first, slot := int64(at)*edgeTextChunkKeys, int64(0); slot < edgeTextChunkKeys; slot++ {
			if _, _, held := t.raw(first + slot); !held {
				continue
			}
			if _, _, holds := next.raw(first + slot); !holds {
				return true
			}
		}
	}
	return false
}

func (c *edgeTextChunk) bytes() int64 {
	size := int64(unsafe.Sizeof(c))
	if c != nil {
		size += int64(unsafe.Sizeof(*c)) + int64(len(c.text))
	}
	return size
}

// raw returns the leading path's key and the rest of a text. The rest belongs to
// its chunk: a caller must not let it out, or one edge would keep a whole chunk.
func (t *edgeTextTable) raw(key int64) (path uint32, rest string, ok bool) {
	at, slot := key/edgeTextChunkKeys, key%edgeTextChunkKeys
	if key < 0 || at >= int64(len(t.chunks)) || t.chunks[at] == nil || t.chunks[at].path[slot] == edgeTextRemoved {
		return 0, "", false
	}
	chunk := t.chunks[at]
	return chunk.path[slot], chunk.text[chunk.start[slot]:chunk.start[slot+1]], true
}

func (t *edgeTextCache) text(table *edgeTextTable, key int64) (text string, ok bool) {
	path, rest, ok := table.raw(key)
	if !ok || path == 0 {
		return strings.Clone(rest), ok
	}
	_, prefix, ok := t.paths.raw(int64(path))
	return prefix + rest, ok
}

var edgeTextLookup = regexp.MustCompile(`\(SELECT text FROM (symbol_ids|edge_paths) WHERE key = ([a-z_.]+)\)`)

// lookUpLaterKeys rewrites the text lookups of a column list to return a key up
// to its bound as it is. A bound is a number or a parameter.
func lookUpLaterKeys(cols, symbolBound, pathBound string) string {
	return edgeTextLookup.ReplaceAllStringFunc(cols, func(lookup string) string {
		match := edgeTextLookup.FindStringSubmatch(lookup)
		bound := symbolBound
		if match[1] == "edge_paths" {
			bound = pathBound
		}
		return `CASE WHEN ` + match[2] + ` > ` + bound + ` THEN ` + lookup + ` ELSE ` + match[2] + ` END`
	})
}

// boundEdgeSQL is edgeReader.sql for a prepared statement, which takes the last
// keys in memory as its first two arguments (edgeReader.bounds).
func boundEdgeSQL(query string, known ...string) string {
	r := edgeReader{edgeTextCache: &edgeTextCache{
		cols:          lookUpLaterKeys(edgeColsLight, "?1", "?2"),
		qualifiedCols: lookUpLaterKeys(qualifiedEdgeColsLight, "?1", "?2"),
	}}
	return r.sql(query, known...)
}

// edgeReader turns the rows of one query into edges. Its scratch space belongs
// to that query's cursor.
type edgeReader struct {
	*edgeTextCache
	store *Store

	from, to, file      edgeTextColumn
	lost                bool // a key of the row has no text
	kind                string
	line                int
	confidence          float64
	label, origin, tier string
	crossRepo           int64
	meta                sql.RawBytes
	promoted            promotedEdgeMeta
	columns             [14]any
}

// edgeTextColumn is one scanned dictionary column: a text, or a key in memory.
type edgeTextColumn struct {
	value any
	key   int64 // of text, when it came from memory
	text  string
}

// newEdgeReader is for one query, and for a transaction's queries when it is
// created before the transaction reads.
func (s *Store) newEdgeReader() *edgeReader {
	texts := noEdgeTextCache
	if !s.coreless() {
		if loaded := s.edgeTextLoader.loaded.Load(); loaded != nil {
			texts = loaded
		}
	}
	r := &edgeReader{edgeTextCache: texts, store: s}
	r.from.key, r.to.key, r.file.key = -1, -1, -1
	r.columns = [...]any{&r.from.value, &r.to.value, &r.kind, &r.file.value, &r.line, &r.confidence, &r.label,
		&r.origin, &r.tier, &r.crossRepo, &r.meta, &r.promoted.resolveTerminal, &r.promoted.resolveTerminalReason, &r.promoted.semanticSource}
	return r
}

// sql is query with its edge columns restricted to look up later keys only.
// known names key columns whose text the query already has, each followed by the
// expression for that text: those are not looked up at all.
func (r *edgeReader) sql(query string, known ...string) string {
	query = strings.ReplaceAll(query, edgeColsLight, useKnownTexts(r.cols, known))
	return strings.ReplaceAll(query, qualifiedEdgeColsLight, useKnownTexts(r.qualifiedCols, known))
}

func useKnownTexts(cols string, known []string) string {
	for i := 0; i < len(known); i += 2 {
		cols = strings.Replace(cols, `(SELECT text FROM symbol_ids WHERE key = `+known[i]+`)`, known[i+1], 1)
	}
	return cols
}

// scan reads a row of lookupEdgeCols or lookupQualifiedEdgeCols. A nil edge is a
// row to skip.
//
// Metadata is decoded before the cursor moves, so the scanner may alias the
// driver's buffer.
func (r *edgeReader) scan(row rowScanner) (*graph.Edge, error) {
	e, err := r.scanAny(row)
	return r.keep(e, graph.StructuralPathSQLiteFullRead), err
}

// scanAny is scan for a caller that takes every row. Only an edge that names a
// lost text is nil.
func (r *edgeReader) scanAny(row rowScanner) (*graph.Edge, error) {
	e, err := r.scanColumns(row, r.columns[:])
	if e == nil {
		return nil, err
	}
	if len(r.meta) > 0 {
		if e.Meta, err = decodeMeta(r.meta); err != nil {
			return nil, err
		}
	}
	// Restore the promoted columns into Meta. They are authoritative for
	// rows written after the promotion; a NULL column (pre-promotion rows)
	// is left alone so any blob-carried value survives.
	restorePromotedEdgeMeta(e, r.promoted)
	return e, nil
}

// scanLight reads a row of edgeColsLight: an edge without its metadata, whose
// decoding dominates a large scan.
func (r *edgeReader) scanLight(row rowScanner) (*graph.Edge, error) {
	e, err := r.scanColumns(row, r.columns[:10])
	return r.keep(e, graph.StructuralPathSQLiteLightRead), err
}

func (r *edgeReader) scanColumns(row rowScanner, columns []any) (*graph.Edge, error) {
	if err := row.Scan(columns...); err != nil {
		return nil, err
	}
	e := &graph.Edge{Kind: graph.EdgeKind(r.kind), Line: r.line, Confidence: r.confidence, ConfidenceLabel: r.label,
		Origin: r.origin, Tier: r.tier, CrossRepo: r.crossRepo != 0}
	var err error
	if e.From, err = r.decode(&r.from, &r.symbols); err != nil {
		return nil, err
	}
	if e.To, err = r.decode(&r.to, &r.symbols); err != nil {
		return nil, err
	}
	if e.FilePath, err = r.decode(&r.file, &r.paths); err != nil {
		return nil, err
	}
	if r.lost {
		r.lost = false
		r.store.noteLostEdgeText(e)
		return nil, nil
	}
	return e, nil
}

func (r *edgeReader) decode(column *edgeTextColumn, table *edgeTextTable) (string, error) {
	switch value := column.value.(type) {
	case string:
		r.store.noteEdgeTextLookup()
		return value, nil
	case int64:
		// The edges of one read mostly share an endpoint and their file.
		if value != column.key {
			text, ok := r.text(table, value)
			if !ok {
				r.lost = true
				return "", nil
			}
			column.key, column.text = value, text
		}
		return column.text, nil
	case nil:
		r.lost = true
		return "", nil
	default:
		return "", fmt.Errorf("edge text column holds %T", value)
	}
}

func (r *edgeReader) keep(e *graph.Edge, path graph.StructuralDropPath) *graph.Edge {
	if e != nil && graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
		r.store.noteStructuralReadDrop(path, e)
		return nil
	}
	return e
}

// noteLostEdgeText logs the first edge that reads skip because a text it names is
// not in the store. No write leaves one: the store is damaged. Failing every read
// that reaches the row would stop the daemon again after each restart.
func (s *Store) noteLostEdgeText(e *graph.Edge) {
	if s.coreless() || s.edgeTextLoader.lost.Swap(true) {
		return
	}
	log.Printf("store_sqlite: damaged edges are skipped, this is the first: a text it names is missing from=%q to=%q kind=%s file=%q line=%d",
		e.From, e.To, e.Kind, e.FilePath, e.Line)
}

// bounds are the first two arguments of a boundEdgeSQL statement.
func (r *edgeReader) bounds() (symbols, paths int64) { return r.symbols.last, r.paths.last }

// edgeTextLoader keeps edgeTextCache up to date for one open store. Queries count the
// texts they look up, and enough of them wake the worker: it adds the keys
// written since the last load, so an idle or short-lived store loads nothing.
type edgeTextLoader struct {
	loaded  atomic.Pointer[edgeTextCache]
	lookups atomic.Int64
	removed atomic.Bool // keys may have been deleted: read everything again
	lost    atomic.Bool // an edge that names a lost text was logged

	wake   chan struct{} // nil when this store looks up every text
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *Store) noteEdgeTextLookup() {
	if s.coreless() || s.edgeTextLoader.wake == nil || s.edgeTextLoader.lookups.Add(1) != edgeTextLoadAfter {
		return
	}
	if texts := s.edgeTextLoader.loaded.Load(); texts != nil && texts.full && !s.edgeTextLoader.removed.Load() {
		return // the lookups are for keys over the limit
	}
	select {
	case s.edgeTextLoader.wake <- struct{}{}:
	default:
	}
}

// startEdgeTextWorker starts the worker that loads texts and deletes the ones no
// edge names any more (edge_key_sweep.go). Like the maintenance lane, it starts
// with the store and not in the query that needs it.
func (s *Store) startEdgeTextWorker() {
	limit := edgeTextBytes()
	ctx, cancel := context.WithCancel(context.Background())
	l, wake := &s.edgeTextLoader, make(chan struct{}, 1)
	l.cancel, l.done = cancel, make(chan struct{})
	if limit > 0 {
		l.wake = wake
	}
	sweep := newEdgeKeySweep()
	go func() {
		defer close(l.done)
		look := time.NewTicker(edgeKeySweepPoll)
		defer look.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-look.C:
				if !sweep.due(ctx, s) {
					continue
				}
				if err := s.sweepEdgeKeys(ctx, &sweep); err != nil && ctx.Err() == nil && !errors.Is(err, ErrMaintenanceBusy) {
					log.Printf("store_sqlite: unused edge keys not deleted error=%q", err)
					sweep = edgeKeySweep{seen: sweep.seen, swept: edgeRowsWritten.Load(), edges: sweep.edges, known: true}
				}
				if !l.removed.Load() || l.loaded.Load() == nil {
					continue
				}
			}
			if err := s.loadEdgeTexts(ctx, limit); err != nil && ctx.Err() == nil {
				log.Printf("store_sqlite: edge texts not loaded error=%q", err)
			}
		}
	}()
}

func (s *Store) loadEdgeTexts(ctx context.Context, limit int64) error {
	l := &s.edgeTextLoader
	defer l.lookups.Store(0)
	texts, fresh := l.loaded.Load(), l.removed.Swap(false)
	if texts == nil {
		texts = noEdgeTextCache
	}
	started := time.Now()
	next, err := texts.load(ctx, s.backgroundDB, limit, fresh)
	if err != nil {
		if fresh {
			l.removed.Store(true)
		}
		return err
	}
	l.loaded.Store(next)
	if took := time.Since(started); took > 500*time.Millisecond {
		log.Printf("store_sqlite: edge texts loaded symbols=%d paths=%d full=%t duration=%s", next.symbols.last, next.paths.last, next.full, took.Round(time.Millisecond))
	}
	return nil
}

func (s *Store) stopEdgeTextWorker() {
	if l := &s.edgeTextLoader; l.cancel != nil {
		l.cancel()
		<-l.done
	}
}
