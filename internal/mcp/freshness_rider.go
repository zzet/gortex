package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

// freshnessRiderFor returns a small structured freshness block for a
// file-reading tool whose target file has changed on disk since it was
// indexed — so an agent reading a just-edited file sees, inline, that the
// graph view may lag the working tree. It returns nil (no rider, zero
// extra tokens) for the overwhelmingly common fresh case, for non-file
// tools, and in multi-repo mode (where the legacy single-indexer's
// staleness signal is all-noise — per-repo watchers own freshness there).
//
// The check is O(1): one map lookup + one stat on the single file the
// tool targets, only for the handful of read/source tools.
func (s *Server) freshnessRiderFor(toolName string, req mcp.CallToolRequest) map[string]any {
	if s.indexer == nil && s.multiIndexer == nil {
		return nil
	}
	if os.Getenv("GORTEX_NO_FRESHNESS_RIDER") == "1" {
		return nil
	}
	raw := targetRepoFileRaw(toolName, req)
	if raw == "" {
		return nil
	}
	// Route the target to its OWNING indexer. In multi-repo mode this is the
	// per-repo sub-indexer that tracks the file's own mtimes / SHA — so the
	// staleness signal is reclaimed in the flagship deployment instead of
	// being suppressed wholesale. In single-repo mode it is the lone indexer.
	owner, repoRel := s.indexerForRel(raw)
	if owner == nil || repoRel == "" {
		return nil
	}
	state := owner.TrackedFileState(repoRel)
	mismatch := s.detectWorktreeMismatch()

	// Extractor-version staleness: which languages' extractors this binary
	// bumped since the OWNING repo was indexed. Fetched alongside the index
	// state so a graph indexed by an older extractor is flagged even when the
	// touched file's content is unchanged — per-language, so the advisory
	// names the exact languages to reindex rather than implying a full rebuild.
	var indexState graph.RepoIndexState
	var haveState bool
	// Extractor-version staleness, narrowed to THIS file's language. The
	// advisory rides on a per-file response, so a language the file is not
	// written in is noise the reader cannot act on: the reindex it asks
	// for would not touch the file in hand. Narrowing also keeps the
	// banner off repositories that hold no file of the stale language at
	// all — the comparison is against the baseline version every language
	// implicitly carries, so a bumped language is "behind" in every
	// repository indexed by an older binary, Go-only ones included.
	var staleLangs []string
	if r, ok := graph.Store(s.graph).(graph.RepoIndexStateReader); ok {
		if st, found, _ := r.GetRepoIndexState(owner.RepoPrefix()); found {
			indexState, haveState = st, true
			staleLangs = owner.StaleExtractorLangsForFile(repoRel, st.ExtractorVersions)
		}
	}

	// Whole-index "frozen" banner: when the file watcher is degraded (inotify
	// or FD exhaustion) the graph may silently lag every live edit, not just
	// this file — a condition distinct from per-file staleness. Surface it even
	// when the targeted file itself looks fresh.
	frozen := s.watchDegradedReason()

	if state == indexer.FileFresh && !mismatch && len(staleLangs) == 0 && frozen == "" {
		return nil
	}
	out := map[string]any{"file": repoRel}
	if frozen != "" {
		out["index_frozen"] = true
		out["index_frozen_hint"] = frozen
	}
	if p := owner.RepoPrefix(); p != "" {
		out["repo"] = p
	}
	switch state {
	case indexer.FileStale:
		out["stale"] = true
		out["hint"] = "this file changed on disk since it was last indexed; the graph view may lag the working tree"
		if haveState {
			if indexState.IndexedSHA != "" {
				out["indexed_sha"] = shortFreshSHA(indexState.IndexedSHA)
			}
			if indexState.Dirty {
				out["working_tree_dirty_at_index"] = true
			}
		}
	case indexer.FileMissing:
		out["missing"] = true
		out["hint"] = "this file is recorded in the graph but no longer exists on disk; it was deleted or moved since indexing"
	}
	if len(staleLangs) > 0 {
		out["extractor_stale_langs"] = staleLangs
		out["extractor_stale_hint"] = "this file's language extractor was upgraded since indexing; reindex to pick up the newer extraction (gortex index .)"
	}
	if mismatch {
		out["worktree_mismatch"] = true
		out["worktree_hint"] = "the working directory is a linked git worktree the indexed graph does not cover — results reflect another checkout"
	}
	return out
}

// watchDegradedReason returns the file watcher's degraded reason (inotify / FD
// exhaustion) when the index may be silently frozen, or "" when watching is
// healthy or unavailable. Read through an interface assertion so the rider
// stays decoupled from the concrete *indexer.Watcher behind the server's
// watcher field.
func (s *Server) watchDegradedReason() string {
	watcher := s.currentWatcher()
	if watcher == nil {
		return ""
	}
	if dr, ok := watcher.(interface{ DegradedReason() string }); ok {
		return dr.DegradedReason()
	}
	return ""
}

// indexerForRel routes a graph file path (as it appears in tool output or
// requests — repo-prefixed in multi-repo mode) to the per-repo indexer that
// owns it, returning that indexer and the repo-relative subpath its mtime keys
// use. In single-repo mode it returns the lone indexer with the configured
// prefix stripped. Returns (nil, "") when the path maps to no tracked repo.
func (s *Server) indexerForRel(graphPath string) (*indexer.Indexer, string) {
	graphPath = filepath.ToSlash(graphPath)
	if s.multiIndexer == nil {
		if s.indexer == nil {
			return nil, ""
		}
		rel := graphPath
		if p := s.indexer.RepoPrefix(); p != "" {
			rel = strings.TrimPrefix(rel, p+"/")
		}
		return s.indexer, rel
	}
	abs := s.multiIndexer.ResolveFilePath(graphPath)
	if abs == "" {
		return nil, ""
	}
	owner, prefix := s.multiIndexer.IndexerForFile(abs)
	if owner == nil {
		return nil, ""
	}
	return owner, strings.TrimPrefix(graphPath, prefix+"/")
}

// pathIndexability answers, for a file the graph holds no nodes for, whether
// the walk would ever hold it — "excluded by design" versus "not indexed yet".
//
// indexerForRel fails closed on a bare unprefixed path more than one repo
// could own (two JS repos each holding node_modules/react/index.js), which is
// the shape the PreToolUse hook sends. So a nil owner falls through to a vote,
// taken only on unanimity — a split answer leaves enforcement on.
func (s *Server) pathIndexability(graphPath string) fileNotIndexedState {
	if idx, rel := s.indexerForRel(graphPath); idx != nil {
		skip, answered := idx.PathIndexability(rel)
		if !answered {
			return fileNotIndexedState{}
		}
		return skipState(skip)
	}
	if s.multiIndexer == nil {
		return fileNotIndexedState{}
	}
	rel := filepath.ToSlash(graphPath)
	if prefix, stripped, ok := s.splitRepoPrefix(rel); ok {
		// The path names its own corpus, so one repo owns it. A vote would ask
		// the others about a path spelled for this one, which they answer for
		// a file of their own whenever the spelling collides.
		idx := s.multiIndexer.GetIndexer(prefix)
		if idx == nil {
			return fileNotIndexedState{}
		}
		skip, answered := idx.PathIndexability(stripped)
		if !answered {
			return fileNotIndexedState{}
		}
		return skipState(skip)
	}
	votes := make([]pathSkipVote, 0, 4)
	for _, prefix := range s.multiIndexer.RepoPrefixes() {
		idx := s.multiIndexer.GetIndexer(prefix)
		if idx == nil {
			continue
		}
		skip, answered := idx.PathIndexability(rel)
		votes = append(votes, pathSkipVote{Skip: skip, Answered: answered})
	}
	agreed, ok := unanimousPathSkip(votes)
	if !ok {
		return fileNotIndexedState{}
	}
	return skipState(agreed)
}

// splitRepoPrefix separates a graph path that names its corpus into that repo
// prefix and the path relative to the repo's root. Longest match wins, so a
// repo nested under another resolves to the inner one.
func (s *Server) splitRepoPrefix(graphPath string) (prefix, rel string, ok bool) {
	for _, p := range s.multiIndexer.RepoPrefixes() {
		if p == "" || len(p) <= len(prefix) {
			continue
		}
		if rest, found := strings.CutPrefix(graphPath, p+"/"); found {
			prefix, rel, ok = p, rest, true
		}
	}
	return prefix, rel, ok
}

// pathSkipVote is one repo's answer; Answered is false when it could not
// answer at all.
type pathSkipVote struct {
	Skip     indexer.PathSkip
	Answered bool
}

// unanimousPathSkip takes the verdict only when every repo that could answer
// agreed. Abstentions are dropped: an un-rooted repo returns the zero PathSkip,
// bit-identical to "indexable", so counting it let one silent repo disagree
// with every repo that looked. ok is false on no answers or a conflict.
func unanimousPathSkip(votes []pathSkipVote) (indexer.PathSkip, bool) {
	var agreed *indexer.PathSkip
	for _, v := range votes {
		if !v.Answered {
			continue
		}
		if agreed == nil {
			skip := v.Skip
			agreed = &skip
			continue
		}
		if *agreed != v.Skip {
			return indexer.PathSkip{}, false
		}
	}
	if agreed == nil {
		return indexer.PathSkip{}, false
	}
	return *agreed, true
}

func skipState(skip indexer.PathSkip) fileNotIndexedState {
	return fileNotIndexedState{Unindexable: skip.Skipped, Excluded: skip.ByRule}
}

// detectWorktreeMismatch reports (once per server, cached) whether the
// current working directory is a linked git worktree that the indexed graph
// does not cover — i.e. the agent is working in a worktree but the graph
// reflects a different checkout, so its results may not match the files on
// disk. Single-repo only; multi-repo routing owns its own worktree scoping.
func (s *Server) detectWorktreeMismatch() bool {
	s.worktreeMismatchOnce.Do(func() {
		if s.indexer == nil || s.multiIndexer != nil {
			return
		}
		cwd, err := os.Getwd()
		if err != nil || cwd == "" {
			return
		}
		if !indexer.ResolveWorktree(cwd).IsWorktree {
			return // not a linked worktree — nothing to warn about
		}
		root := s.indexer.RootPath()
		if root == "" {
			return
		}
		// The cwd is a linked worktree. If the indexed root does not contain
		// it, the graph reflects another checkout.
		cwdResolved, _ := filepath.EvalSymlinks(cwd)
		rootResolved, _ := filepath.EvalSymlinks(root)
		if cwdResolved == "" {
			cwdResolved = cwd
		}
		if rootResolved == "" {
			rootResolved = root
		}
		if !pathWithin(cwdResolved, rootResolved) {
			s.worktreeMismatch = true
		}
	})
	return s.worktreeMismatch
}

// pathWithin reports whether child is equal to or nested under parent, on a
// slash-segment boundary (so /a/bc is not "within" /a/b).
func pathWithin(child, parent string) bool {
	child = filepath.Clean(child)
	parent = filepath.Clean(parent)
	if child == parent {
		return true
	}
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}

// targetRepoFileRaw extracts the single file a read tool targets, verbatim
// (no prefix stripping) so the caller can route it to its owning repo. Returns
// "" for tools that are not file-scoped.
func targetRepoFileRaw(toolName string, req mcp.CallToolRequest) string {
	var raw string
	switch toolName {
	case "read_file", "get_file_summary", "get_editing_context":
		raw = req.GetString("path", "")
	case "get_symbol_source", "get_symbol", "get_cfg":
		id := req.GetString("id", "")
		if i := strings.Index(id, "::"); i >= 0 {
			raw = id[:i]
		}
	default:
		return ""
	}
	if raw == "" {
		return ""
	}
	return filepath.ToSlash(raw)
}

// targetRepoRelFile extracts the repo-relative path of the single file a
// read tool targets, or "" when the tool is not file-scoped. A leading
// repo prefix is stripped so the result matches the indexer's mtime keys;
// a path that does not match is simply reported not-stale (an unknown key
// reads as fresh), so imperfect normalization is safe.
func targetRepoRelFile(toolName string, req mcp.CallToolRequest, prefix string) string {
	raw := targetRepoFileRaw(toolName, req)
	if raw == "" {
		return ""
	}
	if prefix != "" {
		raw = strings.TrimPrefix(raw, prefix+"/")
	}
	return raw
}

// isFreshnessListTool reports whether a tool returns a list of graph hits
// whose underlying files should be swept for on-disk drift / deletion.
func isFreshnessListTool(name string) bool {
	switch name {
	case "search_symbols", "find_usages", "smart_context", "get_callers":
		return true
	}
	return false
}

// freshnessPathKeys are the JSON keys whose string value names a file across
// the list-shaped tool results (search_symbols / find_usages / smart_context /
// get_callers).
var freshnessPathKeys = map[string]bool{
	"file": true, "file_path": true, "path": true, "filePath": true,
}

// maxFreshnessSweep bounds how many distinct files one list result is swept
// for, so a pathological response can't turn the rider into a hot loop.
const maxFreshnessSweep = 256

// decorateListResultWithFreshness sweeps the file paths a list result
// references and attaches a `freshness` block naming the hits that are stale
// or missing on disk — each carrying its owning repo prefix plus (for stale)
// the indexed SHA / dirty provenance, so the signal is per-repo rather than a
// flat workspace banner. Only JSON-object payloads are touched; GCX / TOON /
// array wire formats the caller opted into pass through unchanged, and a clean
// sweep adds nothing.
func (s *Server) decorateListResultWithFreshness(res *mcp.CallToolResult) *mcp.CallToolResult {
	if res == nil || (s.indexer == nil && s.multiIndexer == nil) {
		return res
	}
	if os.Getenv("GORTEX_NO_FRESHNESS_RIDER") == "1" {
		return res
	}
	text, ok := singleTextContent(res)
	if !ok || text == "" {
		return res
	}
	var asObj map[string]any
	if json.Unmarshal([]byte(text), &asObj) != nil {
		return res // GCX / TOON / array — not a JSON object
	}
	if _, exists := asObj["freshness"]; exists {
		return res
	}

	var staleFiles, missingFiles []map[string]any
	for _, p := range collectGraphFilePaths(asObj) {
		owner, repoRel := s.indexerForRel(p)
		if owner == nil || repoRel == "" {
			continue
		}
		switch owner.TrackedFileState(repoRel) {
		case indexer.FileStale:
			staleFiles = append(staleFiles, s.freshFileProvenance(owner, repoRel, true))
		case indexer.FileMissing:
			missingFiles = append(missingFiles, s.freshFileProvenance(owner, repoRel, false))
		}
	}
	if len(staleFiles) == 0 && len(missingFiles) == 0 {
		return res
	}
	rider := map[string]any{}
	if len(staleFiles) > 0 {
		rider["stale_files"] = staleFiles
		rider["stale_hint"] = "some result files changed on disk since indexing; re-read them before acting on the graph view"
	}
	if len(missingFiles) > 0 {
		rider["missing_files"] = missingFiles
		rider["missing_hint"] = "some result files are recorded in the graph but no longer on disk; they were deleted or moved since indexing"
	}
	asObj["freshness"] = rider
	body, err := json.Marshal(asObj)
	if err != nil {
		return res
	}
	return rebuildTextResult(res, string(body))
}

// freshFileProvenance builds one stale/missing entry: the repo-relative file,
// its owning repo prefix, and — when withSHA — the repo's indexed SHA and
// working-tree-dirty flag. This per-repo provenance is the multi-repo upgrade
// over a single flat staleness banner.
func (s *Server) freshFileProvenance(owner *indexer.Indexer, repoRel string, withSHA bool) map[string]any {
	entry := map[string]any{"file": repoRel}
	if p := owner.RepoPrefix(); p != "" {
		entry["repo"] = p
	}
	if withSHA {
		if r, ok := graph.Store(s.graph).(graph.RepoIndexStateReader); ok {
			if st, found, _ := r.GetRepoIndexState(owner.RepoPrefix()); found {
				if st.IndexedSHA != "" {
					entry["indexed_sha"] = shortFreshSHA(st.IndexedSHA)
				}
				if st.Dirty {
					entry["working_tree_dirty_at_index"] = true
				}
			}
		}
	}
	return entry
}

// collectGraphFilePaths walks a decoded list result and gathers the distinct
// graph-relative file paths referenced under the common path keys, bounded by
// maxFreshnessSweep. Absolute paths and directory values are skipped /
// harmless — they resolve to no tracked file.
func collectGraphFilePaths(v any) []string {
	var out []string
	seen := make(map[string]bool)
	var walk func(any)
	walk = func(node any) {
		if len(out) >= maxFreshnessSweep {
			return
		}
		switch t := node.(type) {
		case map[string]any:
			for k, val := range t {
				if sv, ok := val.(string); ok {
					if freshnessPathKeys[k] && sv != "" && !filepath.IsAbs(sv) && !seen[sv] {
						seen[sv] = true
						out = append(out, sv)
					}
					continue
				}
				walk(val)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	return out
}

// decorateResultWithFreshness attaches the freshness rider under the
// "freshness" key for JSON objects and uses the shared line renderer for
// compact formats. An absent rider leaves the response byte-identical.
func decorateResultWithFreshness(res *mcp.CallToolResult, rider map[string]any) *mcp.CallToolResult {
	if len(rider) == 0 {
		return res
	}
	if res != nil && res.IsError {
		res = mergeFreshnessResultMeta(res, rider)
		if len(res.Content) != 1 || res.StructuredContent != nil {
			return res
		}
	}
	text, ok := singleTextContent(res)
	if !ok || text == "" {
		return res
	}
	var asObj map[string]any
	if json.Unmarshal([]byte(text), &asObj) != nil {
		return renderFreshnessLine(res, rider)
	}
	if asObj == nil {
		return res
	}
	// The initial JSON budget or a field filter may already have removed the text.
	if asObj["content"] == nil || asObj[budgetTruncatedKey] == true {
		delete(rider, "content_freshness")
	}
	// Completeness is a top-level sibling of the freshness block in this
	// body, so a rider claiming fresh must be reconciled against it here,
	// where the body is already parsed, rather than against the rider alone.
	bodyIncomplete := false
	if complete, ok := asObj["complete"].(bool); ok && !complete {
		bodyIncomplete = true
	}
	if existing, ok := asObj["freshness"].(map[string]any); ok {
		for key, value := range rider {
			existing[key] = value
		}
		if bodyIncomplete {
			if fresh, ok := existing["fresh"].(bool); ok && fresh {
				existing["complete"] = false
			}
		}
		reconcileFreshnessConsistency(existing)
	} else {
		if bodyIncomplete {
			if fresh, ok := rider["fresh"].(bool); ok && fresh {
				rider["complete"] = false
			}
		}
		reconcileFreshnessConsistency(rider)
		asObj["freshness"] = rider
	}
	body, err := json.Marshal(asObj)
	if err != nil {
		return res
	}
	return rebuildTextResult(res, string(body))
}

// reconcileFreshnessConsistency guarantees that an incomplete answer
// (complete: false) never simultaneously claims fresh: true. When the route
// wait succeeded but the tier answer itself is still pending/failed/incomplete,
// fresh is downgraded to false and fresh_reason names the cause unless a more
// specific reason is already set.
func reconcileFreshnessConsistency(fields map[string]any) {
	if len(fields) == 0 {
		return
	}
	// Only an actual incomplete tier verdict flips the claim: a bare
	// graph_freshness on a file/text rider must never downgrade a
	// source-only fresh:true (an exact file read can be fresh over a
	// pending graph by design). Tier verdicts carry complete:false.
	complete, hasComplete := fields["complete"].(bool)
	if !hasComplete || complete {
		return
	}
	if fresh, ok := fields["fresh"].(bool); ok && fresh {
		fields["fresh"] = false
		if reason, _ := fields["fresh_reason"].(string); reason == "" {
			if state, _ := fields["graph_freshness"].(string); state != "" && state != "fresh" {
				fields["fresh_reason"] = "graph_" + state
			} else {
				fields["fresh_reason"] = "incomplete_answer"
			}
		}
	}
}

// syncReconciledFreshnessMeta mirrors a reconciled non-fresh rider (including
// complete: false and graph_freshness) into the result _meta.freshness block
// so _meta never disagrees with the body rider.
func syncReconciledFreshnessMeta(res *mcp.CallToolResult, rider map[string]any) *mcp.CallToolResult {
	if fresh, ok := rider["fresh"].(bool); !ok || fresh {
		return res
	}
	sync := map[string]any{"fresh": false}
	if reason, _ := rider["fresh_reason"].(string); reason != "" {
		sync["fresh_reason"] = reason
	}
	if complete, ok := rider["complete"].(bool); ok && !complete {
		sync["complete"] = false
	}
	if state, _ := rider["graph_freshness"].(string); state != "" {
		sync["graph_freshness"] = state
	}
	return mergeFreshnessResultMeta(res, sync)
}

// Routed requests apply their view identity after the tier rider. Keep both
// decisions in the same envelope block.
func mergeFreshnessResultMeta(res *mcp.CallToolResult, fields map[string]any) *mcp.CallToolResult {
	if res != nil && res.Meta != nil {
		if previous, ok := res.Meta.AdditionalFields["freshness"].(map[string]any); ok && len(previous) != 0 {
			combined := maps.Clone(previous)
			maps.Copy(combined, fields)
			fields = combined
		}
	}
	reconcileFreshnessConsistency(fields)
	return mergeResultMeta(res, map[string]any{"freshness": fields})
}

func freshnessGraphState(fields map[string]any) string {
	state, _ := fields["graph_freshness"].(string)
	return state
}

func freshnessLineText(fields map[string]any) string {
	if len(fields) == 0 {
		return ""
	}
	state := freshnessGraphState(fields)
	scope, _ := fields["freshness_scope"].(string)
	projected := fields["file_view"] == "projected" && fields["readback_exact"] == true
	if state == "" && projected {
		state, scope = "projected", "file"
	}
	if state == "" {
		if fields["stale"] != true && fields["missing"] != true && fields["index_frozen"] != true {
			return ""
		}
		state, scope = "pending", "file"
	}
	if state == "" {
		return ""
	}
	if scope == "" {
		scope = "relations"
	}
	if state == "projected" {
		return "file: projected (readback exact)"
	}
	count := fields["pending_file_count"]
	if count == nil {
		count = 1
	}
	return fmt.Sprintf("%s: %s (%v files)", scope, state, count)
}

func renderFreshnessLine(res *mcp.CallToolResult, fields map[string]any) *mcp.CallToolResult {
	reconcileFreshnessConsistency(fields)
	// Tier verdicts (complete:false) must reach _meta in every format,
	// not only in the rendered-text shapes: a TOON/GCX verdict line saying
	// relations:unknown must not sit beside a fresh:true route outcome.
	// File/text riders carry no complete:false and stay unmerged here.
	tierVerdict := false
	if complete, ok := fields["complete"].(bool); ok && !complete {
		if state := freshnessGraphState(fields); state != "" && state != "fresh" {
			tierVerdict = true
		}
	}
	if looksLikeRenderedTextReadOrSearch(res) || tierVerdict {
		res = mergeFreshnessResultMeta(res, fields)
	}
	line := freshnessLineText(fields)
	if line == "" {
		return res
	}
	body, ok := singleTextContent(res)
	if !ok || strings.HasPrefix(body, line+"\n") {
		return res
	}
	if strings.HasPrefix(body, wire.Tag) {
		body, _ = injectGCXHeaderMeta(body, fields)
		head, rows, _ := strings.Cut(body, wire.RowSep)
		if strings.HasPrefix(rows, wire.CommentPrefix+" "+line+wire.RowSep) {
			return replaceFirstTextContent(res, body)
		}
		body = head + wire.RowSep + wire.CommentPrefix + " " + line + wire.RowSep + rows
	} else if res.IsError {
		// CLI clients display the tool error text. Keep its headline and
		// suggestions together, with the tier also available in _meta.
		if strings.HasSuffix(body, "\n"+line) || json.Valid([]byte(body)) {
			return res
		}
		body = strings.TrimSuffix(body, "\n") + "\n" + line
	} else {
		body = line + "\n" + body
	}
	return replaceFirstTextContent(res, body)
}

// freshnessFor is the single tier producer. Canonical paths are read from
// their watcher; checkout routes retain their own scoped receipt authority.
func (s *Server) freshnessFor(ctx context.Context, scope string, ids, files []string, snapshots ...[]*mutationReceipt) relationFreshness {
	if len(files) > 0 {
		norm := make([]string, len(files))
		for i, f := range files {
			diskFile, _ := splitVirtualSymbolScope(f)
			norm[i] = s.graphRelPath(ctx, diskFile)
		}
		files = norm
	}
	label := relationFreshness{scope: scope}
	var projectedFiles []string
	if len(files) > 0 {
		label.projected = true
		for _, file := range files {
			projected := s.hasRequestProjectionFact(ctx, file)
			label.projected = label.projected && projected
			if scope != "file" && projected {
				projectedFiles = append(projectedFiles, file)
			}
		}
	}
	paths, watched := s.canonicalTierPaths(ctx)
	var receipts []*mutationReceipt
	if watched {
		receipts = s.activeCommittedReconciles(ctx)
	} else {
		receipts = s.laggingMutationReceipts(ctx)
	}
	startup := s.multiIndexer != nil && s.multiIndexer.RelationsPending()
	var snapshot toolFreshnessSnapshot
	if len(snapshots) > 0 {
		snapshot, _ = ctx.Value(toolFreshnessSnapshotKey{}).(toolFreshnessSnapshot)
	}
	deferredFiles := requestDeferredProjectionFiles(ctx)
	storeBusyFiles := requestStoreBusyFiles(ctx)
	gapCount := len(paths) + len(receipts) + len(snapshot.paths) + len(projectedFiles) + len(deferredFiles) + len(storeBusyFiles)
	if len(snapshots) > 0 {
		gapCount += len(snapshots[0])
	}
	if gapCount == 0 {
		if scope != "file" && (startup || snapshot.startup) {
			label.state = "pending"
			label.workspacePending = true
		}
		return label // idle reads do not resolve seeds or enumerate incoming edges
	}
	inScope := s.relationScope(ctx, ids, files)
	type pathState struct {
		state      string
		generation uint64
	}
	states := make(map[string]pathState)
	// Test reader ownership before scanning pending bytes for a target
	// name. A narrowed BASE cannot read a sibling; AUTO still covers it.
	base := baseNarrowedRepoPrefix(requestViewFromContext(ctx))
	scopedKey := func(path string) (string, bool) {
		key := s.repoRelativeForRequest(ctx, path)
		if base != "" && !strings.HasPrefix(key, base+"/") || len(ids)+len(files) > 0 && !inScope(path) {
			return "", false
		}
		return key, true
	}
	unprojectedKey := func(path string) (string, bool) {
		key, ok := scopedKey(path)
		return key, ok && (scope != "file" || !s.hasRequestProjectionFact(ctx, path))
	}
	put := func(path, state string, generation uint64) bool {
		key, ok := unprojectedKey(path)
		if !ok {
			return false
		}
		if prior, exists := states[key]; !exists || generation >= prior.generation {
			states[key] = pathState{state, generation}
			return true
		}
		return false
	}
	putReconcile := func(path, state string) {
		if key, ok := unprojectedKey(path); ok {
			prior := states[key]
			if prior.state != "failed" {
				states[key] = pathState{state, prior.generation}
			}
		}
	}
	// Exact local projection is independent of background relation/derived
	// publication, including external writes with no watcher receipt. Keep the
	// request's observed gap conservative instead of certifying graph freshness.
	for _, file := range projectedFiles {
		put(file, "pending", 0)
	}
	for file, reason := range deferredFiles {
		if reason == "watcher_unavailable" {
			if _, ok := scopedKey(file); !ok {
				continue
			}
			label.backgroundMissing = true
			put(file, "pending", 0)
			continue
		}
		put(file, "pending", 0)
		if _, included := states[s.repoRelativeForRequest(ctx, file)]; included {
			label.fileReason = reason
		}
	}
	for _, file := range storeBusyFiles {
		key, ok := scopedKey(file)
		if !ok {
			continue
		}
		prior := states[key]
		if prior.state != "failed" {
			states[key] = pathState{"pending", prior.generation}
		}
		label.storeBusy = true
	}
	putTiers := func(path string, tiers indexer.MutationTierState) {
		at := tiers.RelationsAt
		switch scope {
		case "file":
			at = tiers.FileGraphAt
		case "derived":
			at = tiers.DerivedAt
		}
		state := ""
		if tiers.Failed {
			state = "failed"
		} else if at.IsZero() || scope == "derived" && tiers.Partial {
			state = "pending"
		}
		if state == "" || !put(path, state, tiers.Generation) {
			return
		}
		if state == "pending" && scope == "relations" && label.changed == nil {
			label.changed = tiers.RelationsChanged
		}
	}
	if len(snapshots) > 0 {
		if snapshot, ok := ctx.Value(toolFreshnessSnapshotKey{}).(toolFreshnessSnapshot); ok {
			for path, tiers := range snapshot.paths {
				putTiers(path, tiers)
			}
		}
		for _, receipt := range snapshots[0] {
			if receipt.reconcileCommitSeq != 0 {
				continue // merged separately below, outside watcher generation ordering
			}
			state := "pending"
			if outcome := receipt.outcome(true); !outcome.Pending && (outcome.Err != nil || !outcome.Reindexed) {
				state = "failed"
			}
			put(receipt.path, state, receipt.generation)
		}
	}
	if watched {
		for path, tiers := range paths {
			putTiers(path, tiers)
		}
	}
	for _, receipt := range receipts {
		outcome := receipt.outcome(true)
		if receipt.reconcileCommitSeq != 0 {
			if outcome.Pending {
				putReconcile(receipt.path, "pending")
			}
			continue
		}
		if !outcome.Pending && outcome.Err == nil && outcome.Reindexed {
			continue // a receipt can finish between selection and this read
		}
		state := "failed"
		if outcome.Pending {
			state = "pending"
		}
		put(receipt.path, state, receipt.generation)
	}
	if len(snapshots) > 0 {
		for _, receipt := range snapshots[0] {
			if receipt.reconcileCommitSeq == 0 {
				continue
			}
			state := "pending"
			if outcome := receipt.outcome(true); !outcome.Pending && (outcome.Err != nil || !outcome.Reindexed) {
				state = "failed"
			}
			putReconcile(receipt.path, state)
		}
	}
	for path, state := range states {
		label.files = append(label.files, path)
		if label.state != "failed" {
			label.state = state.state
		}
	}
	slices.Sort(label.files)
	if len(snapshots) > 0 {
		if snapshot, ok := ctx.Value(toolFreshnessSnapshotKey{}).(toolFreshnessSnapshot); ok {
			startup = startup || snapshot.startup
		}
	}
	if scope != "file" && startup {
		label.workspacePending = true
		if label.state == "" {
			label.state = "pending"
		}
	}
	return label
}

func (s *Server) canonicalTierPaths(ctx context.Context) (map[string]indexer.MutationTierState, bool) {
	watcher, watched := s.currentWatcher().(interface {
		TierPaths() map[string]indexer.MutationTierState
	})
	view := requestViewFromContext(ctx)
	if !watched || view != nil && view.readsOwnCheckout() {
		return nil, false
	}
	return watcher.TierPaths(), true
}

type toolFreshnessSnapshotKey struct{}
type toolFreshnessSnapshot struct {
	receipts []*mutationReceipt
	paths    map[string]indexer.MutationTierState
	startup  bool
}

func (s *Server) captureToolFreshness(ctx context.Context) context.Context {
	receipts := s.laggingMutationReceipts(ctx)
	paths, _ := s.canonicalTierPaths(ctx)
	startup := s.multiIndexer != nil && s.multiIndexer.RelationsPending()
	if len(receipts) == 0 && len(paths) == 0 && !startup {
		if _, exists := ctx.Value(toolFreshnessSnapshotKey{}).(toolFreshnessSnapshot); exists {
			return context.WithValue(ctx, toolFreshnessSnapshotKey{}, toolFreshnessSnapshot{})
		}
		return ctx
	}
	ctx = withRequestProjectionFacts(ctx)
	return context.WithValue(ctx, toolFreshnessSnapshotKey{}, toolFreshnessSnapshot{receipts: receipts, paths: paths, startup: startup})
}

// After file expansion include paths even when they have no symbol IDs yet.
// A file awaiting its first publication is part of the same relations scope.
func loweredFreshnessTargets(ctx context.Context, name string, req mcp.CallToolRequest) (string, []string, []string) {
	if name == "explain_change_impact" {
		if batch := impactFilesFromContext(ctx); batch != nil {
			return "relations", slices.Clone(batch.ids), batch.paths
		}
	}
	return freshnessTargets(name, req)
}

func freshnessTargets(name string, req mcp.CallToolRequest) (scope string, ids, files []string) {
	if file := targetRepoFileRaw(name, req); file != "" {
		switch name {
		case "get_file_summary", "get_editing_context":
			return "relations", nil, []string{file}
		case "get_symbol":
			if req.GetString("detail", "brief") == "full" {
				return "relations", nil, []string{file}
			}
		}
		return "file", nil, []string{file}
	}
	switch name {
	case "search_symbols", "search_text":
		// A query is not a file identity. An explicit tier answer for these
		// tools covers the selected canonical repository's whole graph.
		if requestBoolArg(&req, requireFreshArgName) && !isCompact(req) {
			return "relations", nil, nil
		}
	case "verify_change":
		var changes []struct {
			SymbolID string `json:"symbol_id"`
		}
		if json.Unmarshal([]byte(req.GetString("changes", "")), &changes) == nil {
			for _, change := range changes {
				if change.SymbolID != "" {
					ids = append(ids, change.SymbolID)
				}
			}
		}
		if len(ids) > 0 {
			return "relations", ids, nil
		}
	case "get_edit_plan", "explain_change_impact", "check_guards":
		ids = splitSymbolIDField(req.GetString("ids", ""))
		if len(ids) > 0 {
			return "relations", ids, nil
		}
	case "get_test_targets":
		// Tests reach a symbol through other functions, so an edit without a
		// direct link to it can change the answer. Like the searches above, a
		// require_fresh answer covers the whole graph.
		if requestBoolArg(&req, requireFreshArgName) {
			return "relations", nil, nil
		}
		ids = splitSymbolIDField(req.GetString("ids", ""))
		if len(ids) > 0 {
			return "relations", ids, nil
		}
	case "get_callers", "find_usages", "get_call_chain", "trace_call_chain", "get_dependencies", "get_dependents", "find_implementations", "walk_graph":
		for _, key := range []string{"id", "symbol_id", "start_id"} {
			if id := req.GetString(key, ""); id != "" {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			return "relations", ids, nil
		}
	}
	return "", nil, nil
}

func (s *Server) decorateToolFreshness(ctx context.Context, name string, req mcp.CallToolRequest, res *mcp.CallToolResult) *mcp.CallToolResult {
	checked, err := s.decorateToolFreshnessChecked(ctx, name, req, res)
	if err != nil {
		return searchRefusalToolResult(err)
	}
	return checked
}

// Keep ownership failure typed until the audited wrapper chooses refusal or a
// no-data pending reply. Other callers preserve the existing wire behavior.
func (s *Server) decorateToolFreshnessChecked(ctx context.Context, name string, req mcp.CallToolRequest, res *mcp.CallToolResult) (*mcp.CallToolResult, error) {
	if metadataTransientRefusal(res) {
		return res, nil
	}
	// File reads refuse replaced owners before labelling/rendering. Symbol
	// search may finish the one immutable pending view checked by this call;
	// effectful responses retain their actual disk effects and receipts.
	if res != nil && !res.IsError && lateExactnessRefusalIsSafe(name) {
		validationTool := name
		if name == "search" {
			validationTool, _ = s.legacyToolName(&req)
		}
		if err := validateSymbolResponseProjections(ctx, validationTool); err != nil {
			if validationTool == "search_symbols" {
				return nil, annotateSearchRefusal(ctx, searchRefusalResponseValidation, err)
			}
			return nil, annotateProjectionReadRefusal(projectionReadDecoration, projectionOwnerLive, err)
		}
	}
	scope, ids, files := loweredFreshnessTargets(ctx, name, req)
	var diskFile string
	if name == "read_file" && res != nil && !res.IsError {
		if file, ok := ctx.Value(diskReadFileKey{}).(*string); ok {
			diskFile = *file
		}
	}
	projected := false
	var label relationFreshness
	if scope != "" {
		if selected := takeRequestFreshness(&req).scope; selected != "" {
			scope = selected
		}
		label = s.freshnessFor(ctx, scope, ids, files)
		if snapshot, ok := ctx.Value(toolFreshnessSnapshotKey{}).(toolFreshnessSnapshot); ok {
			label = s.freshnessFor(ctx, scope, ids, files, snapshot.receipts)
		}
		projected = label.projected
		if label.state != "" || projected {
			fields := make(map[string]any)
			label.apply(fields)
			fields["freshness_scope"] = scope
			if diskFile != "" {
				fields["content_freshness"] = "exact"
			}
			res = decorateResultWithFreshness(res, fields)
		}
	}
	beforeFileRiders := res
	if !projected {
		if rider := s.freshnessRiderFor(name, req); rider != nil {
			if diskFile != "" && (rider["stale"] == true || label.state != "") {
				// The mtime describes graph drift, not the source just read.
				// Keep any stronger watcher verdict, including a failed tier.
				delete(rider, "stale")
				if label.state == "" {
					label = relationFreshness{scope: "file", state: "pending", files: []string{diskFile}}
				}
				label.apply(rider)
				rider["content_freshness"] = "exact"
			}
			res = decorateResultWithFreshness(res, rider)
		}
	}
	if isFreshnessListTool(name) {
		res = s.decorateListResultWithFreshness(res)
	}
	// A disk-drift or missing-file rider must not be joined to a fresh claim.
	// Keep the producer's internal zero state unchanged; only an opted-in
	// successful response renders its explicit equivalent.
	if scope != "" && label.state == "" && !isCompact(req) && res != nil && !res.IsError && res == beforeFileRiders {
		label = s.explicitFreshness(ctx, req, label, explicitFreshnessIDs(name, req, ids), files)
		if label.state != "" {
			fields := make(map[string]any)
			label.apply(fields)
			res = decorateResultWithFreshness(res, fields)
		}
	}
	return s.fitToolFreshnessBudgetForServer(ctx, s.normalizeFacadeFitRequest(req), res), nil
}

func (s *Server) normalizeFacadeFitRequest(req mcp.CallToolRequest) mcp.CallToolRequest {
	if isFacadeToolName(req.Params.Name) {
		if spec, ok := s.viewFacadeOperation(&req); ok {
			req.Params.Name = spec.Legacy
			req.Params.Arguments = normalizeFacadeArguments(spec, req.GetArguments())
			req.Params.RawArguments = nil
		}
	}
	return req
}

// explicitFreshnessIDs names the symbols a read tool's explicit label answers
// for: get_test_targets waits for the whole graph, but answers about the
// symbols it was asked for.
func explicitFreshnessIDs(name string, req mcp.CallToolRequest, ids []string) []string {
	if name == "get_test_targets" {
		return splitSymbolIDField(req.GetString("ids", ""))
	}
	return ids
}

// explicitFreshness answers "fresh" for ids and files, the targets the caller
// read, when every target lies in a canonical repository whose witness taken
// before the read still holds. The caller supplies the targets and decides
// whether its answer can carry the label (compact text cannot): reading them
// from the shared arguments here would apply another tool's keys.
func (s *Server) explicitFreshness(ctx context.Context, req mcp.CallToolRequest, label relationFreshness, ids, files []string) relationFreshness {
	if label.state != "" || !requestBoolArg(&req, requireFreshArgName) {
		return label
	}
	// Absence of a local receipt is not proof for another checkout, a source
	// fallback, an immutable view, or an unwatched graph. Route freshness is
	// a different claim and cannot provide this tier authority.
	if _, watched := s.canonicalTierPaths(ctx); watched {
		label.state = "unknown"
		witness, ok := ctx.Value(explicitFreshnessPinKey{}).(*explicitFreshnessWitness)
		if !ok || witness.watcher != s.currentWatcher() || !slices.Equal(witness.prefixes, s.canonicalFreshnessPrefixes(ctx)) {
			return label
		}
		authority, tracked := s.currentWatcher().(interface{ TierAuthority(string) bool })
		if !tracked {
			return label
		}
		inScope := func(file string) bool {
			return slices.ContainsFunc(witness.prefixes, func(prefix string) bool { return strings.HasPrefix(file, prefix+"/") })
		}
		// Canonicalize once, here where the IDs are validated, and only
		// IDs not already in a witnessed prefix: a repo-relative spelling
		// carries no prefix, so the in-scope check would fail it as
		// unknown even though the waits resolved it. The caller's slice
		// is never mutated.
		needsResolve := false
		for _, id := range ids {
			if id == "" || slices.ContainsFunc(witness.prefixes, func(prefix string) bool { return strings.HasPrefix(id, prefix+"/") }) {
				continue
			}
			needsResolve = true
			break
		}
		if needsResolve {
			resolved := slices.Clone(ids)
			for i, id := range resolved {
				if id == "" || slices.ContainsFunc(witness.prefixes, func(prefix string) bool { return strings.HasPrefix(id, prefix+"/") }) {
					continue
				}
				resolved[i] = s.resolveSymbolID(ctx, id)
			}
			ids = resolved
		}
		for _, id := range ids {
			file := graph.IDFile(id)
			if file == "" {
				// A partial file impact can walk a bound file node. Its ID
				// is the path itself, not a path::symbol handle.
				if view := requestViewFromContext(ctx); view != nil && view.dedicatedRead != nil {
					if node := s.readerFor(ctx).GetNode(id); node != nil && node.Kind == graph.KindFile {
						file = node.FilePath
					}
				}
			}
			if file == "" || !inScope(file) {
				return label
			}
		}
		for _, file := range files {
			if !inScope(s.graphRelPath(ctx, file)) {
				return label
			}
		}
		for i, pin := range witness.pins {
			root, known := s.multiIndexer.RepoRoot(witness.prefixes[i])
			if !known || root != witness.roots[i] || s.multiIndexer.GetIndexer(witness.prefixes[i]) != witness.owners[i] || !authority.TierAuthority(witness.prefixes[i]) || pin.ValidateAcceptedCurrent() != nil {
				return label
			}
		}
		label.state = "fresh"
	}
	return label
}

// renewReadEvidence takes the evidence of a freshness label again, for a read
// that is repeated after a wait: the witnesses, the pending edits and the gaps.
func (s *Server) renewReadEvidence(ctx context.Context, req mcp.CallToolRequest) (context.Context, []*mutationReceipt, func()) {
	ctx, release := s.captureExplicitFreshness(ctx, req)
	if release == nil {
		release = func() {}
	}
	ctx = s.captureToolFreshness(ctx)
	return ctx, s.laggingMutationReceipts(ctx), release
}

// proveConsumerFreshness labels the answer of a tool that waited for its own
// relation scope, once the graph is proven to have stayed current during its
// read. Without that proof the answer is returned as it was.
//
// The proof rides on the answer and not on the request's view: a run that
// answer_deadline left behind must not label the partial sent in its place.
// attachViewRider reads it back.
func (s *Server) proveConsumerFreshness(ctx context.Context, req mcp.CallToolRequest, freshness requestFreshness, ids, files []string, waited time.Duration, res *mcp.CallToolResult) *mcp.CallToolResult {
	scope := "relations"
	if freshness.scope == "derived" {
		scope = freshness.scope // the weaker tier cannot answer for it
	}
	label := s.explicitFreshness(ctx, req, s.freshnessFor(ctx, scope, ids, files), ids, files)
	if label.state != "fresh" || res == nil || res.IsError {
		return res
	}
	fields := make(map[string]any)
	label.apply(fields)
	res = decorateResultWithFreshness(res, fields)
	proof := maps.Clone(fields)
	proof["waited_ms"] = waited.Milliseconds()
	return mergeFreshnessResultMeta(res, proof)
}

// labelConsumerFreshness is proveConsumerFreshness's pending/failed
// counterpart: a consumer that waited for its relation scope and still lags
// reports the real tier, reason and wait duration in its nested freshness
// proof and in _meta, instead of leaving the selection-time route outcome
// (fresh_reason committed_base_advance_unimplemented, selection waited_ms)
// standing beside a pending top-level label. It never claims fresh.
func (s *Server) labelConsumerFreshness(label relationFreshness, waited time.Duration, res *mcp.CallToolResult) *mcp.CallToolResult {
	if label.state == "" || label.state == "fresh" || res == nil || res.IsError {
		return res
	}
	fields := make(map[string]any)
	label.apply(fields)
	fields["fresh"] = false
	fields["fresh_reason"] = "graph_" + label.state
	fields["waited_ms"] = waited.Milliseconds()
	res = decorateResultWithFreshness(res, fields)
	return mergeFreshnessResultMeta(res, fields)
}

// applyProvenFreshness replaces the "nothing here can be waited for" outcome
// of a committed base with the proof the answer itself carries.
func applyProvenFreshness(res *mcp.CallToolResult, fields map[string]any) {
	if fields["fresh_reason"] != freshReasonCommittedBaseAdvance || res == nil || res.Meta == nil {
		return
	}
	proof, _ := res.Meta.AdditionalFields["freshness"].(map[string]any)
	if freshnessGraphState(proof) != "fresh" {
		return
	}
	fields["fresh"] = true
	delete(fields, "fresh_reason")
	if waited, ok := proof["waited_ms"]; ok {
		fields["waited_ms"] = waited
	}
}

// applyHandlerTierVerdict preserves a handler-stage tier verdict merged
// into _meta during the read (a pending/unknown consumer proof, in any
// wire format): it is later than the selection-time route outcome in
// fields, so the real tier, reason and duration win instead of the
// selection values (fresh:true, or
// committed_base_advance_unimplemented with the selection wait). Only
// actual tier verdicts (complete:false) qualify — a source-only
// file/text rider reporting a pending graph is not relations-tier
// evidence and must never downgrade a source-only fresh claim.
func applyHandlerTierVerdict(res *mcp.CallToolResult, fields map[string]any) {
	if res == nil || res.Meta == nil {
		return
	}
	prior, ok := res.Meta.AdditionalFields["freshness"].(map[string]any)
	if !ok {
		return
	}
	if complete, ok := prior["complete"].(bool); !ok || complete {
		return
	}
	state := freshnessGraphState(prior)
	if state == "" || state == "fresh" {
		return
	}
	fields["graph_freshness"] = state
	if fresh, hasFresh := fields["fresh"].(bool); hasFresh {
		fields["fresh"] = false
		// A proof carrying its own reason wins; bare tier evidence only
		// replaces a fresh claim, never a specific non-fresh outcome
		// reason such as deadline_exceeded.
		if reason, _ := prior["fresh_reason"].(string); reason != "" {
			fields["fresh_reason"] = reason
		} else if fresh {
			fields["fresh_reason"] = "graph_" + state
		}
	}
	if waited, ok := prior["waited_ms"]; ok {
		fields["waited_ms"] = waited
	}
	if count, ok := prior["pending_file_count"]; ok {
		fields["pending_file_count"] = count
	}
	if files, ok := prior["pending_files"]; ok {
		fields["pending_files"] = files
	}
}

type explicitFreshnessPinKey struct{}

type explicitFreshnessWitness struct {
	watcher  watcherHistory
	prefixes []string
	pins     []*graphview.BasePin
	owners   []*indexer.Indexer
	roots    []string
}

func (s *Server) canonicalFreshnessPrefixes(ctx context.Context) []string {
	view := requestViewFromContext(ctx)
	if OverlayViewFromContext(ctx) != nil || view != nil && (view.readsOwnCheckout() || view.rider != nil && !view.routeless && !view.rider.Exact) {
		return nil
	}
	if prefix := baseNarrowedRepoPrefix(view); prefix != "" {
		return []string{prefix}
	}
	if view != nil && view.reader != nil || s.multiIndexer == nil {
		return nil
	}
	// AUTO can serve the unnarrowed shared corpus. Witness every canonical
	// owner that reader may consult; do not substitute a BASE selector or a
	// narrower query merely to obtain a positive freshness observation.
	prefixes := s.multiIndexer.RepoPrefixes()
	slices.Sort(prefixes)
	return prefixes
}

// Capture accepted source witnesses for the actual canonical reader before
// the read. Projection, editor layers and other checkout/ref readers retain
// their existing scope and cannot borrow these canonical publication facts.
// Whether the answer can carry the label (compact text cannot) is decided
// where the label is claimed: compact is not an option of every tool.
func (s *Server) captureExplicitFreshness(ctx context.Context, req mcp.CallToolRequest) (context.Context, func()) {
	// A nested facade must not reset the beginning of a strict read.
	if view := requestViewFromContext(ctx); view != nil && view.dedicatedRead != nil && ctx.Value(explicitFreshnessPinKey{}) != nil {
		return ctx, nil
	}
	if !requestBoolArg(&req, requireFreshArgName) || s.materializer == nil || s.materializer.Leases == nil || s.multiIndexer == nil {
		return ctx, nil
	}
	prefixes := s.canonicalFreshnessPrefixes(ctx)
	authority, tracked := s.currentWatcher().(interface{ TierAuthority(string) bool })
	if len(prefixes) == 0 || !tracked {
		return ctx, nil
	}
	witness := &explicitFreshnessWitness{watcher: s.currentWatcher(), prefixes: prefixes}
	release := func() {
		for _, pin := range witness.pins {
			pin.Release()
		}
	}
	for _, prefix := range prefixes {
		owner := s.multiIndexer.GetIndexer(prefix)
		root, known := s.multiIndexer.RepoRoot(prefix)
		if owner == nil || !known || root == "" || !authority.TierAuthority(prefix) {
			release()
			return ctx, nil
		}
		pin := s.materializer.Leases.AcquireBaseCorpus(prefix)
		witness.pins = append(witness.pins, pin)
		witness.owners = append(witness.owners, owner)
		witness.roots = append(witness.roots, root)
		if pin.ValidateAcceptedCurrent() != nil {
			release()
			return ctx, nil
		}
	}
	return context.WithValue(ctx, explicitFreshnessPinKey{}, witness), release
}

type toolFreshnessBudgetKey struct{}

type toolFreshnessBudget struct {
	cap int
	// The reservation can grow on retry when a larger budget allows
	// the full label instead of the compact one.
	retryReserve int
	source       budgetSource
	sourceVal    int
	textLineMode bool
}

func isRoutedPaginatedTool(name string) bool {
	switch name {
	case "diff_context", "review_patch", "winnow_symbols", "prefetch_context", "search_symbols":
		return true
	default:
		return false
	}
}

// shedTopLevelPendingFiles drops bulky top-level pending_files arrays stamped
// by label.apply(response) before generic longest-list-first trimming runs.
func shedTopLevelPendingFiles(payload any, maxBytes int, asTOON bool) any {
	if maxBytes <= 0 {
		return payload
	}
	m, ok := payload.(map[string]any)
	if !ok {
		return payload
	}
	if _, hasFresh := m["graph_freshness"]; !hasFresh {
		return payload
	}
	if _, hasPending := m["pending_files"]; !hasPending {
		return payload
	}
	if sz, err := payloadWireSize(m, asTOON); err == nil && sz <= maxBytes {
		return payload
	}
	cloned := maps.Clone(m)
	delete(cloned, "pending_files")
	return cloned
}

// routedViewJSONReserve computes the mandatory JSON view-rider byte overhead
// at render time without mutating caller arguments. TOON carries view
// provenance only in _meta and pays zero inline bytes.
func routedViewJSONReserve(ctx context.Context, asTOON bool) int {
	if asTOON {
		return 0
	}
	view := requestViewFromContext(ctx)
	if view == nil || view.rider == nil {
		return 0
	}
	vf := viewRiderFields(view)
	delete(vf, "pending_files")
	vEncoded, err := json.Marshal(vf)
	if err != nil {
		return 0
	}
	// Headroom covers the `"freshness":` key (13 B) plus a mid-request
	// markBaseCorpusChange expansion (`fallback_reason`, `base_changed`, and
	// `exact` true->false: 55 B) with safety margin.
	return len(vEncoded) + 104
}

// Reserve the rider before the existing per-shape fitters choose rows. The
// original cap remains request-local so a late publication gap is fitted too.
func (s *Server) reserveToolFreshnessBudget(ctx context.Context, name string, req mcp.CallToolRequest) (context.Context, mcp.CallToolRequest) {
	if _, reserved := ctx.Value(toolFreshnessBudgetKey{}).(toolFreshnessBudget); reserved {
		return ctx, req
	}
	isTextRead := (name == "read_file" || name == "search_text") && s.useTextReadFormat(ctx, req)
	budget := s.effectiveToolBudget(ctx, name, req)
	if budget <= 0 {
		return ctx, req
	}
	origSource, origVal := resolveBudgetSource(req)
	scope, ids, files := loweredFreshnessTargets(ctx, name, req)
	if scope == "" && !isTextRead {
		return ctx, req
	}
	var label relationFreshness
	if scope != "" {
		if requested := takeRequestFreshness(&req).scope; requested != "" {
			scope = requested
		}
		label = s.freshnessFor(ctx, scope, ids, files)
		if snapshot, ok := ctx.Value(toolFreshnessSnapshotKey{}).(toolFreshnessSnapshot); ok {
			label = s.freshnessFor(ctx, scope, ids, files, snapshot.receipts)
		}
		if !isCompact(req) {
			label = s.explicitFreshness(ctx, req, label, explicitFreshnessIDs(name, req, ids), files)
		}
	}
	var reserve, fullReserve int
	if isTextRead {
		seenLines := make(map[string]struct{}, 2)
		lineReserve := 0
		addLine := func(fields map[string]any) {
			if line := freshnessLineText(fields); line != "" {
				if _, exists := seenLines[line]; !exists {
					seenLines[line] = struct{}{}
					lineReserve += len(line) + 1
				}
			}
		}
		if scope != "" && (label.state != "" || label.projected) {
			fields := make(map[string]any)
			label.apply(fields)
			fields["freshness_scope"] = scope
			addLine(fields)
		}
		if !label.projected {
			if rider := s.freshnessRiderFor(name, req); rider != nil {
				addLine(rider)
			}
		}
		if name == "read_file" && req.GetBool("compress_bodies", false) && req.GetString("keep", "") != "" {
			addLine(map[string]any{"file_view": "projected", "readback_exact": true})
		}
		if lineReserve <= 0 {
			return ctx, req
		}
		reserve = lineReserve
	} else {
		if label.state == "" {
			return ctx, req
		}
		lineReserve := len(label.line()) + 1
		maxReserve := max(lineReserve, budget/4)
		switch {
		case isCompact(req) || s.isTOON(ctx, req):
			reserve = lineReserve
		case s.isGCX(ctx, req):
			compactFields := make(map[string]any)
			label.apply(compactFields)
			delete(compactFields, "pending_files")
			compactEncoded, _ := json.Marshal(compactFields)
			fullReserve = lineReserve + len(compactEncoded) + 32
			reserve = min(fullReserve, maxReserve)
		default:
			fullFields := make(map[string]any)
			label.apply(fullFields)
			fullEncoded, _ := json.Marshal(fullFields)
			fullReserve = lineReserve + 2*len(fullEncoded) + 64
			if fullReserve <= maxReserve {
				reserve = fullReserve
			} else {
				compactFields := maps.Clone(fullFields)
				delete(compactFields, "pending_files")
				compactEncoded, _ := json.Marshal(compactFields)
				reserve = min(lineReserve+len(compactEncoded)+32, maxReserve)
			}
		}
	}
	req = withMaxBytes(req, max(1, budget-reserve))
	return context.WithValue(ctx, toolFreshnessBudgetKey{}, toolFreshnessBudget{
		cap:          budget,
		retryReserve: max(fullReserve, reserve),
		source:       origSource,
		sourceVal:    origVal,
		textLineMode: isTextRead,
	}), req
}

func isCommittedSymbolPage(req mcp.CallToolRequest, fields map[string]any) bool {
	if _, isV2 := parseSymbolCursor(req.GetString("cursor", "")); isV2 {
		return true
	}
	if next, _ := fields["next_cursor"].(string); next != "" {
		if _, isV2 := parseSymbolCursor(next); isV2 {
			return true
		}
	}
	return false
}

type diffContextTrimHintKey struct{}

// diffContextTrimHint carries handler-known upfront pagination coordinates from
// handleDiffContext to fitDiffContextFreshnessJSON through the request context
// so late freshness trimming can binary-search a partial prefix with exact
// upfront offsets even after a late hydration drop or on single-page diffs.
type diffContextTrimHint struct {
	populated            bool
	orderSig             string
	totalSymbols         int
	resortsToPathOnSplit bool
	orderedSyms          []diffWindowSymLoc
	pathOrderedSyms      []diffWindowSymLoc
	nextOffset           func(kept int) int
	pathNextOffset       func(kept int) int
	omittedFiles         func(kept int) int
	pathOmittedFiles     func(kept int) int
}

func withDiffContextTrimHint(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(diffContextTrimHintKey{}).(*diffContextTrimHint); ok {
		return ctx
	}
	return context.WithValue(ctx, diffContextTrimHintKey{}, &diffContextTrimHint{})
}

func diffContextTrimHintFromContext(ctx context.Context) *diffContextTrimHint {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(diffContextTrimHintKey{}).(*diffContextTrimHint)
	return h
}

// fitDiffContextFreshnessJSON trims a freshness-decorated diff_context JSON
// payload cleanly (stripping source bodies first, then dropping trailing
// symbols across file groups) while keeping next_cursor aligned in the upfront
// coordinate space and preserving omitted_files projection and after-window
// semantics.
func fitDiffContextFreshnessJSON(ctx context.Context, fields map[string]any, req mcp.CallToolRequest, budget int) ([]byte, bool) {
	filesRaw, ok := fields["files"].([]any)
	if !ok || len(filesRaw) == 0 {
		return nil, false
	}
	hint := diffContextTrimHintFromContext(ctx)
	useHint := hint != nil && hint.populated && hint.nextOffset != nil

	var cursorSig string
	intField := func(key string) (int, bool) {
		switch v := fields[key].(type) {
		case float64:
			return int(v), true
		case int:
			return v, true
		default:
			return 0, false
		}
	}
	totalSymbols, hasTotal := intField("total_symbols")
	_, hasOmittedFiles := intField("omitted_files")

	// Without a handler context hint, only a complete single-page diff starting
	// at offset 0 carries enough information to derive global round-robin slots
	// and unseen-file counts accurately. Refuse to trim partial/offset pages
	// instead of interleaving page-locally.
	if !useHint {
		nextCursor, _ := fields["next_cursor"].(string)
		truncated, _ := fields["truncated"].(bool)
		if req.GetString("cursor", "") != "" || nextCursor != "" || truncated || !hasTotal || totalSymbols <= 0 {
			return nil, false
		}
	}

	// Build symbol-stripped copy of file groups first (only if groups carry symbols).
	type fileEntry struct {
		group map[string]any
		syms  []any
	}
	entries := make([]fileEntry, 0, len(filesRaw))
	pageSyms := 0
	hasAnySource := false
	for _, item := range filesRaw {
		gm, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		syms, ok := gm["symbols"].([]any)
		if !ok {
			return nil, false
		}
		clonedSyms := make([]any, len(syms))
		for i, sItem := range syms {
			if sm, ok := sItem.(map[string]any); ok {
				cm := maps.Clone(sm)
				if _, has := cm["source"]; has {
					hasAnySource = true
					delete(cm, "source")
				}
				clonedSyms[i] = cm
			} else {
				clonedSyms[i] = sItem
			}
		}
		entries = append(entries, fileEntry{group: maps.Clone(gm), syms: clonedSyms})
		pageSyms += len(clonedSyms)
	}
	if pageSyms == 0 {
		return nil, false
	}
	if !useHint && pageSyms != totalSymbols {
		return nil, false
	}

	var (
		orderedSyms         []diffWindowSymLoc
		nextOffsetForKept   func(int) int
		omittedFilesForKept func(int) int
	)
	resortsToPathOnSplit := false
	if useHint {
		cursorSig = hint.orderSig
		totalSymbols = hint.totalSymbols
		orderedSyms = hint.orderedSyms
		nextOffsetForKept = hint.nextOffset
		omittedFilesForKept = hint.omittedFiles
		if len(orderedSyms) != pageSyms || (hasOmittedFiles && omittedFilesForKept == nil) {
			return nil, false
		}
		resortsToPathOnSplit = hint.resortsToPathOnSplit
	} else {
		// Standalone complete single-page JSON fallback (no handler context
		// hint, offset == 0, pageSyms == totalSymbols): keep risk order ("r2:")
		// when complete, matching handleDiffContext's upfrontComplete
		// condition, or switch to canonical file_path order ("p2:") otherwise.
		mode := diffCursorModePath
		if complete, ok := fields["complete"].(bool); ok && complete {
			mode = diffCursorModeRisk
		} else {
			slices.SortFunc(entries, func(a, b fileEntry) int {
				ap, _ := a.group["file_path"].(string)
				bp, _ := b.group["file_path"].(string)
				return strings.Compare(ap, bp)
			})
		}
		fpGroups := make([]diffFingerprintGroup, len(entries))
		for i, e := range entries {
			fp, _ := e.group["file_path"].(string)
			ids := make([]string, 0, len(e.syms))
			for _, sItem := range e.syms {
				if sm, ok := sItem.(map[string]any); ok {
					id, _ := sm["id"].(string)
					ids = append(ids, id)
				}
			}
			fpGroups[i] = diffFingerprintGroup{filePath: fp, ids: ids}
		}
		cursorSig = diffGroupsFingerprint(mode, fpGroups)
		orderedSyms = make([]diffWindowSymLoc, 0, pageSyms)
		count := func(i int) int { return len(entries[i].syms) }
		walkDiffRounds(0, len(entries), count, func(i, _ int) {
			orderedSyms = append(orderedSyms, diffWindowSymLoc{groupPos: i, upfrontOffset: len(orderedSyms)})
		})
		nextOffsetForKept = func(keep int) int { return keep }
	}

	buildCandidate := func(keep int) ([]byte, bool) {
		cand := maps.Clone(fields)
		if hasAnySource {
			cand["source_omitted"] = true
		}
		cand[budgetTruncatedKey] = true
		outFiles := make([]any, 0, len(entries))
		if keep > 0 {
			counts := make([]int, len(entries))
			limit := min(keep, len(orderedSyms))
			for _, loc := range orderedSyms[:limit] {
				if loc.groupPos >= 0 && loc.groupPos < len(counts) {
					counts[loc.groupPos]++
				}
			}
			for i, e := range entries {
				take := min(len(e.syms), counts[i])
				if take == 0 {
					continue
				}
				g := maps.Clone(e.group)
				g["symbols"] = e.syms[:take]
				outFiles = append(outFiles, g)
			}
		}
		cand["files"] = outFiles
		if hasOmittedFiles {
			if omittedFilesForKept != nil {
				cand["omitted_files"] = max(0, omittedFilesForKept(keep))
			} else {
				// Standalone complete single-page fallback: every non-empty
				// file not in outFiles has its first slot at or after keep.
				nonEmpty := 0
				for _, e := range entries {
					if len(e.syms) > 0 {
						nonEmpty++
					}
				}
				cand["omitted_files"] = max(0, nonEmpty-len(outFiles))
			}
		}
		nextOff := nextOffsetForKept(keep)
		truncated := nextOff < totalSymbols
		cand["truncated"] = truncated
		if truncated && cursorSig != "" {
			cand["next_cursor"] = encodeResumeCursor(nextOff, cursorSig)
		} else {
			delete(cand, "next_cursor")
		}
		encoded, err := json.Marshal(cand)
		if err != nil || len(encoded) > budget {
			return nil, false
		}
		return encoded, true
	}

	// First try keeping all symbols with source stripped (without changing
	// single-page risk order when the page is not split).
	if encoded, ok := buildCandidate(pageSyms); ok {
		return encoded, true
	}
	if resortsToPathOnSplit {
		slices.SortFunc(entries, func(a, b fileEntry) int {
			ap, _ := a.group["file_path"].(string)
			bp, _ := b.group["file_path"].(string)
			return strings.Compare(ap, bp)
		})
		if hint.pathNextOffset == nil || hint.pathOmittedFiles == nil || len(hint.pathOrderedSyms) != pageSyms {
			return nil, false
		}
		nextOffsetForKept = hint.pathNextOffset
		omittedFilesForKept = hint.pathOmittedFiles
		orderedSyms = hint.pathOrderedSyms
	}
	// Binary-search the largest symbol prefix [0..pageSyms-1] that fits.
	lo, hi := 0, pageSyms-1
	var best []byte
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if encoded, ok := buildCandidate(mid); ok {
			best = encoded
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best, len(best) > 0
}

func fitToolFreshnessBudget(ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult) *mcp.CallToolResult {
	return fitToolFreshnessBudgetWithMode(nil, ctx, req, res, 0, false)
}

func (s *Server) fitToolFreshnessBudgetForServer(ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult) *mcp.CallToolResult {
	isTextRead := s != nil && (req.Params.Name == "read_file" || req.Params.Name == "search_text") && s.useTextReadFormat(ctx, req)
	capOverride := 0
	if isTextRead {
		if _, reserved := ctx.Value(toolFreshnessBudgetKey{}).(toolFreshnessBudget); !reserved {
			capOverride = s.effectiveToolBudget(ctx, req.Params.Name, req)
		}
	}
	return fitToolFreshnessBudgetWithMode(s, ctx, req, res, capOverride, isTextRead)
}

func isLeadingRiderLine(line string) bool {
	return strings.HasPrefix(line, "view: ") ||
		strings.HasPrefix(line, "file: ") ||
		strings.HasPrefix(line, "relations: ") ||
		strings.HasPrefix(line, "derived: ") ||
		strings.HasPrefix(line, "declarations: ") ||
		strings.HasPrefix(line, "warming: ")
}

func fitToolFreshnessBudgetWithMode(s *Server, ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult, capOverride int, textLineMode bool) *mcp.CallToolResult {
	tb, reserved := ctx.Value(toolFreshnessBudgetKey{}).(toolFreshnessBudget)
	budget := 0
	if reserved {
		budget = tb.cap
	} else if capOverride > 0 {
		budget = capOverride
	} else {
		budget = effectiveBudget(req)
	}
	body, ok := singleTextContent(res)
	if !ok || budget <= 0 || len(body) <= budget {
		return res
	}
	if impactFilesFromContext(ctx) != nil && !res.IsError {
		// A late freshness label cannot be paid for by dropping file verdicts.
		return responseBudgetError(len(body), budget)
	}
	var fields map[string]any
	if json.Unmarshal([]byte(body), &fields) == nil && fields != nil {
		rider, labelled := fields["freshness"].(map[string]any)
		if !labelled && !reviewPackWithTiers(req) {
			return res
		}
		// The final budget pass may drop the file body but retain freshness.
		if req.Params.Name == "read_file" {
			delete(rider, "content_freshness")
		}
		// Step 1a: shed bulky optional pending_files before sacrificing any result rows.
		if _, hasPending := rider["pending_files"]; hasPending {
			strippedRider := maps.Clone(rider)
			delete(strippedRider, "pending_files")
			fields["freshness"] = strippedRider
			rider = strippedRider
			if encoded, err := json.Marshal(fields); err == nil && len(encoded) <= budget {
				return rebuildTextResult(res, string(encoded))
			}
		}
		// Step 1b: compact late stale_files/missing_files while preserving CLI drift detection.
		staleArr, hasStale := rider["stale_files"].([]any)
		missingArr, hasMissing := rider["missing_files"].([]any)
		if hasStale || hasMissing {
			compactDriftEntries := func(items []any) []map[string]any {
				out := make([]map[string]any, 0, len(items))
				for _, item := range items {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					entry := make(map[string]any, 2)
					if f, ok := m["file"]; ok {
						entry["file"] = f
					}
					if r, ok := m["repo"]; ok {
						entry["repo"] = r
					}
					out = append(out, entry)
				}
				return out
			}
			stage1 := maps.Clone(rider)
			if hasStale {
				stage1["stale_files"] = compactDriftEntries(staleArr)
			}
			if hasMissing {
				stage1["missing_files"] = compactDriftEntries(missingArr)
			}
			fields["freshness"] = stage1
			rider = stage1
			if encoded, err := json.Marshal(fields); err == nil && len(encoded) <= budget {
				return rebuildTextResult(res, string(encoded))
			}
			stage2 := maps.Clone(rider)
			delete(stage2, "stale_files")
			delete(stage2, "missing_files")
			delete(stage2, "stale_hint")
			delete(stage2, "missing_hint")
			delete(stage2, "stale_file_count")
			delete(stage2, "missing_file_count")
			if len(staleArr) > 0 {
				stage2["stale"] = true
			}
			if len(missingArr) > 0 {
				stage2["missing"] = true
			}
			driftCount := len(staleArr) + len(missingArr)
			existingCount := 0
			switch v := stage2["pending_file_count"].(type) {
			case float64:
				existingCount = int(v)
			case int:
				existingCount = v
			}
			if existingCount < driftCount {
				existingCount = driftCount
			}
			if existingCount > 0 {
				stage2["pending_file_count"] = existingCount
			}
			fields["freshness"] = stage2
			rider = stage2
			if encoded, err := json.Marshal(fields); err == nil && len(encoded) <= budget {
				return rebuildTextResult(res, string(encoded))
			}
		}
		// Step 1c: shed verbose optional worktree layer prose/lists (keeping layer_file_count
		// and mandatory view identity) before trimming rows or refusing committed pages.
		if _, hasNote := rider["layer_note"]; hasNote {
			strippedRider := maps.Clone(rider)
			delete(strippedRider, "layer_note")
			fields["freshness"] = strippedRider
			rider = strippedRider
			if encoded, err := json.Marshal(fields); err == nil && len(encoded) <= budget {
				return rebuildTextResult(res, string(encoded))
			}
		}
		if _, hasLayerFiles := rider["layer_files"]; hasLayerFiles {
			if _, hasLayerCount := rider["layer_file_count"]; hasLayerCount {
				strippedRider := maps.Clone(rider)
				delete(strippedRider, "layer_files")
				fields["freshness"] = strippedRider
				rider = strippedRider
				if encoded, err := json.Marshal(fields); err == nil && len(encoded) <= budget {
					return rebuildTextResult(res, string(encoded))
				}
			}
		}
		if reviewPackWithTiers(req) && fields["pack"] != nil {
			return fitReviewPackJSON(ctx, req, res, fields, budget)
		}
		// Never generically discard committed v:2 search_symbols rows; diff_context trims
		// trailing symbols cleanly with an adjusted cursor before falling back.
		if isCommittedSymbolPage(req, fields) {
			encoded, _ := json.Marshal(fields)
			return responseBudgetError(len(encoded), budget)
		}
		if req.Params.Name == "review_patch" {
			// The cursor commits to the exact bytes delivered, even inside a line.
			return responseBudgetError(len(body), budget)
		}
		if req.Params.Name == "diff_context" {
			if encoded, ok := fitDiffContextFreshnessJSON(ctx, fields, req, budget); ok {
				return rebuildTextResult(res, string(encoded))
			}
			return mcp.NewToolResultError("freshness exceeds max_bytes")
		} else if key := offsetCursorListKey(ctx, req, fields); key != "" {
			// Step 2: offset-paginated tools reuse the unified prefix fitter so next_cursor stays exact.
			reserve := tokenBudgetDecorationReserve(req)
			decorate := reserve == 0 || reserve < budget
			fitted, _ := fitOffsetPaginatedPayload(ctx, fields, req, key, decodeCursor(req.GetString("cursor", "")), budget, nil, decorate, false)
			if needed, empty := emptiedRoutesPage(fields, fitted, false); empty {
				return responseBudgetError(needed, budget)
			}
			if encoded, err := json.Marshal(fitted); err == nil && len(encoded) <= budget {
				return rebuildTextResult(res, string(encoded))
			}
		} else {
			fitted, _ := applyBudget(fields, budget)
			if encoded, err := json.Marshal(fitted); err == nil && len(encoded) <= budget {
				return rebuildTextResult(res, string(encoded))
			}
		}
		// Step 3: wrapped text JSON fallback.
		if wrapped, ok := fitWrappedTextJSON(fields, budget); ok {
			return rebuildTextResult(res, string(wrapped))
		}
		// Step 4: drop the largest values, keeping small answer fields such as
		// a verdict or a count next to the compact freshness metadata.
		if !hasCursorPaging(ctx, req, fields) {
			if encoded, ok := dropLargestFields(fields, budget); ok {
				return rebuildTextResult(res, string(encoded))
			}
		}
		// Step 5: indivisible scalar fallback keeping compact freshness metadata.
		minimal := map[string]any{"freshness": maps.Clone(rider), budgetTruncatedKey: true}
		minimalRider := minimal["freshness"].(map[string]any)
		delete(minimalRider, "pending_files")
		encoded, err := json.Marshal(minimal)
		if err == nil && len(encoded) <= budget {
			return rebuildTextResult(res, string(encoded))
		}
		return responseBudgetError(len(encoded), budget)
	}
	if req.Params.Name == "review_patch" {
		return responseBudgetError(len(body), budget)
	}
	if strings.HasPrefix(body, wire.Tag) {
		var trimmed []byte
		if reviewPackWithTiers(req) {
			trimmed = trimReviewPackGCX([]byte(body), budget)
		} else {
			trimmed = trimGCXSections([]byte(body), budget, true)
		}
		if len(trimmed) <= budget {
			return rebuildTextResult(res, string(trimmed))
		}
		return responseBudgetError(len(trimmed), budget)
	}
	isTextRead := strings.EqualFold(req.GetString("format", ""), "text") || textLineMode || tb.textLineMode
	var riderPrefix, rest string
	if isTextRead {
		riderPrefix, rest = splitLeadingRiderPrefix(body)
	} else if line, tail, hasNL := strings.Cut(body, "\n"); strings.HasPrefix(line, "file: ") || strings.HasPrefix(line, "relations: ") || strings.HasPrefix(line, "derived: ") {
		if hasNL {
			riderPrefix, rest = line+"\n", tail
		} else {
			riderPrefix = line
		}
	}
	if riderPrefix == "" {
		return res
	}
	if isCompact(req) || isTextRead {
		locContract := hasLocalizationContract(res)
		if len(riderPrefix) > budget {
			if locContract {
				if _, trailing := splitTrailingLocalizationContract(rest); trailing != "" {
					return replaceFirstTextContent(res, riderPrefix+trailing)
				}
			}
			return replaceFirstTextContent(res, trimTextToBudget(body, budget))
		}
		if rest == "" {
			return replaceFirstTextContent(res, riderPrefix)
		}
		avail := max(0, budget-len(riderPrefix))
		if isTextRead {
			if trimmed, ok := s.trimRenderedTextReadOrSearch(ctx, req, res, rest, avail, budget); ok {
				return replaceFirstTextContent(res, riderPrefix+trimmed)
			}
		}
		if locContract {
			if core, trailing := splitTrailingLocalizationContract(rest); trailing != "" {
				if strings.HasPrefix(core, "path: ") || strings.HasPrefix(core, "query: ") {
					collapsed := collapseRenderedTextToZeroRows(core)
					return replaceFirstTextContent(res, riderPrefix+collapsed+trailing)
				}
				if innerAvail := max(0, avail-len(trailing)); innerAvail > 0 {
					return replaceFirstTextContent(res, riderPrefix+trimTextToBudget(core, innerAvail)+trailing)
				}
				return replaceFirstTextContent(res, riderPrefix+trailing)
			}
		}
		return replaceFirstTextContent(res, riderPrefix+trimTextToBudget(rest, avail))
	}
	// TOON has no generic byte-cut operation. A newly admitted gap may have
	// outgrown the reservation; return a labelled refusal rather than a torn table.
	firstLine := strings.TrimSuffix(riderPrefix, "\n")
	if i := strings.IndexByte(firstLine, '\n'); i >= 0 {
		firstLine = firstLine[:i]
	}
	if len(firstLine) <= budget {
		return mcp.NewToolResultError(firstLine)
	}
	return responseBudgetError(len(body), budget)
}

// responseBudgetError refuses a reply that no trim can bring under the cap,
// naming the size that would work.
func responseBudgetError(needed, budget int) *mcp.CallToolResult {
	return mcp.NewToolResultError(fmt.Sprintf(
		"response does not fit the output budget of %d bytes; retry with max_bytes of at least %d, or 0 for no limit", budget, needed))
}

// keptWhenDroppingFields are the fields dropLargestFields never removes: the
// answer's verdict, the flags whose absence reads as "false", and the offset
// paging fields, which must describe the rows actually sent.
var keptWhenDroppingFields = map[string]bool{
	"freshness": true, budgetTruncatedKey: true,
	"risk": true, "verdict": true, "total_affected": true,
	"complete": true, "truncated": true, "lower_bound": true,
	"unverified_parameter_type": true, "unresolved_dispatch": true,
	"by_depth_offset": true, "by_depth_returned": true, "by_depth_truncated": true,
}

// hasCursorPaging reports whether a reply continues through next_cursor. Its
// cursor points past the page, so the page's rows may only be cut by a fitter
// that also moves the cursor.
func hasCursorPaging(ctx context.Context, req mcp.CallToolRequest, fields map[string]any) bool {
	_, hasNext := fields["next_cursor"]
	return hasNext || req.Params.Name == "diff_context" || offsetCursorListKey(ctx, req, fields) != ""
}

// dropLargestFields removes the largest top-level values until the object
// fits, and lists what it removed in _omitted_fields. It gives up when only
// keptWhenDroppingFields are left. Not for cursor-paged replies.
func dropLargestFields(fields map[string]any, budget int) ([]byte, bool) {
	type field struct {
		key  string
		size int
	}
	kept := maps.Clone(fields)
	kept[budgetTruncatedKey] = true
	var droppable []field
	for key, value := range kept {
		if keptWhenDroppingFields[key] {
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, false
		}
		droppable = append(droppable, field{key, len(encoded)})
	}
	slices.SortFunc(droppable, func(a, b field) int {
		return cmp.Or(cmp.Compare(b.size, a.size), strings.Compare(a.key, b.key))
	})
	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil, false
	}
	// remaining excludes what _omitted_fields adds, so it never overstates.
	remaining := len(encoded)
	omitted := make([]string, 0, len(droppable))
	for _, f := range droppable {
		delete(kept, f.key)
		remaining -= len(f.key) + f.size + len(`"":,`)
		omitted = append(omitted, f.key)
		if f.key == "by_depth" {
			// None of the page's rows are sent: continue from the same offset.
			if _, paged := kept["by_depth_offset"]; !paged {
				kept["by_depth_offset"] = 0
			}
			kept["by_depth_returned"] = 0
			kept["by_depth_truncated"] = true
		}
		if remaining > budget {
			continue
		}
		kept["_omitted_fields"] = omitted
		if encoded, err := json.Marshal(kept); err == nil && len(encoded) <= budget {
			return encoded, true
		}
	}
	return nil, false
}

// waitsForLabelledVerdict names the relation consumers that still answer, with
// a pending label, when their require_fresh wait expires.
func waitsForLabelledVerdict(name string) bool {
	return name == "verify_change" || name == "get_edit_plan" || name == "get_test_targets"
}

// withConsumerWaitDeadline fixes one deadline for the wait before such a
// consumer's handler and the one inside it, so that a request without a
// wait_deadline does not wait its default budget twice.
func withConsumerWaitDeadline(ctx context.Context, name string, freshness requestFreshness) context.Context {
	if !freshness.requireFresh || !waitsForLabelledVerdict(name) {
		return ctx
	}
	return context.WithValue(ctx, freshSymbolDeadlineKey{}, freshness.effectiveDeadline(time.Now(), ctx))
}

func (s *Server) awaitWatchedFreshness(ctx context.Context, name string, req mcp.CallToolRequest, freshness requestFreshness) *mcp.CallToolResult {
	// These relation consumers own their scoped wait after lowering targets.
	if name == "change_contract" || name == "preview_edit" {
		return nil
	}
	// An expired request yields these consumers' labelled verdict, not a
	// pre-handler refusal.
	labelled := waitsForLabelledVerdict(name)
	view := requestViewFromContext(ctx)
	if !freshness.requireFresh || view != nil && view.readsOwnCheckout() {
		return nil
	}
	if _, ok := s.currentWatcher().(interface {
		TierPaths() map[string]indexer.MutationTierState
	}); !ok {
		return nil
	}
	scope, ids, files := loweredFreshnessTargets(ctx, name, req)
	if scope == "" {
		return nil
	}
	if freshness.scope != "" {
		scope = freshness.scope
	}
	if labelled {
		for i := range ids {
			ids[i] = s.resolveSymbolID(ctx, ids[i])
		}
	}
	started := time.Now()
	deadline := freshness.effectiveDeadline(started, ctx)
	// A facade call can wait in the middleware and again before its leaf. The
	// second outcome replaces the first, so it carries the time of both.
	waitedSoFar := func() time.Duration {
		waited := time.Since(started)
		total := recordProjectedWatchedWait(ctx, waited)
		if prior := view.freshnessOutcome(); prior != nil {
			total = max(total, prior.waited+waited)
		}
		return total
	}
	// end closes a wait that did not reach its scope. Labelled consumers record
	// how it ended and go on to their handler.
	end := func(label relationFreshness) *mcp.CallToolResult {
		label.waited = waitedSoFar()
		if !labelled {
			return label.requireFreshError()
		}
		reason := freshnessWaitEnd(ctx, false)
		if label.state == "failed" {
			reason = "graph_failed"
		}
		if view != nil {
			view.mu.Lock()
			view.freshness = &requestFreshnessOutcome{reason: reason, deadline: deadline, waited: label.waited}
			view.mu.Unlock()
		}
		return nil
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		label := s.freshnessFor(ctx, scope, ids, files)
		if label.state == "" {
			waited := waitedSoFar()
			if view != nil {
				view.mu.Lock()
				view.freshness = &requestFreshnessOutcome{fresh: true, deadline: deadline, waited: waited}
				view.mu.Unlock()
			}
			return nil
		}
		if label.state == "failed" || !time.Now().Before(deadline) {
			return end(label)
		}
		if labelled {
			// Only a call that has to wait gives its dispatch slot back. With
			// nothing pending, the handler's walk stays under the cap.
			releaseDispatchSlot(ctx)
		}
		if hook := s.freshnessWaitHook; hook != nil {
			hook()
		}
		select {
		case <-label.changed:
		case <-ticker.C:
		case <-ctx.Done():
			return end(label)
		}
	}
}

func (f relationFreshness) apply(result map[string]any) {
	if f.backgroundMissing {
		result["background_admission"] = "unavailable"
		result["background_state"] = "pending"
	}
	if f.projected {
		result["file_view"] = "projected"
		result["readback_exact"] = true
	}
	if f.state == "" {
		return
	}
	if f.state != "fresh" {
		result["complete"] = false
	}
	result["graph_freshness"] = f.state
	if f.state == "pending" && f.fileReason != "" {
		result["file_reason"] = f.fileReason
	}
	if f.state == "pending" && f.storeBusy {
		result["reason"] = "store_busy"
	} else if f.state == "pending" && f.publishing {
		result["reason"] = "publication_in_flight"
	} else if f.state == "pending" && len(f.files) == 0 && f.workspacePending {
		result["reason"] = "workspace_relations_pending"
	}
	scope := f.scope
	if scope == "" {
		scope = "relations"
	}
	result["freshness_scope"] = scope
	result["pending_file_count"] = len(f.files)
	result["pending_files"] = f.files[:min(maxLabelledPendingFiles, len(f.files))]
	if f.state == "failed" {
		result["recovery_hint"] = mutationFreshnessRecoveryHint()
	}
}

func (f relationFreshness) decorate(res *mcp.CallToolResult) *mcp.CallToolResult {
	if f.state == "" && !f.projected || res == nil || res.IsError {
		return res
	}
	body, ok := singleTextContent(res)
	if !ok || strings.HasPrefix(strings.TrimSpace(body), "{") {
		return res
	}
	fields := make(map[string]any)
	f.apply(fields)
	return renderFreshnessLine(res, fields)
}

func appendSourceFreshness(fields map[string]any, view *requestView) {
	fields["graph_freshness"] = "unknown"
	if view.sourceGraphPending {
		fields["graph_freshness"] = "pending"
	}
}

func attachReceiptTiers(payload map[string]any, receipt *mutationReceipt) {
	if receipt == nil || receipt.ticket == nil {
		return
	}
	attachMutationTierState(payload, receipt.ticket.TierState())
}

// Mutation status and source ACKs render the same immutable producer snapshot.
func attachMutationTierState(payload map[string]any, tiers indexer.MutationTierState) {
	for _, key := range []string{"tier_state", "ack_at", "file_graph_at", "relations_at", "derived_at"} {
		delete(payload, key)
	}
	if tiers.AckAt.IsZero() {
		return
	}
	for key, at := range map[string]time.Time{
		"ack_at": tiers.AckAt, "file_graph_at": tiers.FileGraphAt,
		"relations_at": tiers.RelationsAt, "derived_at": tiers.DerivedAt,
	} {
		if !at.IsZero() {
			payload[key] = at.UTC().Format(time.RFC3339Nano)
		}
	}
	states := make(map[string]string, 3)
	for name, at := range map[string]time.Time{"file_graph": tiers.FileGraphAt, "relations": tiers.RelationsAt, "derived": tiers.DerivedAt} {
		state := "pending"
		if !at.IsZero() {
			state = "fresh"
		}
		if tiers.Failed {
			state = "failed"
		} else if tiers.Superseded {
			state = "superseded"
		} else if name == "derived" && tiers.Partial {
			state = "partial"
		}
		states[name] = state
	}
	payload["tier_state"] = states
}

// shortFreshSHA trims a git SHA to 12 chars for the rider.
func shortFreshSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// File exactness is physical projection evidence, independent of the ticket's
// graph/relations/derived producer. Copy the map so cached ACK snapshots remain
// immutable when a later replay observes a replacement or invalidation.
func attachMutationFileTier(payload map[string]any, exact bool) {
	states := make(map[string]string, 4)
	if previous, ok := payload["tier_state"].(map[string]string); ok {
		for key, value := range previous {
			states[key] = value
		}
	}
	states["file"] = "pending"
	if exact {
		states["file"] = "fresh"
	}
	payload["tier_state"] = states
}

// freshnessRefusalResult renders a strict refusal as a tool result with
// its public text unchanged — first content block, error code prefix and
// all. The deadline-exceeded and publication-failed outcomes additionally
// carry additive _meta.freshness evidence (graph_freshness, fresh_reason,
// and the wait's own deadline/elapsed when known) so a client on a
// transport that preserves _meta can classify on fields instead of
// prose; every other error keeps exactly the plain result it had.
func freshnessRefusalResult(err error) *mcp.CallToolResult {
	res := mcp.NewToolResultError(err.Error())
	var refusal *freshnessRefusalError
	if !errors.As(err, &refusal) {
		return res
	}
	fields := map[string]any{"waited_ms": refusal.waited.Milliseconds()}
	switch refusal.reason {
	case freshReasonDeadlineExceeded:
		fields["graph_freshness"] = "pending"
		fields["fresh_reason"] = refusal.reason
		if !refusal.waitDeadline.IsZero() {
			fields["wait_deadline"] = refusal.waitDeadline.UTC().Format(time.RFC3339)
		}
	case freshReasonPublicationFailed:
		fields["graph_freshness"] = "failed"
		fields["fresh_reason"] = refusal.reason
	default:
		return res
	}
	return mergeFreshnessResultMeta(res, fields)
}
