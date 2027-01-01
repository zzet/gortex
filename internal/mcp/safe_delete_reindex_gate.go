package mcp

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// A real safe_delete_symbol, rename_symbol, inline_symbol, or move_symbol to
// another package takes its decisive reads only where neither the startup nor
// a re-index in flight can hide a reference:
//
//   - the startup has resolved the references in and between the repositories:
//     one that was never bound is in no ledger of parked references (refused at
//     once; semantic enrichment, which follows, is not waited for);
//   - no whole-repository re-index is running anywhere, since the caller may
//     live in that repository (refused at once, naming the repositories);
//   - no indexer has files half replaced, from the restub that parks their
//     incoming references to the AddBatch that re-adds them (waited for up
//     to the relation wait, then refused); and no such window opens or closes
//     during the reads;
//   - no reference that was bound to the target, a cascade member or, for a
//     C++ method rename, any C++ method of that name is still parked on an
//     unresolved placeholder waiting for the incoming resolution to bind it
//     again (refused until it is rebound).
//
// Every refusal is retriable and writes nothing.

// reindexIndexers is the server's indexers: the multi-repository indexer's
// per-repository ones, or the single indexer.
func (s *Server) reindexIndexers() []*indexer.Indexer {
	var out []*indexer.Indexer
	if s.multiIndexer != nil {
		for _, prefix := range s.multiIndexer.RepoPrefixes() {
			if idx := s.multiIndexer.GetIndexer(prefix); idx != nil {
				out = append(out, idx)
			}
		}
	}
	if s.indexer != nil {
		out = append(out, s.indexer)
	}
	return out
}

// reindexSources is the server's indexers, whose replace windows a read can
// observe, and every holder of a whole-repository re-index state.
func (s *Server) reindexSources() ([]*indexer.Indexer, []repositoryReindexer) {
	indexers := s.reindexIndexers()
	var repoReindexers []repositoryReindexer
	if s.multiIndexer != nil {
		repoReindexers = append(repoReindexers, s.multiIndexer)
	}
	for _, idx := range indexers {
		repoReindexers = append(repoReindexers, idx)
	}
	return indexers, repoReindexers
}

// reindexSnapshot is the sequences of every indexer's windows and of every
// whole-repository re-index, observed while none was in flight.
type reindexSnapshot struct {
	files map[*indexer.Indexer]uint64
	repos map[repositoryReindexer]uint64
}

type repositoryReindexer interface {
	RepositoryReindexState() (uint64, []string)
	BaseReindexState(*indexer.BaseReplaceScope) (uint64, bool)
}

// unchanged reports whether no window and no whole-repository re-index began
// or ended since the snapshot.
func (snapshot reindexSnapshot) unchanged() bool {
	for idx, seq := range snapshot.files {
		if now, _ := idx.StructuralReplaceState(); now != seq {
			return false
		}
	}
	for r, seq := range snapshot.repos {
		if now, _ := r.RepositoryReindexState(); now != seq {
			return false
		}
	}
	return true
}

// safeDeleteReindexWaitHook runs when a delete waits on an open window.
// Tests use it to end the window at that point.
var safeDeleteReindexWaitHook func()

// quietReindexSnapshot returns the sequences once nothing is in flight. A
// whole-repository re-index refuses at once; an open window is waited for
// until deadline, then refused.
func (s *Server) quietReindexSnapshot(ctx context.Context, deadline time.Time) (reindexSnapshot, *mcp.CallToolResult, error) {
	indexers, repoReindexers := s.reindexSources()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		snapshot := reindexSnapshot{
			files: make(map[*indexer.Indexer]uint64, len(indexers)),
			repos: make(map[repositoryReindexer]uint64, len(repoReindexers)),
		}
		var repos []string
		for _, r := range repoReindexers {
			seq, inFlight := r.RepositoryReindexState()
			snapshot.repos[r] = seq
			repos = append(repos, inFlight...)
		}
		if len(repos) > 0 {
			return snapshot, repositoryReindexRefusal(repos), nil
		}
		var busy <-chan struct{}
		for _, idx := range indexers {
			seq, idle := idx.StructuralReplaceState()
			snapshot.files[idx] = seq
			if busy == nil {
				busy = idle
			}
		}
		if busy == nil {
			return snapshot, nil, nil
		}
		if hook := safeDeleteReindexWaitHook; hook != nil {
			hook()
		}
		select {
		case <-busy:
		case <-timer.C:
			return snapshot, reindexInFlightRefusal(), nil
		case <-ctx.Done():
			return snapshot, nil, ctx.Err()
		}
	}
}

func (s *Server) referenceReadGate(ctx context.Context, req *mcp.CallToolRequest) (reindexSnapshot, *mcp.CallToolResult, error) {
	if s.multiIndexer.StartupLinksPending() {
		return reindexSnapshot{}, s.unresolvedReferencesRefusal(), nil
	}
	return s.quietReindexSnapshot(ctx, relationWaitDeadline(ctx, takeRequestFreshness(req)))
}

func (s *Server) noteUnresolvedReferences(payload map[string]any) {
	payload["complete"] = false
	payload["reference_count_note"] = s.unresolvedReferencesNote()
}

func (s *Server) unresolvedReferencesNote() string {
	return "not final: the references in the index are not resolved yet" + s.warmupSnapshot().progress() + ", so more of them can appear"
}

func (s *Server) unresolvedReferencesRefusal() *mcp.CallToolResult {
	w := s.warmupSnapshot()
	data := map[string]any{"reason": "references_unresolved", "retry_scope": "read_only", "delivery_unknown": false}
	hint := "retry once they are resolved"
	if w.warming() {
		data["phase"], data["percent"] = w.phase, w.percent
	} else if w.incomplete {
		hint = "resolving them failed at startup: retry later, or restart the daemon if this stays"
	}
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeFileViewPending,
		Message:   "the references in the index are not resolved yet" + w.progress() + " and cannot be counted; nothing was changed; " + hint,
		Retriable: true,
		Data:      data,
	})
}

func reindexInFlightRefusal() *mcp.CallToolResult {
	return metadataTransientResult(ErrCodeFileViewPending,
		"a file is being re-indexed; references cannot be counted until it is re-added", "reindex_in_flight")
}

func repositoryReindexRefusal(repos []string) *mcp.CallToolResult {
	sort.Strings(repos)
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeFileViewPending,
		Message:   fmt.Sprintf("repository re-index in flight (%v); references cannot be counted until it finishes", repos),
		Retriable: true,
		Data: map[string]any{
			"reason": "reindex_in_flight", "repositories": repos,
			"retry_scope": "read_only", "delivery_unknown": false,
		},
	})
}

// maxReportedParked bounds the parked references a refusal lists.
const maxReportedParked = 20

// parkedReferences returns the references a re-index parked off any of
// nodes that still wait to be bound again, from every store the server's
// indexers write: the in-memory ledger, and on a miss the restub stash the
// edges carry, which also covers a re-index a restart interrupted.
func (s *Server) parkedReferences(nodes []*graph.Node) []indexer.ParkedReference {
	stores := []graph.Store{s.graph}
	for _, idx := range s.reindexIndexers() {
		stores = append(stores, idx.Graph())
	}
	seen := make(map[graph.Store]bool, len(stores))
	var out []indexer.ParkedReference
	for _, store := range stores {
		// Only a pointer store can key the ledger (indexer.ParkedReferences).
		if store == nil || reflect.TypeOf(store).Kind() != reflect.Pointer || seen[store] {
			continue
		}
		seen[store] = true
		var missed []*graph.Node
		for _, n := range nodes {
			parked := indexer.ParkedReferences(store, n.ID)
			if len(parked) == 0 {
				missed = append(missed, n)
			}
			out = append(out, parked...)
		}
		out = append(out, indexer.PersistedParkedReferencesOf(store, missed, s.multiIndexer.GoModulePath)...)
	}
	return out
}

func pendingRebindRefusal(parked []indexer.ParkedReference) *mcp.CallToolResult {
	sites := make([]map[string]any, 0, min(len(parked), maxReportedParked))
	for _, ref := range parked[:min(len(parked), maxReportedParked)] {
		sites = append(sites, map[string]any{"from_id": ref.FromID, "kind": string(ref.Kind), "file_path": ref.FilePath, "line": ref.Line})
	}
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeFileViewPending,
		Message:   fmt.Sprintf("%d reference(s) a re-index parked are not bound again yet; retry once resolution catches up", len(parked)),
		Retriable: true,
		Data: map[string]any{
			"reason": "references_pending_rebind", "parked_count": len(parked), "parked": sites,
			"retry_scope": "read_only", "delivery_unknown": false,
		},
	})
}
