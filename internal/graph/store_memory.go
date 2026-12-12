package graph

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// MemoryStore is the Tier-3 memory-resident store backend
// (odd/tasks/tier3-memory-store.md, issue davalillo/gortex#19): primary state
// is an in-memory Graph; every mutation is appended to a JSONL journal before
// it is applied; a snapshot dumped through the sqlite bulk loader is the real
// durability boundary (LOCAL-001: the store is a derived cache, so losing an
// un-flushed window costs one free re-reconcile).
//
// The design goal is the write pattern, not raw durability: the journal turns
// the sqlite read-modify-write amplification (~10^6x for a single small edit)
// into one sequential append per mutation (~1x).
//
// The backing *Graph is NOT embedded: composition keeps every unjournaled
// write method off the MemoryStore method set, so a capability assertion
// against the live store can only reach a journaled implementation
// (PR #901 review R1). Reads are forwarded explicitly in
// store_memory_reads.go; every write the memory backend exposes lives in this
// file or store_memory_capabilities.go and journals before it applies.
type MemoryStore struct {
	graph *Graph

	// applyMu serializes journal-append + delegate-apply inside one critical
	// section per mutation (issue davalillo/gortex#20): without it, two
	// concurrent writers can interleave as A-journals, B-journals, B-applies,
	// A-applies and the journal order no longer matches the applied order —
	// a post-crash replay would diverge from the state that actually existed.
	applyMu sync.Mutex

	mu          sync.Mutex
	journalPath string
	journalFile *os.File
	journalW    *bufio.Writer
	journalCW   *countWriter
	journalEnc  *json.Encoder
	journalErr  error

	// fts is the optional in-RAM FTS engine (issue davalillo/gortex#21):
	// a store_sqlite.Store on a ":memory:" DSN answering the FTS side of
	// search with the sqlite backend's own SQL. Derived state — not
	// journaled, not persisted, rebuilt from resident graph state at boot.
	// See store_memory_fts.go.
	fts FTSEngine

	// mtimes is the per-repo file-mtime sidecar (issue davalillo/gortex#26):
	// the same rows store_sqlite keeps in its file_mtimes table, held in RAM
	// so the memory backend satisfies the FileMtime* capability family and
	// warm boots can seed ReconcileRepoCtx from the store. Not journaled —
	// a crash rolls mtimes back to the last snapshot, which only costs one
	// extra reconcile (files look changed), never a wrong result. The
	// snapshot dump persists it and the snapshot load restores it; see
	// serverstack/backend_memory.go.
	mtimeMu sync.Mutex
	mtimes  map[string]map[string]int64

	// Replay diagnostics (issue davalillo/gortex#25 batch A). Written only
	// by ReplayJournal while it holds applyMu; read afterwards via
	// ReplayAnomalies. Not journaled, not persisted.
	replayUnknownOps     int
	replayCorruptMidFile bool
	replayCorruptLine    int
	replaySkippedStale   bool
	replayEpochStale     bool

	// Torn-suffix repair state (PR #901 review S1). Same lifecycle as the
	// diagnostics above: written by ReplayJournal (which resets all four),
	// consumed by OpenJournal, not journaled, not persisted.
	// replayValidOffset is the byte boundary of the records consumed so
	// far; replayTornTail says replay stopped on a record a crash cut
	// short (undecodable); replayNeedsTerminator says the last record's
	// JSON landed but its '\n' did not — durable, never truncated, but the
	// file needs a terminator before the next append; journalTruncated
	// records what OpenJournal then removed from the file so new appends
	// cannot land behind an unreplayable record. OpenJournal clears the
	// three replay* fields once consumed, so a second open can neither
	// re-truncate nor re-terminate at a stale boundary.
	replayValidOffset     int64
	replayTornTail        bool
	replayNeedsTerminator bool
	journalTruncated      int64

	// epoch is the snapshot generation this store's state belongs to (issue
	// davalillo/gortex#23): 0 on a fresh store, set from the epoch sidecar
	// at load, bumped by every journal reset that follows a successful
	// snapshot. Journaled via the journal_open header line so replay can
	// pair the journal with the right snapshot generation.
	epoch uint64
}

var _ Store = (*MemoryStore)(nil)

// NewMemoryStore builds an empty memory-resident store. Call OpenJournal to
// attach durability and ReplayJournal to restore a prior state.
func NewMemoryStore(opts ...MemoryOption) *MemoryStore {
	m := &MemoryStore{graph: New()}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// ColdLoadBatch applies the snapshot's node/edge bulk to the empty store
// during backend construction (issue davalillo/gortex#25 A8). It holds
// applyMu so the cold-load writes run under the same mutual exclusion every
// other graph write uses; the journal is not attached yet, so nothing is
// journaled and the inert-guard read-modify dance is unnecessary. Only the
// construction path (serverstack.openMemoryBackend, single-goroutine) may
// call this — the store is not published to any reader until it returns.
func (m *MemoryStore) ColdLoadBatch(nodes []*Node, edges []*Edge) {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	m.graph.AddBatch(nodes, edges)
}

// journalNode is Node with the JSON-excluded Meta field (marked json:"-" on
// the stored struct because agent-facing responses must not pay its bytes)
// captured explicitly. The journal must round-trip the complete struct, so it
// re-serializes it here.
type journalNode struct {
	Node
	Meta map[string]any `json:"meta,omitempty"`
}

func journalNodeOf(n *Node) *journalNode {
	if n == nil {
		return nil
	}
	return &journalNode{Node: *n, Meta: n.Meta}
}

func (jn *journalNode) toNode() *Node {
	if jn == nil {
		return nil
	}
	n := jn.Node
	n.Meta = jn.Meta
	return &n
}

// journalEdge is Edge with Meta and Confidence captured explicitly (both are
// json:"-" on the stored struct).
type journalEdge struct {
	Edge
	Meta       map[string]any `json:"meta,omitempty"`
	Confidence float64        `json:"confidence,omitempty"`
}

func journalEdgeOf(e *Edge) *journalEdge {
	if e == nil {
		return nil
	}
	return &journalEdge{Edge: *e, Meta: e.Meta, Confidence: e.Confidence}
}

func (je *journalEdge) toEdge() *Edge {
	if je == nil {
		return nil
	}
	e := je.Edge
	e.Meta = je.Meta
	e.Confidence = je.Confidence
	return &e
}

type journalReindex struct {
	Edge            *journalEdge `json:"edge,omitempty"`
	OldFrom         string       `json:"old_from,omitempty"`
	OldTo           string       `json:"old_to,omitempty"`
	OldKind         EdgeKind     `json:"old_kind,omitempty"`
	RefreshIdentity bool         `json:"refresh_identity,omitempty"`
	OldFilePath     string       `json:"old_file_path,omitempty"`
	OldLine         int          `json:"old_line,omitempty"`
}

type journalProvenance struct {
	Edge      *journalEdge `json:"edge,omitempty"`
	NewOrigin string       `json:"new_origin,omitempty"`
}

// journalOp is one mutation record. Ops mirror the Store write surface
// one-to-one so replay reproduces state exactly.
type journalOp struct {
	Op         string              `json:"op"`
	TS         int64               `json:"ts,omitempty"`
	Epoch      uint64              `json:"epoch,omitempty"`
	Node       *journalNode        `json:"node,omitempty"`
	Nodes      []journalNode       `json:"nodes,omitempty"`
	Edge       *journalEdge        `json:"edge,omitempty"`
	Edges      []journalEdge       `json:"edges,omitempty"`
	Reindexes  []journalReindex    `json:"reindexes,omitempty"`
	Provenance []journalProvenance `json:"provenance,omitempty"`
	NewOrigin  string              `json:"new_origin,omitempty"`
	OldTo      string              `json:"old_to,omitempty"`
	From       string              `json:"from,omitempty"`
	To         string              `json:"to,omitempty"`
	Kind       EdgeKind            `json:"kind,omitempty"`
	Path       string              `json:"path,omitempty"`
	RepoPrefix string              `json:"repo_prefix,omitempty"`
	// Batch eviction payloads (PR #901 review R1): the journal records the
	// set-oriented capability calls the memory backend exposes, so replay
	// reproduces every file, edge-kind, pathless, contract, config and scoped
	// eviction the live store applied.
	Paths   []string   `json:"paths,omitempty"`
	IDs     []string   `json:"ids,omitempty"`
	NodeIDs []string   `json:"node_ids,omitempty"`
	Kinds   []EdgeKind `json:"kinds,omitempty"`
	Sources []string   `json:"sources,omitempty"`
	// Derived-contract replacement payload (PR #901 review R1): the composite
	// frontier travels as one record so replay applies it exactly once.
	RemoveEdges []journalEdge `json:"remove_edges,omitempty"`
	BridgeIDs   []string      `json:"bridge_ids,omitempty"`
	TopicIDs    []string      `json:"topic_ids,omitempty"`
}

// countWriter tracks journal bytes without an extra stat per record.
type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// OpenJournal attaches durability: mutations are appended to path (JSONL,
// one record per line, flushed per mutation — sequential writes only).
// Call it after ReplayJournal. Until the journal is open (or after it is
// closed or has degraded) the store behaves as plain in-memory.
func (m *MemoryStore) OpenJournal(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Mid-file corruption is not a torn tail: valid records sit BEHIND the
	// corrupt line, so truncating to the replay boundary would destroy them
	// and appending would bury the damage. Refuse and leave the file
	// untouched — the caller rotates the journal or investigates (PR #901
	// review S1).
	if m.replayCorruptMidFile {
		return fmt.Errorf("memory journal: %s: mid-file corruption at line %d: refusing to append behind an unreplayable record", path, m.replayCorruptLine)
	}
	// A torn tail (crash between flushes) is repaired instead: cut the
	// partial record off at the replay boundary so appends land where the
	// next replay can reach them (PR #901 review S1). A second crash after
	// an unrepaired append would otherwise stop replay at the original
	// damaged record forever, hiding every acknowledged write behind it.
	if m.replayTornTail {
		fi, serr := os.Stat(path)
		if serr != nil {
			return fmt.Errorf("memory journal: stat torn tail: %w", serr)
		}
		boundary := m.replayValidOffset
		if boundary > fi.Size() {
			boundary = fi.Size()
		}
		m.replayValidOffset = boundary
		if boundary < fi.Size() {
			if terr := os.Truncate(path, boundary); terr != nil {
				return fmt.Errorf("memory journal: truncate torn tail: %w", terr)
			}
			m.journalTruncated = fi.Size() - boundary
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("memory journal: create directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("memory journal: open: %w", err)
	}
	// A replayed last record whose JSON landed but whose '\n' did not is
	// durable (PR #901 review S1): never truncate it — terminate it instead,
	// before anything else is written, so the next append starts a new line
	// instead of merging onto the record's own (a merged line decodes as
	// garbage on the next replay and the torn-tail repair would cut the
	// durable record with it).
	if m.replayNeedsTerminator {
		if _, werr := f.WriteString("\n"); werr != nil {
			return fmt.Errorf("memory journal: terminate unterminated last record: %w", werr)
		}
	}
	m.journalPath = path
	m.journalFile = f
	m.journalCW = &countWriter{w: f}
	m.journalW = bufio.NewWriterSize(m.journalCW, 256*1024)
	m.journalEnc = json.NewEncoder(m.journalW)
	m.journalErr = nil
	// A fresh (or reset) journal file starts with its generation header so
	// replay can pair it with the right snapshot (issue davalillo/gortex#23).
	// An append-open onto existing content keeps the header already there.
	if fi, serr := f.Stat(); serr == nil && fi.Size() == 0 {
		m.writeJournalHeaderLocked()
	}
	// The repair state is consumed (PR #901 review S1): clear it so a
	// second OpenJournal on this store can neither re-truncate a suffix
	// that new appends now extend nor re-insert a terminator at a stale
	// boundary. journalTruncated stays readable for the accessor.
	m.replayTornTail = false
	m.replayValidOffset = 0
	m.replayNeedsTerminator = false
	return nil
}

// CloseJournal flushes and closes the journal. The store keeps working
// in-memory afterwards.
func (m *MemoryStore) CloseJournal() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.journalFile == nil {
		return nil
	}
	err := m.journalW.Flush()
	if cerr := m.journalFile.Close(); err == nil {
		err = cerr
	}
	m.journalEnc = nil
	m.journalW = nil
	m.journalFile = nil
	return err
}

// ResetJournal truncates the journal. Called after a successful snapshot
// dump: the snapshot subsumes every mutation journaled so far.
func (m *MemoryStore) ResetJournal() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.journalEnc == nil {
		return nil
	}
	if err := m.journalW.Flush(); err != nil {
		return fmt.Errorf("memory journal: flush before reset: %w", err)
	}
	// Reopen with O_TRUNC instead of truncating the live handle. An
	// O_APPEND handle on Windows opens the file with FILE_APPEND_DATA
	// (without FILE_WRITE_DATA), so SetEndOfFile on it fails with access
	// denied — the truncate worked only on POSIX. Closing releases the
	// handle (Windows also refuses to resize or unlink a pinned file) and
	// O_TRUNC performs the resize at open time, portably.
	path := m.journalPath
	if err := m.journalFile.Close(); err != nil {
		return fmt.Errorf("memory journal: close before reset: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		// The journal degrades closed (derived-cache semantics: the store
		// keeps serving in-memory; the next snapshot re-anchors it).
		m.journalFile = nil
		m.journalW = nil
		m.journalEnc = nil
		m.journalErr = fmt.Errorf("memory journal: reopen after reset: %w", err)
		return m.journalErr
	}
	m.journalFile = f
	m.journalCW = &countWriter{w: f}
	m.journalW = bufio.NewWriterSize(m.journalCW, 256*1024)
	m.journalEnc = json.NewEncoder(m.journalW)
	m.journalErr = nil
	// The reset starts a new journal generation (issue davalillo/gortex#23):
	// the snapshot just published subsumed everything before it.
	m.epoch++
	m.writeJournalHeaderLocked()
	// The header is bookkeeping, not mutation payload: zero the counter
	// after it lands so JournalBytes keeps meaning "mutation bytes since
	// the last reset" (the rotation-trigger input; the old truncate path
	// excluded the header the same way).
	m.journalCW.n = 0
	return nil
}

// JournalErr reports the first append failure, if any. Policy: once the
// journal degrades, the store keeps serving in-memory and does not retry —
// durability is best-effort by the derived-cache contract.
func (m *MemoryStore) JournalErr() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.journalErr
}

// JournalBytes reports bytes appended to the journal since the last reset.
func (m *MemoryStore) JournalBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.journalCW == nil {
		return 0
	}
	return m.journalCW.n
}

// JournalTruncatedBytes reports what the last OpenJournal removed from a
// torn suffix: the bytes between the last fully decoded replay boundary and
// the end of the journal file, cut so new appends cannot land behind an
// unreplayable record (PR #901 review S1). Zero means no torn suffix was
// repaired — or no journal was attached since the last replay.
func (m *MemoryStore) JournalTruncatedBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.journalTruncated
}

// journaled runs one mutation with journal-append and delegate-apply inside
// the same critical section: the journal order is, by construction, the
// apply order (issue davalillo/gortex#20).
func (m *MemoryStore) journaled(op *journalOp, apply func()) {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	m.record(op)
	apply()
}

// journaledEffective is journaled with the issue davalillo/gortex#22 guard:
// the inert check runs under applyMu BEFORE record, so journal order still
// equals apply order — the ops that reach record are exactly the ones whose
// apply changes state. Inert mutations are applied exactly as before, only
// unjournaled (see store_memory_journal_guard.go for the consistency and
// concurrency reasoning).
func (m *MemoryStore) journaledEffective(op *journalOp, apply func(), inert func() bool) {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	if !inert() {
		m.record(op)
	}
	apply()
}

// record journals one mutation before it is applied. Journal-first: the
// record describes the intent; the delegate applies it after. Callers hold
// applyMu, so journal order equals apply order.
func (m *MemoryStore) record(op *journalOp) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.journalEnc == nil || m.journalErr != nil {
		return
	}
	op.TS = time.Now().UnixMicro()
	if err := m.journalEnc.Encode(op); err != nil {
		m.journalErr = fmt.Errorf("memory journal append: %w", err)
		return
	}
	if err := m.journalW.Flush(); err != nil {
		m.journalErr = fmt.Errorf("memory journal flush: %w", err)
	}
}

// --- Journalled write overrides --------------------------------------------
//
// Every Store write method journals first, then delegates to the backing
// *Graph. Reads are forwarded in store_memory_reads.go.

func (m *MemoryStore) AddNode(n *Node) {
	m.journaledEffective(&journalOp{Op: "add_node", Node: journalNodeOf(n)},
		func() { m.graph.AddNode(n) },
		func() bool { return nodeInert(m.existingNode(n.ID), n) })
}

// journalAddBatchChunk bounds one journal line: a whole-repo first index can
// AddBatch hundreds of thousands of entries, and a single multi-megabyte
// JSONL line would be fragile to replay and to cap.
const journalAddBatchChunk = 1000

func (m *MemoryStore) AddBatch(nodes []*Node, edges []*Edge) {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()

	// Journal only the batch's effective members (issue davalillo/gortex#22):
	// inert re-adds are applied exactly as before but not journaled. The
	// old bare "add_batch" marker line carried no data and was silently
	// ignored by replay — dropped. Inertness is judged against identities
	// already seen IN THIS BATCH too (PR #901 review S3): the journal has to
	// reproduce the applied sequence, not the pre-batch state, so an entry
	// that repeats an identity an earlier batch entry wrote must be journaled
	// even when it is inert against the pre-batch graph. The first entry for
	// an identity can still be judged against the pre-batch graph: no earlier
	// batch entry could have changed the stored state it is inert against.
	seenNodes := make(map[string]struct{}, len(nodes))
	for start := 0; start < len(nodes); start += journalAddBatchChunk {
		end := min(start+journalAddBatchChunk, len(nodes))
		chunk := make([]journalNode, 0, end-start)
		for _, n := range nodes[start:end] {
			if n == nil {
				continue
			}
			_, seen := seenNodes[n.ID]
			seenNodes[n.ID] = struct{}{}
			if !seen && nodeInert(m.existingNode(n.ID), n) {
				continue
			}
			chunk = append(chunk, *journalNodeOf(n))
		}
		if len(chunk) > 0 {
			m.record(&journalOp{Op: "add_batch_nodes", Nodes: chunk})
		}
	}
	seenEdges := make(map[edgeHash]struct{}, len(edges))
	for start := 0; start < len(edges); start += journalAddBatchChunk {
		end := min(start+journalAddBatchChunk, len(edges))
		chunk := make([]journalEdge, 0, end-start)
		for _, e := range edges[start:end] {
			if e == nil {
				continue
			}
			h := hashEdgeKey(keyOf(e))
			_, seen := seenEdges[h]
			seenEdges[h] = struct{}{}
			if !seen && edgeInert(m.existingEdge(e), e) {
				continue
			}
			chunk = append(chunk, *journalEdgeOf(e))
		}
		if len(chunk) > 0 {
			m.record(&journalOp{Op: "add_batch_edges", Edges: chunk})
		}
	}
	m.graph.AddBatch(nodes, edges)
}

func (m *MemoryStore) AddEdge(e *Edge) {
	m.journaledEffective(&journalOp{Op: "add_edge", Edge: journalEdgeOf(e)},
		func() { m.graph.AddEdge(e) },
		func() bool { return edgeInert(m.existingEdge(e), e) })
}

func (m *MemoryStore) SetEdgeProvenance(e *Edge, newOrigin string) bool {
	var changed bool
	m.journaledEffective(
		&journalOp{Op: "set_edge_provenance", Edge: journalEdgeOf(e), NewOrigin: newOrigin},
		func() { changed = m.graph.SetEdgeProvenance(e, newOrigin) },
		func() bool {
			// SetEdgeProvenance only rewrites the existing edge's Origin;
			// a missing edge or an unchanged origin cannot change state.
			old := m.existingEdge(e)
			return old == nil || old.Origin == newOrigin
		})
	return changed
}

func (m *MemoryStore) ReindexEdge(e *Edge, oldTo string) {
	m.journaled(&journalOp{Op: "reindex_edge", Edge: journalEdgeOf(e), OldTo: oldTo},
		func() { m.graph.ReindexEdge(e, oldTo) })
}

func (m *MemoryStore) ReindexEdges(batch []EdgeReindex) {
	jr := make([]journalReindex, len(batch))
	for i, r := range batch {
		jr[i] = journalReindex{
			Edge:            journalEdgeOf(r.Edge),
			OldFrom:         r.OldFrom,
			OldTo:           r.OldTo,
			OldKind:         r.OldKind,
			RefreshIdentity: r.RefreshIdentity,
			OldFilePath:     r.OldFilePath,
			OldLine:         r.OldLine,
		}
	}
	m.journaled(&journalOp{Op: "reindex_edges", Reindexes: jr}, func() { m.graph.ReindexEdges(batch) })
}

func (m *MemoryStore) SetEdgeProvenanceBatch(batch []EdgeProvenanceUpdate) (changed int) {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	// Journal only the effective updates (issue davalillo/gortex#22); the
	// full batch still applies unchanged. Inertness is judged against
	// identities already seen IN THIS BATCH too (PR #901 review S3): the
	// journal has to reproduce the applied sequence, not the pre-batch
	// state, so an update that repeats an identity an earlier entry in this
	// batch updated must be journaled even when its NewOrigin matches the
	// pre-batch Origin. The first entry for an identity can still be judged
	// against the pre-batch graph: no earlier batch entry could have changed
	// the stored Origin it is inert against.
	seenEdges := make(map[edgeHash]struct{}, len(batch))
	jp := make([]journalProvenance, 0, len(batch))
	for _, u := range batch {
		if u.Edge == nil {
			continue
		}
		h := hashEdgeKey(keyOf(u.Edge))
		_, seen := seenEdges[h]
		seenEdges[h] = struct{}{}
		old := m.existingEdge(u.Edge)
		if !seen && (old == nil || old.Origin == u.NewOrigin) {
			continue
		}
		jp = append(jp, journalProvenance{Edge: journalEdgeOf(u.Edge), NewOrigin: u.NewOrigin})
	}
	if len(jp) > 0 {
		m.record(&journalOp{Op: "set_edge_provenance_batch", Provenance: jp})
	}
	changed = m.graph.SetEdgeProvenanceBatch(batch)
	return changed
}

func (m *MemoryStore) RemoveEdge(from, to string, kind EdgeKind) bool {
	var removed bool
	m.journaledEffective(
		&journalOp{Op: "remove_edge", From: from, To: to, Kind: kind},
		func() { removed = m.graph.RemoveEdge(from, to, kind) },
		func() bool {
			// Mirror Graph.RemoveEdge's own match (To == to && Kind == kind,
			// first encounter in the out-bucket): nothing matching means the
			// removal cannot change state.
			for _, e := range m.GetOutEdges(from) {
				if e != nil && e.To == to && e.Kind == kind {
					return false
				}
			}
			return true
		})
	return removed
}

func (m *MemoryStore) EvictFile(filePath string) (nodesRemoved, edgesRemoved int) {
	m.journaled(&journalOp{Op: "evict_file", Path: filePath},
		func() { nodesRemoved, edgesRemoved = m.graph.EvictFile(filePath) })
	return nodesRemoved, edgesRemoved
}

func (m *MemoryStore) EvictRepo(repoPrefix string) (nodesRemoved, edgesRemoved int) {
	m.journaled(&journalOp{Op: "evict_repo", RepoPrefix: repoPrefix},
		func() {
			nodesRemoved, edgesRemoved = m.graph.EvictRepo(repoPrefix)
			// The sidecar rides the repo, like the sqlite backend's rows
			// (davalillo/gortex#26). Not journaled: the snapshot dump copies
			// whatever is live at close time, so clearing here keeps the
			// next snapshot free of the evicted repo's rows.
			m.mtimeMu.Lock()
			delete(m.mtimes, repoPrefix)
			m.mtimeMu.Unlock()
		})
	return nodesRemoved, edgesRemoved
}

// --- Replay -----------------------------------------------------------------

// journalChunkLimit bounds one replay chunk: an unterminated read that
// exceeds it is treated as mid-file corruption (appends refused), never as
// a torn tail a repair could truncate over valid records — and replay must
// not buffer a pathological line without bound. Matches the 64 MiB line
// cap the replaced scanner carried.
const journalChunkLimit = 64 * 1024 * 1024

// readJournalChunk reads one journal chunk: the bytes up to and including
// the next '\n', or to EOF when the file ends without one, so the chunk
// the caller decodes carries its own terminator (the scanner it replaced
// stripped it, which made a final unterminated record indistinguishable
// from a terminated one and let appends merge onto its line). The read is
// bounded: a chunk still growing past journalChunkLimit without a
// terminator comes back with overLimit set instead of buffering without
// bound.
func readJournalChunk(r *bufio.Reader) (chunk []byte, overLimit bool, err error) {
	buf := make([]byte, 0, 4096)
	for {
		frag, ferr := r.ReadSlice('\n')
		buf = append(buf, frag...)
		if ferr == bufio.ErrBufferFull {
			if len(buf) > journalChunkLimit {
				return buf, true, nil
			}
			continue
		}
		return buf, false, ferr
	}
}

// ReplayJournal applies a journal file into the current in-memory state. A
// torn tail (crash between the flush and the next record) ends replay at
// the last complete line — derived-cache semantics, the next snapshot
// makes it moot. Returns the number of operations applied.
func (m *MemoryStore) ReplayJournal(path string) (int, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("memory journal: open for replay: %w", err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1024*1024)
	// Replay mutates the graph without the journal attached; hold applyMu so
	// the loop cannot interleave with any writer. Nothing inside calls back
	// into the journaled wrappers, so the lock is non-reentrant-safe.
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	m.replayUnknownOps = 0
	m.replayCorruptMidFile = false
	m.replayCorruptLine = 0
	m.replaySkippedStale = false
	m.replayEpochStale = false
	m.replayValidOffset = 0
	m.replayTornTail = false
	m.replayNeedsTerminator = false
	m.journalTruncated = 0
	ops := 0
	lineNo := 0
	firstRecord := true
	// offset tracks the byte boundary of the records consumed so far, so the
	// corruption path below can hand OpenJournal the point a torn tail must
	// be cut back to (PR #901 review S1). Every chunk carries its own
	// terminator, so the advance is the chunk's exact length — no +1
	// arithmetic — and a last record whose '\n' never landed is counted as
	// durable at the end of the file instead of being handed a phantom
	// terminator byte (the pre-fix bug: OpenJournal then appended the next
	// record onto its line, the merged line decoded as garbage on the next
	// replay, and the torn-tail repair cut the durable record with it).
	var offset int64
	for {
		chunk, overLimit, rerr := readJournalChunk(r)
		if overLimit {
			// One unterminated read past the cap: no journal record is this
			// big, so this is corruption mid-file, not the tail a crash
			// cuts — refuse appends rather than truncating valid records
			// behind it (PR #901 review S1).
			lineNo++
			m.replayCorruptLine = lineNo
			m.replayCorruptMidFile = true
			m.replayValidOffset = offset
			return ops, nil
		}
		if len(chunk) == 0 {
			// Clean end of file at a record boundary: every chunk so far
			// carried its terminator.
			if errors.Is(rerr, io.EOF) {
				break
			}
			return ops, fmt.Errorf("memory journal: replay read: %w", rerr)
		}
		lineNo++
		terminated := chunk[len(chunk)-1] == '\n'
		content := chunk
		if terminated {
			content = chunk[:len(chunk)-1]
		} else if rerr != nil && !errors.Is(rerr, io.EOF) {
			// A partial chunk followed by a real read error: surface the
			// error like the replaced scanner did instead of replaying a
			// fragment.
			return ops, fmt.Errorf("memory journal: replay read: %w", rerr)
		}
		if len(content) == 0 {
			// A chunk that is only "\n" still counts: it is a consumed
			// record boundary.
			offset += int64(len(chunk))
			continue
		}
		var op journalOp
		if err := json.Unmarshal(content, &op); err != nil {
			// Keep what applied so far — derived-cache semantics. But name
			// the failure shape (issue davalillo/gortex#25 A2). An
			// unterminated chunk is by construction the file's last bytes:
			// the ordinary torn tail a crash between flushes produces. A
			// terminated chunk needs the same look-ahead as before: a
			// non-empty line after it is mid-file corruption (a journal
			// this process cannot have written), not a torn tail.
			m.replayCorruptLine = lineNo
			if !terminated {
				// offset still points at the torn chunk's first byte:
				// OpenJournal repairs the tail there, or refuses to append
				// behind mid-file corruption (PR #901 review S1).
				m.replayValidOffset = offset
				m.replayTornTail = true
				return ops, nil
			}
			for {
				lchunk, lover, lerr := readJournalChunk(r)
				lcontent := lchunk
				if len(lcontent) > 0 && lcontent[len(lcontent)-1] == '\n' {
					lcontent = lcontent[:len(lcontent)-1]
				}
				if lover || len(lcontent) > 0 {
					m.replayCorruptMidFile = true
					break
				}
				if len(lchunk) == 0 || lerr != nil {
					// End of file (or a read error the replaced scanner
					// also swallowed at this point): nothing non-empty
					// follows the corrupt line — torn tail.
					break
				}
			}
			// offset still points at the corrupt line's first byte: OpenJournal
			// repairs a torn tail there, or refuses to append behind mid-file
			// corruption (PR #901 review S1).
			m.replayValidOffset = offset
			m.replayTornTail = !m.replayCorruptMidFile
			return ops, nil
		}
		if terminated {
			offset += int64(len(chunk))
		} else {
			// The record landed, its terminator did not: durable but
			// unterminated. The boundary is the end of the file — never a
			// truncation point — and the next append must start a new line
			// (OpenJournal inserts the missing '\n').
			offset += int64(len(chunk))
			m.replayNeedsTerminator = true
		}
		if firstRecord {
			firstRecord = false
			if op.Op == "journal_open" {
				switch {
				case op.Epoch < m.epoch:
					// The journal predates the snapshot generation: the
					// crash landed between the snapshot rename and the
					// journal reset, and mutations are blocked for the
					// whole dump — so every journaled op is already
					// contained in the snapshot. Replaying it would only
					// redo work (issue davalillo/gortex#23).
					m.replaySkippedStale = true
					return 0, nil
				case op.Epoch > m.epoch:
					// The epoch sidecar lagged the journal (its write
					// failed or crashed). Replay is the safe direction:
					// pre-dump ops re-apply idempotently, post-dump ops
					// are still needed.
					m.replayEpochStale = true
				}
				continue
			}
			// No header on the first record: a legacy journal — replay it
			// unchanged.
		}
		if m.applyOp(&op) {
			ops++
		}
	}
	return ops, nil
}

// ReplayAnomalies reports what the last ReplayJournal saw beyond ordinary
// operations: unknown op ids (skipped by applyOp), whether a corrupt line
// sat mid-file rather than at the torn tail a crash produces, whether the
// journal was skipped as stale (older generation than the snapshot), and
// whether the epoch sidecar lagged the journal. Zero values mean a clean
// replay. Read only after ReplayJournal returned.
func (m *MemoryStore) ReplayAnomalies() (unknownOps int, corruptMidFile bool, corruptLine int, skippedStaleJournal bool, epochSidecarLagged bool) {
	return m.replayUnknownOps, m.replayCorruptMidFile, m.replayCorruptLine, m.replaySkippedStale, m.replayEpochStale
}

// JournalEpoch reports the snapshot generation the store's state belongs to.
// Read-side pairing value for the journal header (issue davalillo/gortex#23).
func (m *MemoryStore) JournalEpoch() uint64 {
	return m.epoch
}

func (m *MemoryStore) applyOp(op *journalOp) bool {
	switch op.Op {
	case "add_node":
		if n := op.Node.toNode(); n != nil {
			m.graph.AddNode(n)
		}
	case "add_batch_nodes":
		nodes := make([]*Node, 0, len(op.Nodes))
		for i := range op.Nodes {
			if n := op.Nodes[i].toNode(); n != nil {
				nodes = append(nodes, n)
			}
		}
		m.graph.AddBatch(nodes, nil)
	case "add_batch_edges":
		edges := make([]*Edge, 0, len(op.Edges))
		for i := range op.Edges {
			if e := op.Edges[i].toEdge(); e != nil {
				edges = append(edges, e)
			}
		}
		m.graph.AddBatch(nil, edges)
	case "add_edge":
		if e := op.Edge.toEdge(); e != nil {
			m.graph.AddEdge(e)
		}
	case "set_edge_provenance":
		if e := op.Edge.toEdge(); e != nil {
			m.graph.SetEdgeProvenance(e, op.NewOrigin)
		}
	case "reindex_edge":
		if e := op.Edge.toEdge(); e != nil {
			m.graph.ReindexEdge(e, op.OldTo)
		}
	case "reindex_edges":
		batch := make([]EdgeReindex, len(op.Reindexes))
		for i, r := range op.Reindexes {
			batch[i] = EdgeReindex{
				Edge:            r.Edge.toEdge(),
				OldFrom:         r.OldFrom,
				OldTo:           r.OldTo,
				OldKind:         r.OldKind,
				RefreshIdentity: r.RefreshIdentity,
				OldFilePath:     r.OldFilePath,
				OldLine:         r.OldLine,
			}
		}
		m.graph.ReindexEdges(batch)
	case "set_edge_provenance_batch":
		batch := make([]EdgeProvenanceUpdate, len(op.Provenance))
		for i, u := range op.Provenance {
			batch[i] = EdgeProvenanceUpdate{Edge: u.Edge.toEdge(), NewOrigin: u.NewOrigin}
		}
		m.graph.SetEdgeProvenanceBatch(batch)
	case "remove_edge":
		m.graph.RemoveEdge(op.From, op.To, op.Kind)
	case "evict_file":
		m.graph.EvictFile(op.Path)
	case "evict_repo":
		m.graph.EvictRepo(op.RepoPrefix)
	case "evict_files", "evict_files_with_node_ids", "evict_edges_by_kinds",
		"evict_pathless_nodes", "evict_contract_nodes", "evict_config_nodes",
		"evict_edges_from_sources", "remove_edges_exact", "replace_derived_contracts":
		// Set-oriented capability writes (PR #901 review R1) replay through
		// the same *Graph primitives the live call used.
		m.applyEvictionOp(op)
	case "journal_open":
		// A mid-file generation header (append-open onto existing content
		// after a crash): no state change. Known, so it counts as applied
		// and not as an unknown op.
		return true
	default:
		// An op id this build does not know: a journal written by a newer
		// gortex, or corruption. Apply nothing — replay must never invent a
		// mutation — but count it so the caller can surface the gap instead
		// of silently diverging from the journal (issue davalillo/gortex#25
		// A1).
		m.replayUnknownOps++
		return false
	}
	return true
}
