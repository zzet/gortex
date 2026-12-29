package mcp

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

// The registry refuses a publish over either cap and never evicts a live
// entry to make room: an evicted entry would silently serve stale code. The
// byte cap is the feature's whole memory allowance; file sizes vary too much
// for the file cap alone to bound memory. Only the change log's key memory
// sits outside the byte cap: its projectionChangeLog slots each name up to
// projectionMaxFiles keys (256 x 512 for cohorts and bulk drops), and a slot
// keeps its key strings alive until it is reused, dropped files included.
const (
	projectionMaxFiles = 512
	projectionMaxBytes = 64 << 20

	// Retained heap of one projected node and edge, measured with
	// BenchmarkProjectionRetainedHeap, for the byte cap.
	projectionNodeBytes = 1440
	projectionEdgeBytes = 540

	// projectionChangeLog is how many recent snapshot swaps the registry
	// remembers by file. A read holds a snapshot for one request budget;
	// older than this, a per-file question about it is answered "changed".
	projectionChangeLog = 256
)

// pendingFileProjections holds the projection of every file a tool wrote
// whose bytes the store has not caught up with yet. Like the mutation path
// locks it is process-wide and keyed by pathkey.MutationKey.
var pendingFileProjections = newPendingProjections()

// pendingProjections is a copy-on-write map from a file's mutation key to the
// projection of its latest tool-written bytes. Readers load the snapshot
// without locking and take mu only for fields it guards, such as an entry's
// sourceEvents or the change log; ownerAbsentSince reads the log only once
// the snapshot has moved past its base. Publishers hold mu only to copy the
// map and swap it, never while building an entry.
type pendingProjections struct {
	enabled bool

	mu      sync.Mutex
	snap    atomic.Pointer[projectionSnapshot]
	refused map[projectionRefusal]int64 // guarded by mu

	published      atomic.Int64
	retired        atomic.Int64
	externalWrites atomic.Int64
	divergence     atomic.Int64

	// changes names the files each recent swap published or dropped, at
	// the swap's seq modulo the log size. Guarded by mu.
	changes [projectionChangeLog]projectionChange
}

type projectionSnapshot struct {
	entries map[string]*projectionEntry
	bytes   int64
	// seq counts this registry's swaps up to and including the one that
	// installed this snapshot; the initial snapshot is 0.
	seq uint64
}

// projectionChange is one swap's entry in the registry's change log.
type projectionChange struct {
	seq  uint64
	keys []string
}

// projectionEntry is one file's projection. Payload fields are immutable;
// suspect is atomic and sourceEvents is guarded by the owning registry mutex.
type projectionEntry struct {
	key        string
	absPath    string
	graphPath  string
	repoPrefix string
	commitSeq  uint64
	// Existing physical source version survives a checked read-only COW copy.
	// A new physical execution supplies its own sequence; zero stays unavailable.
	sourceCommitSeq uint64
	// hash equals the store's FileMetaRow.ContentHash once the store holds
	// these bytes; rawHash covers the bytes on disk for the suspect re-check.
	// Invariant: a non-empty contentSHA256 always describes the same raw
	// bytes as rawHash. buildFileProjection sets both from one buffer and
	// committedCopy copies both; newProjectionEntry and tombstones leave
	// contentSHA256 empty. publishedVersion relies on this pairing to tie a
	// copy's byte check to the ledger record's SHA-256, so any constructor
	// that sets contentSHA256 must compute it from the bytes behind rawHash.
	hash          string
	rawHash       [32]byte
	contentSHA256 string
	disk          diskStamp
	language      string
	layer         *graph.OverlayLayer
	names         *projectionNameSearch
	parseErrors   int
	fileView      *fileViewEvidence
	parseChecked  bool
	buildTime     time.Duration
	size          int64
	tombstone     bool
	readDelete    *canonicalReadDelete
	// suspect is set by a watcher event for the path; the next read of the
	// file checks its bytes before serving the entry.
	suspect atomic.Bool
	// externalWriteSeen records that this entry's external write is counted,
	// or that a tool wrote the file without publishing a projection.
	// Guarded by the owning registry mutex; it uses existing padding.
	externalWriteSeen       bool
	sourceEvents            uint64 // source-event revision, guarded by pendingProjections.mu
	acknowledgementRevision uint64 // deferred retirement source-event revision, guarded by mu
	// Permission for one fresh source attempt, never freshness of this old owner.
	checkedRetired atomic.Bool
	// readVersionChecked is set only by a successful checked-read publication.
	// It is not physical provenance and never makes an old owner live. Copies
	// start without this witness and must earn it through their own byte checks.
	// Access is guarded by the owning registry mutex.
	readVersionChecked bool
	// Only verified retirement is deferred while the original handler builds
	// its ACK. Both flags are guarded by the owning registry mutex after publish.
	acknowledgementPending    bool
	acknowledgementRetirement bool
	// catchUpPublished records that the catch-up a read admitted for this
	// read-built entry completed. It is only permission for a later read to
	// run the checked retirement, never proof by itself. Guarded by the
	// owning registry mutex; it uses existing tail padding.
	catchUpPublished bool
}

// projectionRefusal is why a publish left the live entries as they were.
type projectionRefusal string

const (
	projectionDisabled   projectionRefusal = "disabled"
	projectionPathCase   projectionRefusal = "path_case"
	projectionSuperseded projectionRefusal = "superseded"
	projectionOverFiles  projectionRefusal = "max_files"
	projectionOverBytes  projectionRefusal = "max_bytes"
)

func (r projectionRefusal) Error() string { return "projection not published: " + string(r) }

// errProjectionExternalWrite reports that the file no longer holds the bytes
// its entry was built from. The entry is dropped; the store answers instead.
var errProjectionExternalWrite = errors.New("projection: file changed on disk since it was projected")

func newPendingProjections() *pendingProjections {
	p := &pendingProjections{
		enabled: os.Getenv("GORTEX_PROJECTION") != "0",
		refused: make(map[projectionRefusal]int64),
	}
	p.snap.Store(&projectionSnapshot{entries: map[string]*projectionEntry{}})
	return p
}

// diskStamp is what a lookup compares to notice a write the projection did
// not see: size, modification time and file identity. A nil info stamps a
// file that does not exist.
type diskStamp struct {
	info os.FileInfo
}

// statDiskStamp stamps path without following a leaf symlink, matching
// pathkey.MutationKey.
func statDiskStamp(path string) (diskStamp, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return diskStamp{}, nil
	}
	if err != nil {
		return diskStamp{}, err
	}
	return freezeDiskStampIdentity(path, info)
}

func freezeDiskStampIdentity(path string, info os.FileInfo) (diskStamp, error) {
	// Go's Windows Lstat may defer loading file IDs until SameFile. Freeze
	// them while this stamp is taken, before a replacement can reuse the
	// saved path. SameFile retains Lstat's no-follow semantics and performs
	// no content open on Unix, including for FIFOs. Refuse an unknown ID.
	if !os.SameFile(info, info) {
		return diskStamp{}, &os.PathError{Op: "stat", Path: path, Err: errors.New("projection: file identity unavailable")}
	}
	return diskStamp{info: info}, nil
}

func (s diskStamp) matches(other diskStamp) bool {
	if s.info == nil || other.info == nil {
		return s.info == nil && other.info == nil
	}
	return s.info.Size() == other.info.Size() &&
		s.info.ModTime().Equal(other.info.ModTime()) &&
		os.SameFile(s.info, other.info)
}

// projectFile builds the entry for raw, the bytes a tool wrote to absPath as
// commit commitSeq, and disk, the stamp of that write. It reads no store
// state.
func projectFile(ctx context.Context, idx *indexer.Indexer, absPath string, raw []byte, commitSeq uint64, disk diskStamp) (*projectionEntry, error) {
	projection, err := idx.ProjectSource(ctx, absPath, raw)
	if err != nil {
		return nil, err
	}
	return newProjectionEntry(absPath, idx.RepoPrefix(), projection, raw, commitSeq, disk), nil
}

func newProjectionEntry(absPath, repoPrefix string, projection *indexer.Projection, raw []byte, commitSeq uint64, disk diskStamp) *projectionEntry {
	return newProjectionEntryFromHash(absPath, repoPrefix, projection, blake3.Sum256(raw), commitSeq, disk)
}

func newProjectionEntryFromHash(absPath, repoPrefix string, projection *indexer.Projection, rawHash [32]byte, commitSeq uint64, disk diskStamp) *projectionEntry {
	layer := graph.NewOverlayLayer()
	layer.MarkFile(projection.GraphPath, false)
	layer.SetFileMeta(repoPrefix, projection.GraphPath, graph.FileMetaRow{
		FilePath:    projection.GraphPath,
		ContentHash: projection.ContentHash,
		Size:        projection.ContentSize,
	})
	for _, n := range projection.Nodes {
		layer.AddNode(projection.GraphPath, n)
	}
	for _, e := range projection.Edges {
		layer.AddEdge(e)
	}
	names := newProjectionNameSearch(projection.Nodes)
	return &projectionEntry{
		key:             pathkey.MutationKey(absPath),
		absPath:         absPath,
		graphPath:       projection.GraphPath,
		repoPrefix:      repoPrefix,
		commitSeq:       commitSeq,
		sourceCommitSeq: commitSeq,
		hash:            projection.ContentHash,
		rawHash:         rawHash,
		disk:            disk,
		language:        projection.Language,
		layer:           layer,
		names:           names,
		parseErrors:     projection.ParseErrors,
		parseChecked:    projection.ParseChecked,
		buildTime:       projection.BuildTime,
		size:            int64(len(projection.Nodes))*projectionNodeBytes + int64(len(projection.Edges))*projectionEdgeBytes + names.chargedBytes + 32,
	}
}

// committedCopy gives each physical execution its own immutable entry.
// The owned layer is immutable and may be shared; the suspect atomic and disk
// identity must never be copied or rewritten on an already-published entry.
func (e *projectionEntry) committedCopy(sequence uint64, disk diskStamp) *projectionEntry {
	sourceSequence := e.sourceCommitSeq
	if sequence != 0 {
		sourceSequence = sequence
	}
	copy := &projectionEntry{
		key: e.key, absPath: e.absPath, graphPath: e.graphPath, repoPrefix: e.repoPrefix,
		commitSeq: sequence, sourceCommitSeq: sourceSequence, hash: e.hash, rawHash: e.rawHash, contentSHA256: e.contentSHA256, disk: disk, language: e.language,
		layer: e.layer, names: e.names, fileView: e.fileView, parseErrors: e.parseErrors, parseChecked: e.parseChecked,
		buildTime: e.buildTime, size: e.size, tombstone: e.tombstone,
	}
	if e.suspect.Load() {
		copy.suspect.Store(true)
	}
	return copy
}

// newProjectionTombstone is the entry for a file a tool removed: its layer
// hides every symbol the store still holds for the path.
func newProjectionTombstone(absPath, graphPath, repoPrefix string, commitSeq uint64) *projectionEntry {
	layer := graph.NewOverlayLayer()
	layer.MarkFile(graphPath, true)
	return &projectionEntry{
		key:             pathkey.MutationKey(absPath),
		absPath:         absPath,
		graphPath:       graphPath,
		repoPrefix:      repoPrefix,
		commitSeq:       commitSeq,
		sourceCommitSeq: commitSeq,
		layer:           layer,
		size:            32, // source/event versions, deferred revision and shared tail flags
		tombstone:       true,
	}
}

// publish makes e the live projection of its file, replacing an older entry
// at once. It refuses, leaving every live entry in place, when publishing is
// off, when e is older than the live entry, when e names the live entry's
// file in a spelling that matches only after case folding, and when e would
// take the registry over a cap.
func (p *pendingProjections) publish(e *projectionEntry) error {
	if !p.enabled {
		return projectionDisabled
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if prev := p.snap.Load().entries[e.key]; prev != nil && prev.commitSeq > e.commitSeq {
		p.refused[projectionSuperseded]++
		return projectionSuperseded
	}
	return p.publishLocked(e)
}

// Read-through has no physical sequence to borrow. It may replace exactly the
// immutable entry it checked, including an old physical entry, after checking
// the current bytes again. A new/retired pointer cannot authorize that replace.
func (p *pendingProjections) publishExpected(e, expected *projectionEntry) error {
	if !p.enabled {
		return projectionDisabled
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.commitSeq != 0 || p.snap.Load().entries[e.key] != expected {
		p.refused[projectionSuperseded]++
		return projectionSuperseded
	}
	return p.publishLocked(e)
}

// Callers prove ordering by physical sequence or the exact checked pointer.
// Path-case and global file/byte caps apply equally to both publication paths.
func (p *pendingProjections) publishLocked(e *projectionEntry) error {
	next, err := p.projectionReplacementLocked(e)
	if err != nil {
		return err
	}
	// Physical publication cannot certify a native event that arrived after
	// its write. Preserve that invalidation on the replacement.
	if previous := p.snap.Load().entries[e.key]; previous != nil && previous.suspect.Load() {
		e.suspect.Store(true)
	}
	p.storeLocked(next, e.key)
	p.published.Add(1)
	return nil
}

// storeLocked swaps in next, which published or dropped keys, and logs them.
// Requires p.mu.
func (p *pendingProjections) storeLocked(next *projectionSnapshot, keys ...string) {
	next.seq = p.snap.Load().seq + 1
	p.changes[next.seq%projectionChangeLog] = projectionChange{seq: next.seq, keys: keys}
	p.snap.Store(next)
}

// ownerAbsentSince reports whether key had no live entry at any moment from
// base until now: neither base nor the current snapshot holds one, and no
// swap in between published or dropped one. Swaps for other files do not
// count; the registry is process-wide, so they are every other editor's
// writes in every repository. A log that no longer reaches back to base
// answers false.
func (p *pendingProjections) ownerAbsentSince(base *projectionSnapshot, key string) bool {
	if base == nil || base.entries[key] != nil {
		return false
	}
	// Every swap installs a new snapshot, so an unchanged pointer means no
	// swap since base. That common case stays off the mutex publishers hold.
	if p.snap.Load() == base {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	current := p.snap.Load()
	if current.entries[key] != nil || current.seq <= base.seq || current.seq-base.seq > projectionChangeLog {
		return false
	}
	for seq := base.seq + 1; seq <= current.seq; seq++ {
		change := p.changes[seq%projectionChangeLog]
		if change.seq != seq || slices.Contains(change.keys, key) {
			return false
		}
	}
	return true
}

// projectionReplacementLocked applies the common immutable-map/cap checks.
// Callers separately prove physical ordering or one checked read observation.
func (p *pendingProjections) projectionReplacementLocked(e *projectionEntry) (*projectionSnapshot, error) {
	cur := p.snap.Load()
	prev := cur.entries[e.key]
	bytes := cur.bytes + e.size
	if prev != nil {
		bytes -= prev.size
	}
	var refusal projectionRefusal
	switch {
	case e.checkedRetired.Load() || e.readVersionChecked:
		refusal = projectionSuperseded // historical checked owners cannot be republished
	case prev != nil && prev.graphPath != e.graphPath:
		refusal = projectionPathCase
	case prev == nil && len(cur.entries) >= projectionMaxFiles:
		refusal = projectionOverFiles
	case bytes > projectionMaxBytes:
		refusal = projectionOverBytes
	}
	if refusal != "" {
		p.refused[refusal]++
		return nil, refusal
	}
	next := &projectionSnapshot{entries: maps.Clone(cur.entries), bytes: bytes}
	next.entries[e.key] = e
	return next, nil
}

// A read observation is captured before its bounded byte/absence checks.
// This local revision is neither a graph generation nor a physical receipt.
type projectionReadExpectation struct {
	entry        *projectionEntry
	sourceEvents uint64
}

func (p *pendingProjections) captureReadExpectation(key string) projectionReadExpectation {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.snap.Load().entries[key]
	result := projectionReadExpectation{entry: entry}
	if entry != nil {
		result.sourceEvents = entry.sourceEvents
	}
	return result
}

func (p *pendingProjections) publishReadExpected(e *projectionEntry, observed projectionReadExpectation) error {
	if !p.enabled {
		return projectionDisabled
	}
	diagnosticEnabled := os.Getenv("GORTEX_SEARCH_REFUSAL_EVIDENCE") == "1"
	p.mu.Lock()
	defer p.mu.Unlock()
	sample := predicateSample("publish.expected_owner", observed.entry, nil)
	sample.selectedSeen = true
	var current *projectionEntry
	ownerChanged := func() bool {
		current = p.snap.Load().entries[e.key]
		sample.currentSeen = true
		sample.current = projectionIdentity(current)
		if current != nil {
			sample.currentSeq, sample.currentSourceSeq = current.commitSeq, current.sourceCommitSeq
		}
		return predicateReason(sample, "owner_changed", current != observed.entry)
	}
	if predicateReason(sample, "candidate_physical_seq", e.commitSeq != 0) || predicateReason(sample, "candidate_is_expected", e == observed.entry) || predicateReason(sample, "candidate_suspect", predicateBool(&sample.candidateSuspect, e.suspect.Load())) || ownerChanged() ||
		(observed.entry != nil && predicateEvents(sample, observed.sourceEvents, observed.entry.sourceEvents)) {
		p.refused[projectionSuperseded]++
		return predicateErrorEnabled(diagnosticEnabled, "publish.expected_owner", observed.entry, current, func(out *projectionPredicateSample) {
			out.decision = sample.decision
			out.selectedSeen = true
			out.currentSeen = sample.currentSeen
			out.candidateSuspect = sample.candidateSuspect
			out.eventSeen = sample.eventSeen
			out.expectedEvent, out.currentEvent = sample.expectedEvent, sample.currentEvent
		})
	}
	next, err := p.projectionReplacementLocked(e)
	if err != nil {
		return err
	}
	// The fresh bounded bytes observed all events captured before the read;
	// a later event or changed owner refused above. Keep old pointers suspect.
	e.readVersionChecked = true
	p.storeLocked(next, e.key)
	p.published.Add(1)
	return nil
}

// noteExternalWrite counts one write from outside the tools: a read found the
// file of e deleted, recreated or holding other bytes. An entry counts once,
// however many reads find it, and one that no longer owns its path does not
// count: a tool write or another read has already replaced or retired it.
// While a tool works on the path, the bytes can be its own write that it has
// not published yet, so nothing is counted. The lock is checked before the
// owner: once it is free, the tool's projection owns the path, or
// noteUnpublishedToolWrite has marked the entry that still does.
func (p *pendingProjections) noteExternalWrite(e *projectionEntry) {
	if mutationPathBusy(e.key) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.externalWriteSeen || p.snap.Load().entries[e.key] != e {
		return
	}
	e.externalWriteSeen = true
	p.externalWrites.Add(1)
}

// noteUnpublishedToolWrite keeps a tool's own write from being counted as an
// external one when its projection was refused: the entry that still owns the
// path is marked as if its write were counted. sequence is the commit sequence
// of the write; an entry that carries it is the published projection and stays
// unmarked. Call it while the path is still held.
func (p *pendingProjections) noteUnpublishedToolWrite(key string, sequence uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.snap.Load().entries[key]; e != nil && e.commitSeq != sequence {
		e.externalWriteSeen = true
	}
}

// outdated reports whether e still owns its path although the file on disk is
// no longer the one e was built from. A failed stat proves nothing.
func (e *projectionEntry) outdated() bool {
	stamp, err := statDiskStamp(e.absPath)
	return err == nil && !e.disk.matches(stamp) && pendingFileProjections.snap.Load().entries[e.key] == e
}

// markSuspect makes the next read of path check the file's bytes before serving
// its entry. The watcher calls it for every event, before debouncing.
func (p *pendingProjections) markSuspect(path string) {
	snap := p.snap.Load()
	if len(snap.entries) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.snap.Load().entries[pathkey.MutationKey(path)]; e != nil {
		e.sourceEvents++
		e.suspect.Store(true)
	}
}

// dropAll removes each entry that is still the live one for its file; an
// entry already replaced by a newer publish stays replaced.
func (p *pendingProjections) dropAll(entries []*projectionEntry) int {
	if len(entries) == 0 {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dropAllLocked(entries)
}

// dropAllLocked requires p.mu; callers already checked pointer ownership.
func (p *pendingProjections) dropAllLocked(entries []*projectionEntry) int {
	cur := p.snap.Load()
	next := &projectionSnapshot{bytes: cur.bytes}
	var keys []string
	for _, e := range entries {
		if cur.entries[e.key] != e {
			continue
		}
		if next.entries == nil {
			next.entries = maps.Clone(cur.entries)
		}
		delete(next.entries, e.key)
		next.bytes -= e.size
		keys = append(keys, e.key)
	}
	if len(keys) > 0 {
		p.storeLocked(next, keys...)
	}
	return len(keys)
}

// Invalidation and expected-pointer publication share one linearization
// boundary. An already-published newer owner is never marked or removed.
func (p *pendingProjections) invalidateCurrent(entry *projectionEntry) {
	if entry == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.snap.Load().entries[entry.key] != entry {
		return
	}
	entry.suspect.Store(true)
	p.dropAllLocked([]*projectionEntry{entry})
}

// projectionStore is what retirement reads: a file's content identity, then
// its nodes.
type projectionStore interface {
	graph.FileMetaPathReader
	GetFileNodes(filePath string) []*graph.Node
}

// retirePaths verifies only the physical files in one publication frontier.
// Filtering happens before store access: equal graph paths/prefixes/hashes in
// another checkout are not evidence about that checkout's backend.
func (p *pendingProjections) retirePaths(store projectionStore, absPaths []string) int {
	if len(absPaths) == 0 {
		return 0
	}
	selected := make(map[string]struct{}, len(absPaths))
	for _, path := range absPaths {
		selected[pathkey.MutationKey(path)] = struct{}{}
	}
	return p.retireSelected(store, selected)
}

// retire retains the explicit all-entry helper for tests/whole-owner callers.
// Runtime publication callbacks use retirePaths with their physical frontier.
func (p *pendingProjections) retire(store projectionStore) int {
	return p.retireSelected(store, nil)
}

// A receipt alone is never retirement evidence. Both entry points preserve
// durable hash -> node comparison -> durable hash and pointer-fenced COW drop.
func (p *pendingProjections) retireSelected(store projectionStore, selected map[string]struct{}) int {
	p.mu.Lock()
	snap := p.snap.Load()
	if len(snap.entries) == 0 {
		p.mu.Unlock()
		return 0
	}
	byRepo := make(map[string][]*projectionEntry)
	revisions := make(map[*projectionEntry]uint64, len(snap.entries))
	for key, e := range snap.entries {
		if selected != nil {
			if _, ok := selected[key]; !ok {
				continue
			}
		}
		byRepo[e.repoPrefix] = append(byRepo[e.repoPrefix], e)
		revisions[e] = e.sourceEvents
	}
	p.mu.Unlock() // metadata/node/layer reads stay outside the registry lock
	retired := p.dropCheckedRetired(p.caughtUp(store, byRepo, revisions), revisions, false)
	p.retired.Add(int64(retired))
	return retired
}

// caughtUp returns the entries whose bytes the store holds, checked durable
// hash -> node comparison -> durable hash outside the registry lock. A
// divergent payload is still caught up, but loses its revision so dropping it
// grants no retry hint.
func (p *pendingProjections) caughtUp(store projectionStore, byRepo map[string][]*projectionEntry, revisions map[*projectionEntry]uint64) []*projectionEntry {
	var caughtUp []*projectionEntry
	for prefix, entries := range byRepo {
		candidates := storeHolds(store, prefix, entries)
		diverged := make(map[*projectionEntry]bool, len(candidates))
		for _, e := range candidates {
			stored := store.GetFileNodes(e.graphPath)
			diverged[e] = len(indexer.DiffProjectedNodes(e.layer.FileNodes(e.graphPath), stored)) > 0
		}
		for _, e := range storeHolds(store, prefix, candidates) {
			if diverged[e] {
				p.divergence.Add(1)
				delete(revisions, e) // dropping a divergent payload grants no retry hint
			}
			caughtUp = append(caughtUp, e)
		}
	}
	// Checked selected adapters must finish all I/O before dropAll takes mu.
	if checked, ok := store.(interface{ validateProjectionRetirement() error }); ok {
		if checked.validateProjectionRetirement() != nil {
			return nil
		}
	}
	return caughtUp
}

// retireCaughtUp runs the same checked retirement for the one entry a read
// selected, and reports whether that entry left the registry because the
// store holds its bytes, so the read can answer from the store instead. A
// newer owner, a held acknowledgement, bytes the store does not hold, or a
// read-built entry without a completion keep the entry. A canonical deletion
// can independently prove its publication even when its read's ticket failed.
func (p *pendingProjections) retireCaughtUp(store projectionStore, entry *projectionEntry, proveReadDelete func() bool) bool {
	p.mu.Lock()
	current, revision, published := p.snap.Load().entries[entry.key], entry.sourceEvents, entry.catchUpPublished
	p.mu.Unlock()
	needsDeleteProof := entry.commitSeq == 0 && !published
	if needsDeleteProof && proveReadDelete == nil {
		return false
	}
	if current != entry {
		// A receipt or a concurrent read may already have retired it.
		return current == nil && entry.checkedRetired.Load()
	}
	revisions := map[*projectionEntry]uint64{entry: revision}
	if needsDeleteProof {
		if !proveReadDelete() {
			return false
		}
		p.retired.Add(int64(p.dropCheckedRetired([]*projectionEntry{entry}, revisions, true)))
		return p.snap.Load().entries[entry.key] == nil
	}
	caughtUp := p.caughtUp(store, map[string][]*projectionEntry{entry.repoPrefix: {entry}}, revisions)
	if len(caughtUp) == 0 {
		return false
	}
	p.retired.Add(int64(p.dropCheckedRetired(caughtUp, revisions, false)))
	return p.snap.Load().entries[entry.key] == nil
}

// holdsUnpublished applies retireSelected's evidence to one entry that was
// never published: the store holds its content hash before and after its
// nodes are read, and a checked store still validates. The entry stands in
// for an owner only while its key has none, so a newer owner answers false. A
// divergent payload is counted and still reported held, since retirement
// drops it too.
func (p *pendingProjections) holdsUnpublished(store projectionStore, e *projectionEntry) bool {
	candidates := storeHolds(store, e.repoPrefix, []*projectionEntry{e})
	if len(candidates) != 1 {
		return false
	}
	diverged := len(indexer.DiffProjectedNodes(e.layer.FileNodes(e.graphPath), store.GetFileNodes(e.graphPath))) > 0
	if len(storeHolds(store, e.repoPrefix, candidates)) != 1 {
		return false
	}
	if checked, ok := store.(interface{ validateProjectionRetirement() error }); ok && checked.validateProjectionRetirement() != nil {
		return false
	}
	if p.snap.Load().entries[e.key] != nil {
		return false
	}
	if diverged {
		p.divergence.Add(1)
	}
	return true
}

func (p *pendingProjections) dropCheckedRetired(entries []*projectionEntry, revisions map[*projectionEntry]uint64, requireCurrentRevision bool) int {
	if len(entries) == 0 {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	current := p.snap.Load()
	drop := make([]*projectionEntry, 0, len(entries))
	for _, entry := range entries {
		if current.entries[entry.key] != entry {
			continue
		}
		revision, observed := revisions[entry]
		checked := observed && entry.sourceEvents == revision && !entry.suspect.Load()
		if requireCurrentRevision && !checked {
			continue
		}
		// Invalidated proof cannot bypass the active handler's hold or
		// authorize a deferred checked retirement.
		if entry.acknowledgementPending {
			if checked {
				entry.acknowledgementRetirement = true
				entry.acknowledgementRevision = revision
			}
			continue
		}
		if checked {
			entry.checkedRetired.Store(true)
		}
		drop = append(drop, entry)
	}
	return p.dropAllLocked(drop)
}

// storeHolds returns the entries whose content the store holds now.
func storeHolds(store projectionStore, prefix string, entries []*projectionEntry) []*projectionEntry {
	if len(entries) == 0 {
		return nil
	}
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = e.graphPath
	}
	rows, err := store.FileMetasByPaths(prefix, paths)
	if err != nil {
		return nil
	}
	var held []*projectionEntry
	for _, e := range entries {
		row, ok := rows[e.graphPath]
		if e.tombstone {
			ok = !ok
		} else {
			ok = ok && row.ContentHash == e.hash
		}
		if ok {
			held = append(held, e)
		}
	}
	return held
}
