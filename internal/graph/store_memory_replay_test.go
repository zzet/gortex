package graph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seedJournal journals one real node through the store's own write path and
// closes the journal, leaving a valid one-op file the tests append to.
func seedJournal(t *testing.T, path string) *MemoryStore {
	t.Helper()
	m := NewMemoryStore()
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	t.Cleanup(func() { _ = m.CloseJournal() }) // release the handle: Windows TempDir cleanup cannot unlink a pinned file
	m.AddNode(&Node{ID: "repoA/a.go::f", Kind: KindFunction, Name: "f", FilePath: "a.go"})
	if err := m.CloseJournal(); err != nil {
		t.Fatalf("CloseJournal: %v", err)
	}
	return m
}

func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.WriteString(l + "\n"); err != nil {
			t.Fatalf("append %q: %v", l, err)
		}
	}
}

// appendRaw appends bytes to the journal WITHOUT a trailing newline: the
// shape a crash leaves when it cuts a record mid-write.
func appendRaw(t *testing.T, path, fragment string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("append raw: %v", err)
	}
	defer f.Close()
	if _, err := f.WriteString(fragment); err != nil {
		t.Fatalf("append raw %q: %v", fragment, err)
	}
}

func TestReplayJournalCountsUnknownOps(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path)
	appendLines(t, path, `{"op":"add_batch_nodes","nodes":[{}]}`, `{"op":"from_the_future"}`)

	m := NewMemoryStore()
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 2 {
		t.Fatalf("applied ops: want 2 (seed + batch; unknown excluded), got %d", ops)
	}
	unknown, corruptMidFile, corruptLine, skippedStale, epochLagged := m.ReplayAnomalies()
	if unknown != 1 {
		t.Fatalf("unknown ops: want 1, got %d", unknown)
	}
	if corruptMidFile || corruptLine != 0 || skippedStale || epochLagged {
		t.Fatalf("unexpected corruption signal: midFile=%v line=%d", corruptMidFile, corruptLine)
	}
}

func TestReplayJournalMidFileCorruptionFlagged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path)
	// Corrupt line in the MIDDLE: a journal this process cannot have
	// written. Replay stops (derived-cache semantics) but must name the
	// shape, not silently pass it off as a torn tail.
	appendLines(t, path, "{not json at all", `{"op":"add_node"}`)

	m := NewMemoryStore()
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 1 {
		t.Fatalf("applied ops: want 1, got %d", ops)
	}
	_, corruptMidFile, corruptLine, _, _ := m.ReplayAnomalies()
	if !corruptMidFile {
		t.Fatalf("mid-file corruption not flagged")
	}
	if corruptLine != 3 {
		t.Fatalf("corrupt line: want 3 (header + op + appended), got %d", corruptLine)
	}
}

func TestReplayJournalTornTailNotFlaggedMidFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path)
	// Corrupt LAST line: the ordinary crash-between-flushes shape.
	appendLines(t, path, `{"op":"add_nod`)

	m := NewMemoryStore()
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 1 {
		t.Fatalf("applied ops: want 1, got %d", ops)
	}
	_, corruptMidFile, corruptLine, _, _ := m.ReplayAnomalies()
	if corruptMidFile {
		t.Fatalf("torn tail flagged as mid-file corruption")
	}
	if corruptLine != 3 {
		t.Fatalf("corrupt line: want 3 (header + op + appended), got %d", corruptLine)
	}
}

func TestReplayJournalEmptyBatchMemberTolerated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path)
	// A structurally valid batch op whose member projects to a zero-value
	// node: replay must neither panic nor invent a mutation.
	appendLines(t, path, `{"op":"add_batch_nodes","nodes":[{}]}`)

	m := NewMemoryStore()
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 2 {
		t.Fatalf("applied ops: want 2, got %d", ops)
	}
	if n := m.GetNode(""); n != nil {
		t.Fatalf("zero-value member materialised a node: %+v", n)
	}
	if unknown, _, _, _, _ := m.ReplayAnomalies(); unknown != 0 {
		t.Fatalf("empty batch member counted as unknown op: %d", unknown)
	}
}

// TestJournalDegradeToInMemory exercises the JournalErr contract: once the
// journal append fails, the store keeps serving in memory and surfaces the
// first failure instead of retrying or crashing.
func TestJournalDegradeToInMemory(t *testing.T) {
	dir := t.TempDir()
	m := NewMemoryStore()
	if err := m.OpenJournal(filepath.Join(dir, "journal.jsonl")); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	if err := m.journalFile.Close(); err != nil {
		t.Fatalf("pre-close: %v", err)
	}

	n := &Node{ID: "repoA/b.go::g", Kind: KindFunction, Name: "g", FilePath: "b.go"}
	m.AddNode(n) // record fails on the closed file; apply must still land

	if m.JournalErr() == nil {
		t.Fatalf("JournalErr not set after append failure")
	}
	if got := m.GetNode(n.ID); got == nil || got.Name != "g" {
		t.Fatalf("degraded store lost the applied node: %+v", got)
	}
	// CloseJournal may legitimately fail here (it flushes onto the already
	// closed file); the degrade contract only requires JournalErr surfaced
	// and the graph serving.
	_ = m.CloseJournal()
	if !strings.Contains(m.JournalErr().Error(), "memory journal") {
		t.Fatalf("unexpected JournalErr shape: %v", m.JournalErr())
	}
}

func TestJournalEpochHeaderWrittenAndBumped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	if NewMemoryStore().JournalEpoch() != 0 {
		t.Fatalf("fresh store epoch: want 0")
	}
	m := seedJournal(t, path) // open + one op + close
	if m.JournalEpoch() != 0 {
		t.Fatalf("epoch after open: want 0, got %d", m.JournalEpoch())
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.HasPrefix(string(first), `{"op":"journal_open","ts":`) ||
		!strings.Contains(string(first), `"epoch":0`) {
		t.Fatalf("first journal line is not the epoch-0 header: %q", first)
	}

	// A reset after a (simulated) snapshot bumps the generation and re-arms
	// the header.
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := m.ResetJournal(); err != nil {
		t.Fatalf("ResetJournal: %v", err)
	}
	if m.JournalEpoch() != 1 {
		t.Fatalf("epoch after reset: want 1, got %d", m.JournalEpoch())
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after reset: %v", err)
	}
	if !strings.Contains(string(second), `"epoch":1`) {
		t.Fatalf("reset did not write the epoch-1 header: %q", second)
	}
}

// TestReplaySkipsJournalOlderThanSnapshot pins the epoch pairing: a journal
// whose header generation is below the loaded snapshot's is fully contained
// in that snapshot (mutations are blocked for the whole dump), so replay
// skips it and reports why.
func TestReplaySkipsJournalOlderThanSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path) // header epoch=0, one add_node op

	m := NewMemoryStore(WithJournalEpoch(1)) // snapshot generation 1
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 0 {
		t.Fatalf("stale journal replayed %d ops", ops)
	}
	if _, _, _, skipped, lagged := m.ReplayAnomalies(); !skipped || lagged {
		t.Fatalf("anomalies: want skipped=true lagged=false, got skipped=%v lagged=%v", skipped, lagged)
	}
	if n := m.GetNode("repoA/a.go::f"); n != nil {
		t.Fatalf("skipped journal still applied its op: %+v", n)
	}
}

// TestReplayFlagsJournalNewerThanSnapshot covers the lagged-sidecar case:
// the journal's generation is ahead of the epoch file, so replay runs (the
// safe direction) and flags the discrepancy.
func TestReplayFlagsJournalNewerThanSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	// A journal written by a generation-1 store (header epoch=1), replayed
	// against a store whose loaded snapshot generation is 0 — the shape a
	// crashed epoch-sidecar write produces.
	m1 := NewMemoryStore(WithJournalEpoch(1))
	if err := m1.OpenJournal(path); err != nil {
		t.Fatalf("open gen1 journal: %v", err)
	}
	m1.AddNode(&Node{ID: "repoA/z.go::z", Kind: KindFunction, Name: "z", FilePath: "z.go"})
	if err := m1.CloseJournal(); err != nil {
		t.Fatalf("close: %v", err)
	}

	m := NewMemoryStore() // epoch 0
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 1 {
		t.Fatalf("lagged-sidecar journal must replay: applied %d ops", ops)
	}
	if _, _, _, skipped, lagged := m.ReplayAnomalies(); skipped || !lagged {
		t.Fatalf("anomalies: want skipped=false lagged=true, got skipped=%v lagged=%v", skipped, lagged)
	}
	if n := m.GetNode("repoA/z.go::z"); n == nil {
		t.Fatalf("lagged-sidecar journal op not applied")
	}
}

// TestReplayLegacyHeaderlessJournalUnchanged: journals written before the
// epoch marker have no header — they replay exactly as before.
func TestReplayLegacyHeaderlessJournalUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path)
	// Strip the header line, leaving a bare op.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.SplitN(strings.TrimSpace(string(data)), "\n", 2)
	if len(lines) != 2 {
		t.Fatalf("unexpected journal shape: %q", data)
	}
	if err := os.WriteFile(path, []byte(lines[1]+"\n"), 0o644); err != nil {
		t.Fatalf("write legacy journal: %v", err)
	}

	m := NewMemoryStore(WithJournalEpoch(7))
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 1 {
		t.Fatalf("legacy journal ops: want 1, got %d", ops)
	}
	if _, _, _, skipped, lagged := m.ReplayAnomalies(); skipped || lagged {
		t.Fatalf("legacy journal flagged: skipped=%v lagged=%v", skipped, lagged)
	}
	if n := m.GetNode("repoA/a.go::f"); n == nil {
		t.Fatalf("legacy journal op not applied")
	}
}

// TestReplayMidFileHeaderBenign: an append-open after a crash leaves a second
// header mid-file; replay must treat it as a known no-op.
func TestReplayMidFileHeaderBenign(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path)
	appendLines(t, path, `{"op":"journal_open","ts":1,"epoch":0}`)

	m := NewMemoryStore()
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 2 {
		t.Fatalf("ops: want 2 (seed op + benign header), got %d", ops)
	}
	if unknown, _, _, _, _ := m.ReplayAnomalies(); unknown != 0 {
		t.Fatalf("mid-file header counted as unknown op: %d", unknown)
	}
}

// TestReplayTornTailRepairRecoversPostRepairMutation is the S2 recovery test
// (PR #901 review): a journal that ends in a torn record (a crash cut the
// last write short) is replayed, the journal is reopened — which must repair
// the torn suffix instead of appending behind it — one new mutation is
// journaled and closed, and a fresh store with NO snapshot replays the file
// and recovers BOTH the pre-repair and the post-repair mutation. Before the
// repair the new record landed behind the unreplayable fragment and the
// next replay stopped there, losing it.
func TestReplayTornTailRepairRecoversPostRepairMutation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path) // header + one valid add_node: the pre-repair mutation
	torn := `{"op":"add_node","ts":`
	appendRaw(t, path, torn) // crash mid-write: no newline, partial record

	m := NewMemoryStore()
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 1 {
		t.Fatalf("applied ops before repair: want 1, got %d", ops)
	}
	_, corruptMidFile, corruptLine, _, _ := m.ReplayAnomalies()
	if corruptMidFile || corruptLine != 3 {
		t.Fatalf("precondition: torn tail must not be mid-file corruption: midFile=%v line=%d", corruptMidFile, corruptLine)
	}

	// OpenJournal repairs the torn suffix, then the store journals one new
	// mutation on top of the repaired boundary.
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	m.AddNode(&Node{ID: "repoA/b.go::g", Kind: KindFunction, Name: "g", FilePath: "b.go"})
	if err := m.CloseJournal(); err != nil {
		t.Fatalf("CloseJournal: %v", err)
	}

	fresh := NewMemoryStore() // no snapshot: the journal is the only state
	freshOps, err := fresh.ReplayJournal(path)
	if err != nil {
		t.Fatalf("fresh ReplayJournal: %v", err)
	}
	if freshOps != 2 {
		t.Fatalf("fresh replay ops: want 2 (pre- + post-repair), got %d", freshOps)
	}
	if n := fresh.GetNode("repoA/a.go::f"); n == nil || n.Name != "f" {
		t.Fatalf("pre-repair mutation lost after repair: %+v", n)
	}
	if n := fresh.GetNode("repoA/b.go::g"); n == nil || n.Name != "g" {
		t.Fatalf("post-repair mutation lost behind torn suffix: %+v", n)
	}
}

// TestJournalTruncatedBytesReportsRemovedTail pins the repair accounting:
// JournalTruncatedBytes reports exactly what the last OpenJournal removed
// from the torn suffix, and zero on a store that never repaired one.
func TestJournalTruncatedBytesReportsRemovedTail(t *testing.T) {
	if got := NewMemoryStore().JournalTruncatedBytes(); got != 0 {
		t.Fatalf("fresh store truncated bytes: want 0, got %d", got)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path)
	torn := `{"op":"add_node","ts":`
	appendRaw(t, path, torn)

	m := NewMemoryStore()
	if _, err := m.ReplayJournal(path); err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	t.Cleanup(func() { _ = m.CloseJournal() })
	if got := m.JournalTruncatedBytes(); got != int64(len(torn)) {
		t.Fatalf("JournalTruncatedBytes: want %d (the torn fragment), got %d", len(torn), got)
	}
}

// TestOpenJournalRefusesMidFileCorruptionLeavesFileIntact is S1's second
// half (PR #901 review): when replay flags corruption MID-FILE, OpenJournal
// must refuse to attach — truncating to the replay boundary would destroy
// the valid records behind the corrupt line — and must leave the file
// byte-identical so the caller can rotate or investigate.
func TestOpenJournalRefusesMidFileCorruptionLeavesFileIntact(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path)
	appendLines(t, path, "{not json at all", `{"op":"add_node"}`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}

	m := NewMemoryStore()
	if _, err := m.ReplayJournal(path); err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	_, corruptMidFile, corruptLine, _, _ := m.ReplayAnomalies()
	if !corruptMidFile || corruptLine != 3 {
		t.Fatalf("precondition: mid-file corruption not flagged as line 3: midFile=%v line=%d", corruptMidFile, corruptLine)
	}

	operr := m.OpenJournal(path)
	if operr == nil {
		t.Fatalf("OpenJournal accepted a journal with mid-file corruption")
	}
	if !strings.Contains(operr.Error(), path) {
		t.Fatalf("refusal does not name the path: %v", operr)
	}
	if !strings.Contains(operr.Error(), fmt.Sprintf("line %d", corruptLine)) {
		t.Fatalf("refusal does not name the corrupt line: %v", operr)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("refusal modified the journal file")
	}
}

// journalRecordLine returns the LAST journal line whose op field is opID,
// or "" when the journal holds none.
func journalRecordLine(t *testing.T, path, opID string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	var line string
	for l := range strings.Lines(string(data)) {
		if strings.Contains(l, `"op":"`+opID+`"`) {
			line = l
		}
	}
	return line
}

// TestAddBatchInertFirstRepeatReplaysLiveState is the [A, B, A] discriminator
// for the batch inertness guard (PR #901 review S3): the batch's first entry
// for an identity is inert against the PRE-batch graph (the identity already
// holds payload A), then the batch changes the identity to B and restores A.
// Judging every entry against the pre-batch graph alone drops the restore
// (it equals the pre-batch payload) and the journal replays B while the live
// graph ends at A. The guard must judge repeats against identities already
// seen IN THE BATCH, so the restore is journaled and replay converges.
func TestAddBatchInertFirstRepeatReplaysLiveState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	m := NewMemoryStore()
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	t.Cleanup(func() { _ = m.CloseJournal() })
	// Pre-batch state: both identities already hold payload A.
	m.AddNode(&Node{ID: "repoA/a.go::f", Kind: KindFunction, Name: "f", FilePath: "a.go"})
	m.AddNode(&Node{ID: "repoA/b.go::g", Kind: KindFunction, Name: "g", FilePath: "b.go"})
	m.AddEdge(&Edge{From: "repoA/a.go::f", To: "repoA/b.go::g", Kind: EdgeCalls, Confidence: 0.9})

	// One batch, [A, B, A] for both identities — detached objects, the
	// shape a real reconcile pass produces. Entry 1 is inert against the
	// pre-batch graph; entry 2 changes the identity; entry 3 restores A.
	m.AddBatch(
		[]*Node{
			{ID: "repoA/a.go::f", Kind: KindFunction, Name: "f", FilePath: "a.go"},
			{ID: "repoA/a.go::f", Kind: KindFunction, Name: "b", FilePath: "a.go"},
			{ID: "repoA/a.go::f", Kind: KindFunction, Name: "f", FilePath: "a.go"},
		},
		[]*Edge{
			{From: "repoA/a.go::f", To: "repoA/b.go::g", Kind: EdgeCalls, Confidence: 0.9},
			{From: "repoA/a.go::f", To: "repoA/b.go::g", Kind: EdgeCalls, Confidence: 0.5},
			{From: "repoA/a.go::f", To: "repoA/b.go::g", Kind: EdgeCalls, Confidence: 0.9},
		})
	if err := m.CloseJournal(); err != nil {
		t.Fatalf("CloseJournal: %v", err)
	}

	// The live graph ends at A (last-wins apply of the full batch).
	if n := m.GetNode("repoA/a.go::f"); n == nil || n.Name != "f" {
		t.Fatalf("live node ended away from A: %+v", n)
	}
	var liveEdge *Edge
	for _, e := range m.GetOutEdges("repoA/a.go::f") {
		if e != nil && e.To == "repoA/b.go::g" && e.Kind == EdgeCalls {
			liveEdge = e
		}
	}
	if liveEdge == nil || liveEdge.Confidence != 0.9 {
		t.Fatalf("live edge ended away from A: %+v", liveEdge)
	}

	// The journal reproduces the applied sequence: the inert first entry
	// stays unjournaled (first for its identity, judged against the
	// pre-batch graph), but the change and the restore are both there.
	nodesLine := journalRecordLine(t, path, "add_batch_nodes")
	if nodesLine == "" {
		t.Fatalf("no add_batch_nodes record in journal")
	}
	var nodesRec struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(nodesLine), &nodesRec); err != nil {
		t.Fatalf("unmarshal nodes record %q: %v", nodesLine, err)
	}
	if len(nodesRec.Nodes) != 2 || nodesRec.Nodes[0].Name != "b" || nodesRec.Nodes[1].Name != "f" {
		t.Fatalf("journal nodes record = %+v, want [b f] (change + restore)", nodesRec.Nodes)
	}
	edgesLine := journalRecordLine(t, path, "add_batch_edges")
	if edgesLine == "" {
		t.Fatalf("no add_batch_edges record in journal")
	}
	var edgesRec struct {
		Edges []struct {
			Confidence float64 `json:"confidence"`
		} `json:"edges"`
	}
	if err := json.Unmarshal([]byte(edgesLine), &edgesRec); err != nil {
		t.Fatalf("unmarshal edges record %q: %v", edgesLine, err)
	}
	if len(edgesRec.Edges) != 2 || edgesRec.Edges[0].Confidence != 0.5 || edgesRec.Edges[1].Confidence != 0.9 {
		t.Fatalf("journal edges record = %+v, want [0.5 0.9] (change + restore)", edgesRec.Edges)
	}

	// Replay into a fresh store must end where the live graph ends.
	fresh := NewMemoryStore()
	if _, err := fresh.ReplayJournal(path); err != nil {
		t.Fatalf("fresh ReplayJournal: %v", err)
	}
	if n := fresh.GetNode("repoA/a.go::f"); n == nil || n.Name != "f" {
		t.Fatalf("replay diverged from live node state: %+v", n)
	}
	var replayEdge *Edge
	for _, e := range fresh.GetOutEdges("repoA/a.go::f") {
		if e != nil && e.To == "repoA/b.go::g" && e.Kind == EdgeCalls {
			replayEdge = e
		}
	}
	if replayEdge == nil || replayEdge.Confidence != 0.9 {
		t.Fatalf("replay diverged from live edge state: %+v", replayEdge)
	}
}

// TestSetEdgeProvenanceBatchInertFirstRepeatReplaysLiveState is the [A, B,
// A] provenance counterpart of the AddBatch discriminator (PR #901 review
// S3): the batch's first update is inert against the PRE-batch graph (its
// NewOrigin equals the stored Origin), then the batch changes the origin and
// restores it. Judging every update against the pre-batch graph alone drops
// the restore; the batch-seen check keeps it, so the journal record holds
// the applied update sequence for the repeated identity — the change AND
// the restore.
func TestSetEdgeProvenanceBatchInertFirstRepeatReplaysLiveState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	m := NewMemoryStore()
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	t.Cleanup(func() { _ = m.CloseJournal() })
	m.AddNode(&Node{ID: "repoA/a.go::f", Kind: KindFunction, Name: "f", FilePath: "a.go"})
	m.AddNode(&Node{ID: "repoA/b.go::g", Kind: KindFunction, Name: "g", FilePath: "b.go"})
	// The stored edge pointer is the realistic batch member (the caller
	// passes the edge it holds from the graph, as the storetest conformance
	// suite does): Graph.SetEdgeProvenance updates it in place.
	edge := &Edge{From: "repoA/a.go::f", To: "repoA/b.go::g", Kind: EdgeCalls, Origin: "old"}
	m.AddEdge(edge)

	// [A, B, A]: entry 1 is inert against the pre-batch graph (old == old),
	// entry 2 changes, entry 3 restores.
	changed := m.SetEdgeProvenanceBatch([]EdgeProvenanceUpdate{
		{Edge: edge, NewOrigin: "old"},
		{Edge: edge, NewOrigin: "new"},
		{Edge: edge, NewOrigin: "old"},
	})
	if changed != 2 {
		t.Fatalf("changed updates: want 2 (A->A is a no-op), got %d", changed)
	}
	if err := m.CloseJournal(); err != nil {
		t.Fatalf("CloseJournal: %v", err)
	}

	// The live edge ends back at the old origin.
	liveOrigin := ""
	for _, e := range m.GetOutEdges("repoA/a.go::f") {
		if e != nil && e.To == "repoA/b.go::g" && e.Kind == EdgeCalls {
			liveOrigin = e.Origin
		}
	}
	if liveOrigin != "old" {
		t.Fatalf("live edge origin: want \"old\", got %q", liveOrigin)
	}

	// The journal record must hold the applied update sequence for the
	// repeated identity: the change and the restore. Judging the restore
	// against the pre-batch graph alone drops it (its NewOrigin equals the
	// pre-batch Origin) and the record degenerates to [new] while the live
	// edge ends at old.
	line := journalRecordLine(t, path, "set_edge_provenance_batch")
	if line == "" {
		t.Fatalf("no set_edge_provenance_batch record in journal")
	}
	var rec struct {
		Provenance []struct {
			NewOrigin string `json:"new_origin"`
		} `json:"provenance"`
	}
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("unmarshal batch record %q: %v", line, err)
	}
	if len(rec.Provenance) != 2 || rec.Provenance[0].NewOrigin != "new" || rec.Provenance[1].NewOrigin != "old" {
		t.Fatalf("journal batch updates = %+v, want [new old] (change + restore for the repeated identity)", rec.Provenance)
	}

	// And a fresh replay stays consistent with the live state (replay
	// applies provenance ops on the journal's detached payloads, so the
	// replayed edge keeps the journaled add_edge payload's origin — the
	// same "old" the live batch restored).
	fresh := NewMemoryStore()
	if _, err := fresh.ReplayJournal(path); err != nil {
		t.Fatalf("fresh ReplayJournal: %v", err)
	}
	replayOrigin := ""
	for _, e := range fresh.GetOutEdges("repoA/a.go::f") {
		if e != nil && e.To == "repoA/b.go::g" && e.Kind == EdgeCalls {
			replayOrigin = e.Origin
		}
	}
	if replayOrigin != "old" {
		t.Fatalf("replay diverged from live edge origin: want \"old\", got %q", replayOrigin)
	}
}

// TestReplayJournalUnterminatedDurableLastRecordEndToEnd covers the
// unterminated-but-durable boundary (PR #901 review S1 follow-up): a crash
// can land exactly between a record's JSON end and its '\n', leaving a
// fully decodable last line with no terminator. Replay must apply it and
// never hand it to the torn-tail repair: OpenJournal terminates the file
// instead, so the next append starts a new line — appended onto the
// record's line it would merge with it, the merged line would decode as
// garbage on the next replay, and the torn-tail repair would cut the
// durable record with the garbage.
func TestReplayJournalUnterminatedDurableLastRecordEndToEnd(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	// Write header + two records through the store's own path, then drop
	// the trailing '\n' — the byte-exact shape of a crash that cut the
	// write between the record's JSON end and its terminator.
	w := NewMemoryStore()
	if err := w.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	t.Cleanup(func() { _ = w.CloseJournal() })
	w.AddNode(&Node{ID: "repoA/a.go::f", Kind: KindFunction, Name: "f", FilePath: "a.go"})
	w.AddNode(&Node{ID: "repoA/c.go::h", Kind: KindFunction, Name: "h", FilePath: "c.go"})
	if err := w.CloseJournal(); err != nil {
		t.Fatalf("CloseJournal: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	unterminated := bytes.TrimSuffix(data, []byte("\n"))
	if bytes.Equal(unterminated, data) {
		t.Fatalf("precondition: journal does not end with a newline")
	}
	if err := os.WriteFile(path, unterminated, 0o644); err != nil {
		t.Fatalf("write unterminated journal: %v", err)
	}

	m := NewMemoryStore()
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 2 {
		t.Fatalf("applied ops: want 2 (durable record included), got %d", ops)
	}
	if n := m.GetNode("repoA/c.go::h"); n == nil || n.Name != "h" {
		t.Fatalf("unterminated durable record not applied: %+v", n)
	}
	_, corruptMidFile, corruptLine, _, _ := m.ReplayAnomalies()
	if corruptMidFile || corruptLine != 0 {
		t.Fatalf("durable unterminated record flagged as corruption: midFile=%v line=%d", corruptMidFile, corruptLine)
	}

	// OpenJournal must terminate the file, not truncate it: the boundary is
	// the end of the file and the durable record stays byte-for-byte.
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	t.Cleanup(func() { _ = m.CloseJournal() })
	if got := m.JournalTruncatedBytes(); got != 0 {
		t.Fatalf("JournalTruncatedBytes: want 0 (durable record never truncated), got %d", got)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after open: %v", err)
	}
	if want := append(append([]byte{}, unterminated...), '\n'); !bytes.Equal(after, want) {
		t.Fatalf("OpenJournal did not terminate the durable record exactly once:\ngot  %q\nwant %q", after, want)
	}

	// One new mutation on top — it must land on its own line.
	m.AddNode(&Node{ID: "repoA/d.go::k", Kind: KindFunction, Name: "k", FilePath: "d.go"})
	if err := m.CloseJournal(); err != nil {
		t.Fatalf("CloseJournal: %v", err)
	}

	// A fresh store with no snapshot replays the file and finds BOTH
	// records intact, and the durable record is still its own line.
	fresh := NewMemoryStore()
	freshOps, err := fresh.ReplayJournal(path)
	if err != nil {
		t.Fatalf("fresh ReplayJournal: %v", err)
	}
	if freshOps != 3 {
		t.Fatalf("fresh replay ops: want 3, got %d", freshOps)
	}
	if n := fresh.GetNode("repoA/c.go::h"); n == nil || n.Name != "h" {
		t.Fatalf("durable record lost across the repair: %+v", n)
	}
	if n := fresh.GetNode("repoA/d.go::k"); n == nil || n.Name != "k" {
		t.Fatalf("post-terminator mutation lost: %+v", n)
	}
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read full: %v", err)
	}
	if !bytes.Contains(full, append(append([]byte{}, unterminated...), '\n')) {
		t.Fatalf("durable record no longer intact as its own line:\n%s", full)
	}

	// The repair state is consumed: a second OpenJournal must neither
	// re-truncate nor re-terminate at the stale boundary.
	beforeSecond, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read before second open: %v", err)
	}
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("second OpenJournal: %v", err)
	}
	afterSecond, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after second open: %v", err)
	}
	if !bytes.Equal(beforeSecond, afterSecond) {
		t.Fatalf("second OpenJournal modified the file at a stale boundary")
	}
	if got := m.JournalTruncatedBytes(); got != 0 {
		t.Fatalf("JournalTruncatedBytes after second open: want 0, got %d", got)
	}
}

// TestReplayJournalUndecodableTailStillTruncated distinguishes the two
// unterminated-tail shapes by repair behaviour: a record a crash cut
// mid-JSON cannot be decoded, so it is a genuine torn tail — replay still
// hands OpenJournal the byte before it for truncation, and a second open
// must not re-truncate at the stale boundary (PR #901 review S1 follow-up).
func TestReplayJournalUndecodableTailStillTruncated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	seedJournal(t, path)
	torn := `{"op":"add_node","ts":`
	appendRaw(t, path, torn)

	m := NewMemoryStore()
	ops, err := m.ReplayJournal(path)
	if err != nil {
		t.Fatalf("ReplayJournal: %v", err)
	}
	if ops != 1 {
		t.Fatalf("applied ops: want 1, got %d", ops)
	}
	_, corruptMidFile, corruptLine, _, _ := m.ReplayAnomalies()
	if corruptMidFile || corruptLine != 3 {
		t.Fatalf("precondition: undecodable tail must stay a torn tail: midFile=%v line=%d", corruptMidFile, corruptLine)
	}

	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	if got := m.JournalTruncatedBytes(); got != int64(len(torn)) {
		t.Fatalf("JournalTruncatedBytes: want %d, got %d", len(torn), got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if bytes.HasSuffix(data, []byte(torn)) {
		t.Fatalf("torn fragment not truncated:\n%s", data)
	}
	if err := m.CloseJournal(); err != nil {
		t.Fatalf("CloseJournal: %v", err)
	}

	// The repair state is consumed: a second OpenJournal can neither
	// re-truncate nor re-write anything at the stale boundary, and the
	// truncation accounting stays readable for the accessor.
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("second OpenJournal: %v", err)
	}
	t.Cleanup(func() { _ = m.CloseJournal() })
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after second open: %v", err)
	}
	if !bytes.Equal(data, after) {
		t.Fatalf("second OpenJournal re-truncated or re-wrote at the stale boundary")
	}
	if got := m.JournalTruncatedBytes(); got != int64(len(torn)) {
		t.Fatalf("JournalTruncatedBytes after second open: want %d (still readable), got %d", len(torn), got)
	}
}

// TestAddBatchSetAndRestoreReplaysLiveState is the S4 replay regression for
// AddBatch (PR #901 review S3): a batch that writes payload B for an
// identity and then restores payload A with detached objects must journal
// BOTH entries — the second is inert against the PRE-batch graph, but the
// journal has to reproduce the applied sequence, not the pre-batch state.
// A replay into a fresh store must end where the live graph ends.
func TestAddBatchSetAndRestoreReplaysLiveState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	m := NewMemoryStore()
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	t.Cleanup(func() { _ = m.CloseJournal() })
	m.AddNode(&Node{ID: "repoA/a.go::f", Kind: KindFunction, Name: "f", FilePath: "a.go"})
	m.AddNode(&Node{ID: "repoA/b.go::g", Kind: KindFunction, Name: "g", FilePath: "b.go"})
	m.AddEdge(&Edge{From: "repoA/a.go::f", To: "repoA/b.go::g", Kind: EdgeCalls, Confidence: 0.9})

	// One batch: write payload B, then restore payload A. Detached objects,
	// as a real reconcile pass produces them.
	nodeB := &Node{ID: "repoA/a.go::f", Kind: KindFunction, Name: "b", FilePath: "a.go"}
	nodeA2 := &Node{ID: "repoA/a.go::f", Kind: KindFunction, Name: "f", FilePath: "a.go"}
	edgeB := &Edge{From: "repoA/a.go::f", To: "repoA/b.go::g", Kind: EdgeCalls, Confidence: 0.5}
	edgeA2 := &Edge{From: "repoA/a.go::f", To: "repoA/b.go::g", Kind: EdgeCalls, Confidence: 0.9}
	m.AddBatch([]*Node{nodeB, nodeA2}, []*Edge{edgeB, edgeA2})
	if err := m.CloseJournal(); err != nil {
		t.Fatalf("CloseJournal: %v", err)
	}

	// The live graph ends at A (last-wins apply of the full batch).
	if n := m.GetNode("repoA/a.go::f"); n == nil || n.Name != "f" {
		t.Fatalf("live node ended at B: %+v", n)
	}
	var liveEdge *Edge
	for _, e := range m.GetOutEdges("repoA/a.go::f") {
		if e != nil && e.To == "repoA/b.go::g" && e.Kind == EdgeCalls {
			liveEdge = e
		}
	}
	if liveEdge == nil || liveEdge.Confidence != 0.9 {
		t.Fatalf("live edge ended at B: %+v", liveEdge)
	}

	// Replay into a fresh store must reproduce that final state.
	fresh := NewMemoryStore()
	if _, err := fresh.ReplayJournal(path); err != nil {
		t.Fatalf("fresh ReplayJournal: %v", err)
	}
	if n := fresh.GetNode("repoA/a.go::f"); n == nil || n.Name != "f" {
		t.Fatalf("replay diverged from live node state (dropped restore entry): %+v", n)
	}
	var replayEdge *Edge
	for _, e := range fresh.GetOutEdges("repoA/a.go::f") {
		if e != nil && e.To == "repoA/b.go::g" && e.Kind == EdgeCalls {
			replayEdge = e
		}
	}
	if replayEdge == nil || replayEdge.Confidence != 0.9 {
		t.Fatalf("replay diverged from live edge state (dropped restore entry): %+v", replayEdge)
	}
}

// TestSetEdgeProvenanceBatchSetAndRestoreReplaysLiveState is the S4 replay
// regression for SetEdgeProvenanceBatch (PR #901 review S3): a two-entry
// batch that sets a new origin and then restores the old one journals BOTH
// updates. The second update is inert against the PRE-batch graph (its
// NewOrigin equals the stored Origin) but the journal has to reproduce the
// applied sequence, so the restore entry must be journaled too.
//
// Note on what is observable: replay applies provenance ops through
// Graph.SetEdgeProvenance on the journal's detached payloads, which mutates
// only the payload — the replayed edge's Origin stays at whatever the last
// journaled add_edge carried. The divergence the missing restore entry
// would produce is therefore pinned here at the journal itself (the store's
// durability artifact): before the fix the record holds one update, after
// the fix it holds both.
func TestSetEdgeProvenanceBatchSetAndRestoreReplaysLiveState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	m := NewMemoryStore()
	if err := m.OpenJournal(path); err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	t.Cleanup(func() { _ = m.CloseJournal() })
	m.AddNode(&Node{ID: "repoA/a.go::f", Kind: KindFunction, Name: "f", FilePath: "a.go"})
	m.AddNode(&Node{ID: "repoA/b.go::g", Kind: KindFunction, Name: "g", FilePath: "b.go"})
	// The stored edge pointer is the realistic batch member (the caller
	// passes the edge it holds from the graph, as the storetest conformance
	// suite does): Graph.SetEdgeProvenance updates it in place.
	edge := &Edge{From: "repoA/a.go::f", To: "repoA/b.go::g", Kind: EdgeCalls, Origin: "old"}
	m.AddEdge(edge)

	changed := m.SetEdgeProvenanceBatch([]EdgeProvenanceUpdate{
		{Edge: edge, NewOrigin: "new"},
		{Edge: edge, NewOrigin: "old"},
	})
	if changed != 2 {
		t.Fatalf("changed updates: want 2, got %d", changed)
	}
	if err := m.CloseJournal(); err != nil {
		t.Fatalf("CloseJournal: %v", err)
	}

	// The live edge ends back at the old origin (new, then restore).
	liveOrigin := ""
	for _, e := range m.GetOutEdges("repoA/a.go::f") {
		if e != nil && e.To == "repoA/b.go::g" && e.Kind == EdgeCalls {
			liveOrigin = e.Origin
		}
	}
	if liveOrigin != "old" {
		t.Fatalf("live edge origin: want \"old\", got %q", liveOrigin)
	}

	// The journal must record BOTH batch updates — the set and the restore —
	// in one set_edge_provenance_batch record.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	var batchLine string
	for line := range strings.Lines(string(data)) {
		if strings.Contains(line, `"set_edge_provenance_batch"`) {
			batchLine = line
		}
	}
	if batchLine == "" {
		t.Fatalf("no set_edge_provenance_batch record in journal:\n%s", data)
	}
	var rec struct {
		Provenance []struct {
			NewOrigin string `json:"new_origin"`
		} `json:"provenance"`
	}
	if err := json.Unmarshal([]byte(batchLine), &rec); err != nil {
		t.Fatalf("unmarshal batch record %q: %v", batchLine, err)
	}
	if len(rec.Provenance) != 2 {
		t.Fatalf("journal batch record holds %d updates, want 2 (set + restore): %s", len(rec.Provenance), batchLine)
	}
	if rec.Provenance[0].NewOrigin != "new" || rec.Provenance[1].NewOrigin != "old" {
		t.Fatalf("journal batch updates = %+v, want [new old]", rec.Provenance)
	}

	// And a fresh replay stays consistent with the live state (the provenance
	// ops ride on detached payloads in replay, so the replayed edge keeps the
	// journaled add_edge payload's origin — which is the same "old" the live
	// batch restored).
	fresh := NewMemoryStore()
	if _, err := fresh.ReplayJournal(path); err != nil {
		t.Fatalf("fresh ReplayJournal: %v", err)
	}
	replayOrigin := ""
	for _, e := range fresh.GetOutEdges("repoA/a.go::f") {
		if e != nil && e.To == "repoA/b.go::g" && e.Kind == EdgeCalls {
			replayOrigin = e.Origin
		}
	}
	if replayOrigin != "old" {
		t.Fatalf("replay diverged from live edge origin: want \"old\", got %q", replayOrigin)
	}
}
