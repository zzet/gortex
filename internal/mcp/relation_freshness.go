package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reach"
)

// relationFreshnessWait bounds how long a change tool waits for the edits in
// its relation scope before it answers with a label instead.
const relationFreshnessWait = 250 * time.Millisecond

// maxLabelledPendingFiles caps the pending_files list of a label;
// pending_file_count always carries the full count.
const maxLabelledPendingFiles = 16

// relationFreshness labels an answer read from graph relations while edits in
// its scope are still being published. The zero value is a fresh scope.
type relationFreshness struct {
	backgroundMissing bool   // this request could not obtain background admission
	projected         bool   // current request served an exact file-local projection
	storeBusy         bool   // selected store sections were unavailable
	publishing        bool   // a graph publication kept the walk waiting until its deadline
	catchingUp        bool   // the impact walk may cross relations a recent edit still owes
	crossRepoPending  bool   // cross-repository relations from startup or recovery have not published
	fileReason        string // an observed reason the request deferred a file projection
	scope             string
	state             string   // Empty is fresh internally; explicit responses may render fresh or unknown.
	files             []string // graph-keyed paths of the lagging in-scope edits, sorted
	waited            time.Duration
}

// relationWaitDeadline is when a change tool stops waiting for its relation
// scope: relationFreshnessWait from now, or an earlier wait_deadline. With
// require_fresh it is the request's own freshness deadline instead. The
// middleware has already refused a malformed or past wait_deadline, so one
// the handler cannot take passed after admission and ends the wait now.
func relationWaitDeadline(ctx context.Context, freshness requestFreshness) time.Time {
	now := time.Now()
	if freshness.err != nil {
		return now
	}
	if freshness.requireFresh {
		return freshness.effectiveDeadline(now, ctx)
	}
	deadline := now.Add(relationFreshnessWait)
	if freshness.hasDeadline && freshness.deadline.Before(deadline) {
		return freshness.deadline
	}
	return deadline
}

// awaitRelationFreshness waits until deadline for the edits in the relation
// scope of ids and files, then labels whatever in that scope is still pending
// or failed. A deadline already passed labels without waiting. Edits outside
// the scope are neither waited on nor reported.
func (s *Server) awaitRelationFreshness(ctx context.Context, ids, files []string, deadline time.Time) relationFreshness {
	return s.awaitScopedFreshness(ctx, "relations", ids, files, deadline)
}

// An unresolved impact seed already requires a pending partial. The default
// maximum wait is not a promise to delay that answer: keep the scoped label
// and still run the walk. An explicit freshness request retains its deadline.
func (s *Server) awaitImpactRelationFreshness(ctx context.Context, ids []string, freshness requestFreshness) relationFreshness {
	return s.awaitScopedFreshnessMode(ctx, "relations", ids, nil, relationWaitDeadline(ctx, freshness), !freshness.requireFresh)
}

// Relation verdicts and derived candidates share the existing scoped producer
// and wait loop; each caller retains its pre-walk evidence for the answer.
func (s *Server) awaitScopedFreshness(ctx context.Context, scope string, ids, files []string, deadline time.Time) relationFreshness {
	return s.awaitScopedFreshnessMode(ctx, scope, ids, files, deadline, false)
}

func (s *Server) awaitScopedFreshnessMode(ctx context.Context, scope string, ids, files []string, deadline time.Time, partialOnDeadline bool) relationFreshness {
	started := time.Now()
	label := s.freshnessFor(ctx, scope, ids, files)
	if label.state == "" || label.state == "failed" || !deadline.After(started) {
		label.waited = time.Since(started)
		return label
	}
	if partialOnDeadline && label.state == "pending" {
		if reader := s.readerFor(ctx); reader != nil {
			for _, id := range ids {
				if id = strings.TrimSpace(id); id != "" && reader.GetNode(id) == nil {
					label.waited = time.Since(started)
					return label
				}
			}
		}
	}
	const pollInterval = 25 * time.Millisecond
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		if hook := s.freshnessWaitHook; hook != nil {
			hook()
		}
		select {
		case <-ticker.C:
			// Optional impact reads may answer with the last observed pending
			// label. Do not start another scope walk once their budget expired.
			if partialOnDeadline && !time.Now().Before(deadline) {
				break
			}
			label = s.freshnessFor(ctx, scope, ids, files)
			if label.state != "" && label.state != "failed" {
				// An optional partial need not wait for a timer after its last
				// useful poll. Keep this observed label when another full poll
				// interval would reach or pass the absolute wait cap.
				if partialOnDeadline && !time.Now().Add(pollInterval).Before(deadline) {
					break
				}
				continue
			}
		case <-timer.C:
			if !partialOnDeadline {
				label = s.freshnessFor(ctx, scope, ids, files)
			}
		case <-ctx.Done():
		}
		label.waited = time.Since(started)
		return label
	}
}

// releaseDispatchSlot is a test seam for daemon.ReleaseMCPDispatchSlot.
var releaseDispatchSlot = daemon.ReleaseMCPDispatchSlot

// awaitConsumerFreshness labels freshness-budget expiry while preserving caller
// cancellation. No default wait or workspace-wide scope is introduced. The
// optional shared deadline bounds a whole candidate pass.
func (s *Server) awaitConsumerFreshness(ctx context.Context, req mcp.CallToolRequest, scope string, ids, files []string, deadline time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	freshness := takeRequestFreshness(&req)
	if !freshness.requireFresh || len(ids)+len(files) == 0 {
		return nil
	}
	// Derived verdicts cannot be certified by a weaker requested tier.
	if scope != "derived" && freshness.scope != "" {
		scope = freshness.scope
	}
	if deadline.IsZero() {
		deadline = freshness.effectiveDeadline(time.Now(), ctx)
	}
	// Give the dispatch slot back only for a real wait. What follows is the
	// consumer's walk, heavy work that belongs under the dispatch cap.
	if s.freshnessFor(ctx, scope, ids, files).state != "pending" || !deadline.After(time.Now()) {
		return ctx.Err()
	}
	releaseDispatchSlot(ctx)
	s.awaitScopedFreshness(ctx, scope, ids, files, deadline)
	return ctx.Err()
}

// laggingMutationReceipts returns the request's mutation receipts whose edit
// the graph has not published: still pending, or terminally failed.
func (s *Server) laggingMutationReceipts(ctx context.Context) []*mutationReceipt {
	var lagging []*mutationReceipt
	if paths, watched := s.canonicalTierPaths(ctx); watched {
		for path, tiers := range paths {
			if !tiers.Failed && !tiers.RelationsAt.IsZero() {
				continue
			}
			receipt := &mutationReceipt{path: path, generation: tiers.Generation}
			if tiers.Failed {
				receipt.completed = true
				receipt.result.Err = errors.New("file publication failed")
			}
			lagging = append(lagging, receipt)
		}
		return append(lagging, s.activeCommittedReconciles(ctx)...)
	}
	for _, receipt := range s.mutationReceiptsForRepos(ctx) {
		if outcome := receipt.outcome(true); outcome.Pending || outcome.Err != nil || !outcome.Reindexed {
			lagging = append(lagging, receipt)
		}
	}
	return lagging
}

type callChainFreshnessBoundary struct {
	root, prefix string
	names        []string
}

// Only use unresolved call edges from the actual scoped walk's root. The
// dropped targets are already captured by the walk, including on the fast
// path, so the pending scope needs no additional graph or filesystem read.
func (s *Server) recordCallChainFreshnessBoundary(ctx context.Context, seed string, sg *query.SubGraph) {
	facts, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if !ok || sg == nil || len(sg.Boundaries) == 0 || requestReadsCommittedTree(ctx) ||
		requestViewFromContext(ctx).readsOwnCheckout() {
		return
	}
	var names []string
	for _, boundary := range sg.Boundaries {
		if boundary.SeedID == seed && boundary.Direction == "callees" &&
			boundary.Reason == graph.BoundaryDynamicDispatch && boundary.EdgeKind == string(graph.EdgeCalls) &&
			simpleCallBoundaryName(boundary.Target) && !slices.Contains(names, boundary.Target) {
			names = append(names, boundary.Target)
		}
	}
	if len(names) == 0 {
		return
	}
	for _, node := range sg.Nodes {
		if node == nil || node.ID != seed {
			continue
		}
		root, prefix := "", node.RepoPrefix
		switch {
		case s.multiIndexer != nil && prefix != "":
			root, _ = s.multiIndexer.RepoRoot(prefix)
		case s.multiIndexer == nil && s.indexer != nil:
			root = s.indexer.RootPath()
		}
		facts.mu.Lock()
		facts.callChainBoundary = callChainFreshnessBoundary{root: root, prefix: prefix, names: names}
		facts.mu.Unlock()
		return
	}
}

func simpleCallBoundaryName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		if !isIdentByte(name[i]) || i == 0 && name[i] >= '0' && name[i] <= '9' {
			return false
		}
	}
	return true
}

// relationScope reports whether an edit to a file can change the relations
// of ids: the file defines one of them, holds an edge into one of them, is one
// of files (graph-keyed), or its current bytes name one of them as a whole
// identifier, which is how a call added by an edit the graph has not read yet
// shows up. An id that does not resolve contributes the file and name its
// spelling carries, so it narrows the scope instead of widening it. The file is
// named by absolute path or by graph path.
func (s *Server) relationScope(ctx context.Context, ids, files []string) func(path string) bool {
	scoped := make(map[string]bool, len(files)+len(ids))
	for _, file := range files {
		scoped[s.graphRelPath(ctx, file)] = true
	}
	var names []string
	reader := s.readerFor(ctx)
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		id = s.resolveSymbolID(ctx, id)
		node := reader.GetNode(id)
		if node == nil {
			if file := graph.IDFile(id); file != "" {
				scoped[s.graphRelPath(ctx, file)] = true
			}
			names = append(names, identifierName(id[strings.LastIndex(id, ":")+1:]))
			continue
		}
		scoped[node.FilePath] = true
		names = append(names, identifierName(node.Name))
		for _, edge := range reader.GetInEdges(id) {
			file := edge.FilePath
			if file == "" {
				file = graph.IDFile(edge.From)
			}
			if file != "" {
				scoped[file] = true
			}
		}
	}
	var boundary callChainFreshnessBoundary
	if facts, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts); ok {
		facts.mu.RLock()
		boundary = facts.callChainBoundary
		facts.mu.RUnlock()
	}
	named := make(map[string]bool)
	return func(path string) bool {
		rel := s.repoRelativeForRequest(ctx, path)
		if scoped[rel] {
			return true
		}
		hit, seen := named[path]
		if !seen && len(names) > 0 {
			absPath := path
			if !filepath.IsAbs(path) {
				// A graph path names a file of the checkout this request reads,
				// not one below the daemon's working directory. Without such a
				// file there are no pending bytes, and the graph has decided.
				resolved, err := s.resolveGraphPath(ctx, path)
				if err != nil {
					named[path] = false
					return false
				}
				absPath = resolved
			}
			data, err := readRegularFile(absPath)
			// Unknown pending bytes cannot establish that a new caller is unrelated.
			hit = err != nil || namesAnyIdentifier(data, names)
			if !hit && pathContainedIn(absPath, boundary.root) &&
				(s.multiIndexer == nil || boundary.prefix != "" && strings.HasPrefix(rel, boundary.prefix+"/")) {
				hit = namesAnyIdentifier(data, boundary.names)
			}
			named[path] = hit
		}
		return hit
	}
}

// identifierName is the last identifier of a possibly qualified name, the
// spelling a call site uses: Recv.Method is called as Method.
func identifierName(name string) string {
	return name[strings.LastIndex(name, ".")+1:]
}

// namesAnyIdentifier reports whether data holds one of names as a whole
// identifier rather than as part of a longer one.
func namesAnyIdentifier(data []byte, names []string) bool {
	for _, name := range names {
		if name == "" {
			continue
		}
		needle := []byte(name)
		for offset := 0; offset < len(data); {
			i := bytes.Index(data[offset:], needle)
			if i < 0 {
				break
			}
			start, end := offset+i, offset+i+len(needle)
			if (start == 0 || !isIdentByte(data[start-1])) && (end == len(data) || !isIdentByte(data[end])) {
				return true
			}
			offset = start + 1
		}
	}
	return false
}

// line is the relations line a text answer leads with.
func (f relationFreshness) line() string {
	scope := f.scope
	if scope == "" {
		scope = "relations"
	}
	return fmt.Sprintf("%s: %s (%d files)", scope, f.state, len(f.files))
}

// requireFreshError is the answer to a require_fresh call whose wait ended
// with relations in its scope still lagging. Every known blocker is named:
// the lagging files when there are any, a failed generation's recovery,
// cross-repository relations still unpublished from startup or recovery, a
// publication that held the walk, or relations recent edits still owe.
func (f relationFreshness) requireFreshError() *mcp.CallToolResult {
	message := fmt.Sprintf("require_fresh: %s after waiting %d ms",
		f.line(), f.waited.Milliseconds())
	if len(f.files) > 0 {
		message += ": " + strings.Join(f.files[:min(maxLabelledPendingFiles, len(f.files))], ", ")
	}
	if f.state == "failed" {
		message += "; " + mutationFreshnessRecoveryHint()
	}
	if f.crossRepoPending {
		message += "; waiting for cross-repository relations from startup or recovery"
	}
	if f.publishing {
		message += "; a graph publication held the impact walk's read until its deadline"
	}
	if f.catchingUp {
		message += "; relations of recent edits are still being resolved"
	}
	return mcp.NewToolResultError(message)
}

// publicationPending labels an answer whose impact walk a graph publication
// kept waiting at the topology gate or resolver mutex until the walk's
// deadline: the walk read nothing behind it, so the answer is a lower bound
// that is pending whatever its relation scope said, unless that failed.
func (f relationFreshness) publicationPending() relationFreshness {
	if f.state == "" || f.state == "fresh" {
		f.state = "pending"
	}
	f.publishing = true
	return f
}

// relationsPending labels an answer whose impact walk may cross relations a
// recent edit still owes (analysis.ImpactResult.Pending). The edit can lie
// outside the direct relation scope the label was taken for.
func (f relationFreshness) relationsPending() relationFreshness {
	if f.state == "" || f.state == "fresh" {
		f.state = "pending"
	}
	f.catchingUp = true
	return f
}

// withFreshImpactWalks makes a require_fresh request's impact walks wait for
// relations recent edits still owe. The returned function turns an answer that
// was read without them into a refusal, unless the call may have had effects.
func withFreshImpactWalks(ctx context.Context, tool string, req mcp.CallToolRequest, freshness requestFreshness) (context.Context, func(*mcp.CallToolResult, error) *mcp.CallToolResult) {
	if !freshness.requireFresh {
		return ctx, func(res *mcp.CallToolResult, _ error) *mcp.CallToolResult { return res }
	}
	started := time.Now()
	ctx, parked := reach.WithParkedWait(ctx, freshness.effectiveDeadline(started, ctx))
	return ctx, func(res *mcp.CallToolResult, err error) *mcp.CallToolResult {
		if err != nil || res == nil || res.IsError || !parked() || !impactRefusalIsSafe(tool, req) {
			return res
		}
		label := relationFreshness{scope: "relations", waited: time.Since(started)}
		return label.relationsPending().requireFreshError()
	}
}

// impactRefusalIsSafe is lateExactnessRefusalIsSafe for the impact walk, which
// also knows the read-only shapes of the two conditional writers that walk.
func impactRefusalIsSafe(tool string, req mcp.CallToolRequest) bool {
	switch tool {
	case "analyze":
		return req.GetString("kind", "") == "impact"
	case "change_contract":
		return !req.GetBool("ack", false)
	}
	return lateExactnessRefusalIsSafe(tool)
}

// impactWalkContext bounds the coordination waits of the impact walk by the
// caller's wait_deadline. Without it a publication holding the topology gate
// keeps the call waiting for the walk's own budget, well past the deadline the
// caller asked to be answered by. A free gate admits even past the deadline,
// so the answer only changes while a publication is in flight.
func impactWalkContext(ctx context.Context, freshness requestFreshness) context.Context {
	if freshness.err != nil || !freshness.hasDeadline {
		return ctx
	}
	return reach.WithCoordinationDeadline(ctx, freshness.deadline)
}

// merge folds the label of another scope the same answer read into f: the
// files of both, failed over pending, and the time spent waiting on each.
func (f relationFreshness) merge(other relationFreshness) relationFreshness {
	if f.scope == "" {
		f.scope = other.scope
	}
	f.waited += other.waited
	f.crossRepoPending = f.crossRepoPending || other.crossRepoPending
	if other.state == "" {
		return f
	}
	if f.state != "failed" {
		f.state = other.state
	}
	seen := make(map[string]bool, len(f.files))
	for _, file := range f.files {
		seen[file] = true
	}
	for _, file := range other.files {
		if !seen[file] {
			f.files = append(f.files, file)
		}
	}
	sort.Strings(f.files)
	return f
}

// labelRelations keeps the pre-walk gaps as evidence even if they completed
// during the read, and also includes edits admitted while the walk ran.
func (s *Server) labelRelations(ctx context.Context, gaps []*mutationReceipt, ids, files []string) relationFreshness {
	return s.freshnessFor(ctx, "relations", ids, files, gaps)
}

// labelled is payload with the label's fields merged in, a struct payload
// being re-read as its JSON object first. A fresh scope returns payload
// unchanged.
func (f relationFreshness) labelled(payload any) any {
	if f.state == "" && !f.projected {
		return payload
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return payload
	}
	var fields map[string]any
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return payload
	}
	f.apply(fields)
	return fields
}

// provisionalSite is a line of a file whose edit the graph has not published
// that names a symbol as a whole identifier: a reference the graph cannot show
// yet, reported so a mutator neither misses it nor rewrites it. Line is 0 for
// the symbol's own file, which is provisional as a whole.
type provisionalSite struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// provisionalSites scans the files of gaps for lines naming node, leaving out
// the lines where g already holds a reference to it. When the node's own file
// is among them it is one site without a line: until that edit publishes, the
// graph's span of the node may not hold, and a line that names the node there
// may be a new caller or the definition itself.
func (s *Server) provisionalSites(ctx context.Context, g graph.Reader, gaps []*mutationReceipt, node *graph.Node) []provisionalSite {
	names := []string{identifierName(node.Name)}
	known := make(map[string]bool)
	for _, e := range g.GetInEdges(node.ID) {
		if caller := g.GetNode(e.From); caller != nil && graph.IsSymbolUse(e.Kind) {
			known[fmt.Sprintf("%s:%d", caller.FilePath, e.Line)] = true
		}
	}
	seen := make(map[string]bool)
	var sites []provisionalSite
	for _, receipt := range gaps {
		file := s.repoRelativeForRequest(ctx, receipt.path)
		if seen[file] {
			continue
		}
		seen[file] = true
		if file == node.FilePath {
			sites = append(sites, provisionalSite{File: file})
			continue
		}
		data, err := readRegularFile(receipt.path)
		if err != nil || !namesAnyIdentifier(data, names) {
			continue
		}
		for i, line := range strings.Split(string(data), "\n") {
			if namesAnyIdentifier([]byte(line), names) && !known[fmt.Sprintf("%s:%d", file, i+1)] {
				sites = append(sites, provisionalSite{File: file, Line: i + 1, Text: strings.TrimSpace(line)})
			}
		}
	}
	sort.Slice(sites, func(i, j int) bool {
		if sites[i].File != sites[j].File {
			return sites[i].File < sites[j].File
		}
		return sites[i].Line < sites[j].Line
	})
	return sites
}
