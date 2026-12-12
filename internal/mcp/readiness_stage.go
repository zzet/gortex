package mcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
)

// The searchable warmup stage.
//
// A cold daemon start commits every symbol row, the name indexes and the
// search index at the end of the coordinated bulk load, well before the
// resolver has resolved references. In that window a call that needs only
// symbols, files or source is already complete, while a call that follows
// calls or references is not. The stage tells the two apart instead of
// decorating both with the same partial-results envelope:
//
//   - none and node tools answer without a `warming` block and carry
//     readiness:"searchable";
//   - mixed tools keep the `warming` block and add complete:false and the
//     sections still pending;
//   - edge tools are refused with the retryable resolving code.
//
// The stage starts when warmup calls MarkSearchable at its commit point and
// ends when the daemon publishes ready. It is never entered, and it is left,
// while the store reports its query indexes unavailable, after a terminal
// warmup_incomplete, and after EndSearchableStage. Before it, every tool keeps
// the partial-results envelope it has always had.

// ReadinessStage is the daemon-wide answer stage AdmissionStage reports.
type ReadinessStage string

const (
	// ReadinessWarming: warmup is running and no stage commit holds; graph
	// tools answer partial results with the warming envelope.
	ReadinessWarming ReadinessStage = "warming"
	// ReadinessSearchable: symbol rows and the search index are complete;
	// references are still being resolved.
	ReadinessSearchable ReadinessStage = "searchable"
	// ReadinessReady: references are resolved and the graph is queryable,
	// or no warmup pipeline is wired (an embedded server).
	ReadinessReady ReadinessStage = "ready"
	// ReadinessEnriched: the startup enrichment passes finished as well.
	ReadinessEnriched ReadinessStage = "enriched"
)

// serverInstructionsSearchable is the index status the live instructions
// report while the daemon is in the searchable stage.
const serverInstructionsSearchable = "searchable — symbol, file and source reads answer in full; " +
	"tools that follow calls or references return resolving (retryable) until ready"

// MarkSearchable records the searchable commit, elapsed after warmup started.
// Only the first call counts; it reports whether this call was that one. The
// commit is kept on the readiness broadcaster rather than in its last-known
// payload, which every publish replaces.
func (s *Server) MarkSearchable(elapsed time.Duration) bool {
	if s == nil || s.readinessBroadcaster == nil {
		return false
	}
	n := elapsed.Nanoseconds()
	if n <= 0 {
		n = 1
	}
	return s.readinessBroadcaster.searchableNanos.CompareAndSwap(0, n)
}

// EndSearchableStage closes the stage for good: warmup stopped short of ready
// for a reason no later phase reports, so a resolving answer would never stop
// being retried. Edge tools return to the partial-results envelope.
func (s *Server) EndSearchableStage() {
	if s == nil || s.readinessBroadcaster == nil {
		return
	}
	s.readinessBroadcaster.searchableEnded.Store(true)
}

// SearchableSeconds is the searchable commit's time after warmup started, in
// seconds to the millisecond and never below one millisecond once marked;
// zero when the stage was never committed.
func (s *Server) SearchableSeconds() float64 {
	if s == nil || s.readinessBroadcaster == nil {
		return 0
	}
	return searchableSecondsOf(s.readinessBroadcaster.searchableNanos.Load())
}

func searchableSecondsOf(nanos int64) float64 {
	if nanos <= 0 {
		return 0
	}
	return math.Max(math.Round(float64(nanos)/1e6)/1e3, 0.001)
}

// searchableCommitted reports a commit that has not been ended.
func (b *readinessBroadcaster) searchableCommitted() bool {
	return b != nil && b.searchableNanos.Load() > 0 && !b.searchableEnded.Load()
}

// stampSearchable adds the searchable fields to a readiness payload published
// before ready, and drops them from one published at or after ready.
func (b *readinessBroadcaster) stampSearchable(payload map[string]any, ready bool) {
	if ready || !b.searchableCommitted() {
		delete(payload, "searchable")
		delete(payload, "searchable_seconds")
		return
	}
	payload["searchable"] = true
	payload["searchable_seconds"] = searchableSecondsOf(b.searchableNanos.Load())
}

// AdmissionStage is the one stage predicate: the warmup fast path, the live
// instructions and the per-repository stage all read it.
func (s *Server) AdmissionStage() ReadinessStage {
	if s == nil || s.readinessBroadcaster == nil {
		return ReadinessReady
	}
	return s.stageFor(s.warmupSnapshot())
}

func (s *Server) stageFor(w warmupState) ReadinessStage {
	switch {
	case !w.known:
		return ReadinessReady
	case w.ready && w.enriched:
		return ReadinessEnriched
	case w.ready:
		return ReadinessReady
	case w.incomplete:
		return ReadinessWarming
	case s.readinessBroadcaster.searchableCommitted() && !s.BulkQueryIndexesUnavailable():
		// Re-checked on every call, so no reader sees searchable while a
		// repair has the query indexes down.
		return ReadinessSearchable
	}
	return ReadinessWarming
}

// RepoStage is a repository's stage beside its load state: empty unless the
// repository is registered; resolved once ready (the daemon-wide resolved
// flag) is set; searchable while the daemon is in the stage and warmup stamped
// this repository; registered otherwise. A repository tracked after ready
// resolves its references inside its own track call, so it reads resolved
// from registration on.
func (s *Server) RepoStage(rec indexer.RepoLoad, ready bool) string {
	if !rec.State.Ready() || rec.ErrorCode == string(ErrCodePrefixCollision) {
		return ""
	}
	if ready {
		return daemon.RepoStageResolved
	}
	if !rec.SearchableSince().IsZero() && s.AdmissionStage() == ReadinessSearchable {
		return daemon.RepoStageSearchable
	}
	return daemon.RepoStageRegistered
}

// repoStageForEvent derives the stage a repo_state event carries from the
// broadcaster's own view of ready.
func (s *Server) repoStageForEvent(rec indexer.RepoLoad) string {
	w := s.warmupSnapshot()
	return s.RepoStage(rec, w.ready || !w.known)
}

// indexStatusLabel is the index status line of the live instructions.
func (s *Server) indexStatusLabel(ready bool) string {
	switch {
	case ready:
		return "ready"
	case s.AdmissionStage() == ReadinessSearchable:
		return serverInstructionsSearchable
	}
	return "warming up — results may be partial until ready"
}

// withSearchableSeconds adds searchable_seconds to an index_health payload
// once the stage was committed. The payload may be a cached map, so it is
// copied rather than written.
func (s *Server) withSearchableSeconds(payload map[string]any) map[string]any {
	secs := s.SearchableSeconds()
	if payload == nil || secs == 0 {
		return payload
	}
	out := maps.Clone(payload)
	out["searchable_seconds"] = secs
	return out
}

// resolvingRefusal answers an edge tool in the searchable stage before any
// view or scope is resolved for it, the same place the bulk-load refusal
// answers. Facade calls are looked up by the operation they lower to.
func (s *Server) resolvingRefusal(req mcp.CallToolRequest) *mcp.CallToolResult {
	if s == nil || s.readinessBroadcaster == nil || warmupExemptTools[req.Params.Name] {
		return nil
	}
	w := s.warmupSnapshot()
	if !w.warming() || s.stageFor(w) != ReadinessSearchable {
		return nil
	}
	name := s.LegacyToolForCall(req.Params.Name, req.GetArguments())
	if need, _ := toolGraphNeed(name); need != graphNeedEdge {
		return nil
	}
	return resolvingResult(w, name)
}

func resolvingResult(w warmupState, tool string) *mcp.CallToolResult {
	return newStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeResolving,
		Retriable: true,
		Message: fmt.Sprintf("%s follows calls or references, which the daemon is still resolving after a restart "+
			"(phase %q, %d%%). Retry in this session once it is ready; no reconnect is needed. "+
			"Symbol, file and source reads answer in full now.", tool, w.phase, w.percent),
		Data: map[string]any{
			"phase":     w.phase,
			"percent":   w.percent,
			"readiness": string(ReadinessSearchable),
			"retryable": true,
			"tool":      tool,
		},
	}, true)
}

// warmupGate is how one admitted call's result is decorated.
type warmupGate struct {
	// env is the warming envelope; warming says whether to merge it.
	env     warmupEnvelope
	warming bool
	// searchable marks a call answered in the searchable stage.
	searchable bool
	// pending lists a mixed tool's partial sections.
	pending []string
}

// warmupGateFor extends checkWarmupFastPath with the searchable stage. An
// edge tool reaching it in the stage was admitted just before the stage began
// (resolvingRefusal runs first), so it keeps the partial-results envelope.
func (s *Server) warmupGateFor(toolName, legacyName string) warmupGate {
	env, warming := s.checkWarmupFastPath(toolName)
	if !warming {
		return warmupGate{}
	}
	gate := warmupGate{env: env, warming: true}
	if s.AdmissionStage() != ReadinessSearchable {
		return gate
	}
	name := legacyName
	if name == "" {
		name = toolName
	}
	switch need, _ := toolGraphNeed(name); need {
	case graphNeedNone, graphNeedNode:
		return warmupGate{searchable: true}
	case graphNeedMixed:
		gate.searchable = true
		gate.pending = toolPendingSections[name]
	}
	return gate
}

// decorate applies the gate to a handler's result.
func (g warmupGate) decorate(res *mcp.CallToolResult) *mcp.CallToolResult {
	if g.warming {
		res = decorateResultWithWarming(res, g.env)
		if g.searchable {
			res = markResultPending(res, g.pending)
		}
		return res
	}
	if g.searchable {
		return markResultSearchable(res)
	}
	return res
}

// markResultSearchable stamps a complete answer given in the searchable stage:
// a top-level readiness key on a JSON object, or the _meta envelope for any
// other payload, which is left as it is.
func markResultSearchable(res *mcp.CallToolResult) *mcp.CallToolResult {
	if res == nil {
		return res
	}
	if text, ok := singleTextContent(res); ok {
		var obj map[string]any
		if json.Unmarshal([]byte(text), &obj) == nil && obj != nil {
			if _, exists := obj["readiness"]; !exists {
				obj["readiness"] = string(ReadinessSearchable)
				if body, err := json.Marshal(obj); err == nil {
					return rebuildTextResult(res, string(body))
				}
			}
			return res
		}
	}
	return mergeResultMeta(res, map[string]any{"readiness": string(ReadinessSearchable)})
}

// markResultPending adds complete:false, the pending sections and the stage to
// a mixed tool's result. decorateResultWithWarming has already made the text a
// JSON object.
func markResultPending(res *mcp.CallToolResult, pending []string) *mcp.CallToolResult {
	text, ok := singleTextContent(res)
	if !ok {
		return res
	}
	var obj map[string]any
	if json.Unmarshal([]byte(text), &obj) != nil || obj == nil {
		return res
	}
	obj["complete"] = false
	if _, exists := obj["pending"]; !exists && len(pending) > 0 {
		obj["pending"] = pending
	}
	if _, exists := obj["readiness"]; !exists {
		obj["readiness"] = string(ReadinessSearchable)
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return res
	}
	return rebuildTextResult(res, string(body))
}
