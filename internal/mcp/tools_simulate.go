package mcp

// preview_edit and simulate_chain (H1 — speculative execution /
// simulation sessions). These tools sit on top of the per-session
// overlay substrate (overlay.go, overlay_view.go, tools_overlay*.go)
// and answer "what would change if I applied this WorkspaceEdit?" —
// per-symbol caller / implementor / dependent deltas, graph blast
// radius, and LSP diagnostics — without ever mutating disk or the
// base graph.
//
// preview_edit is the single-shot form: one WorkspaceEdit in, one
// before/after report out. The simulation runs against an ephemeral
// overlay layer constructed for this single tool call and never
// persists past the response.
//
// simulate_chain is the iterative form: a sequence of WorkspaceEdits
// applied in order, with per-step impact, cumulative impact, and an
// optional `keep: true` that promotes the simulation into a real
// overlay session bound to the caller's MCP session — so the user
// can preview, then commit (write_workspace_edit / overlay flush)
// or discard (overlay_drop). Chains can also inherit from the
// caller's already-attached overlay (`inherit_overlay: true`) so a
// user can keep iterating on top of in-flight buffer state.
//
// Both tools accept a standard LSP WorkspaceEdit shape (changes /
// documentChanges with TextEdits) so any frontier-model agent that
// already produces WorkspaceEdits for code actions can speculate on
// them without a bespoke format. New files are modeled as a
// WorkspaceEdit whose `changes[uri]` opens with a full-file insert
// against an absent target.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/lspuri"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// registerSimulationTools wires preview_edit and simulate_chain. Both
// are registered without the overlay-injecting middleware (they
// manage their own simulation views) but they DO honour an existing
// session overlay when `inherit_overlay: true` is set on the chain
// form. We register through addControlTool: it keeps safety, gating, and
// telemetry middleware but skips automatic overlay injection because these
// tools compose their own simulation views explicitly.
func (s *Server) registerSimulationTools() {
	s.addControlTool(
		mcp.NewTool("preview_edit",
			mcp.WithDescription("Speculatively apply one WorkspaceEdit (LSP-shaped: `changes` or `documentChanges`) to a fresh shadow view on top of the base graph, then return the impact — touched files, before/after symbol surfaces, broken callers, broken interface implementors, suggested test targets, and (when the LSP server for the language is running) the diagnostics that the change would produce. Disk is never written; the base graph is never mutated. The shadow view is built per call and discarded with the response. Useful when you want to know if a refactor is safe before staging it."),
			mcp.WithString("workspace_edit", mcp.Required(), mcp.Description("LSP WorkspaceEdit as a JSON string. Either `{\"changes\": {uri: [TextEdit, ...], ...}}` or `{\"documentChanges\": [{\"textDocument\": {\"uri\": \"...\"}, \"edits\": [TextEdit, ...]}, ...]}`. TextEdit is `{\"range\": {\"start\": {\"line\": N, \"character\": M}, \"end\": {...}}, \"newText\": \"...\"}` with 0-indexed line/char. URIs can be `file://`, absolute paths, or repo-relative paths.")),
			mcp.WithBoolean("inherit_overlay", mcp.Description("When true, apply the edit on top of the caller's current overlay (if any) instead of pristine base. Default false. Use this to preview an edit on top of unsaved editor buffers.")),
			mcp.WithBoolean("diagnostics", mcp.Description("Run LSP diagnostics on every touched file in the simulated view and include them in the response. Default true. Set to false to skip the LSP round-trip when you only care about the graph delta.")),
			mcp.WithNumber("diagnostics_timeout_ms", mcp.Description("How long to wait for the LSP server to publish diagnostics after the simulated didChange (default 1500ms). Tighten when latency matters; loosen for cold language servers.")),
		),
		s.handlePreviewEdit,
	)
	s.addControlTool(
		mcp.NewTool("simulate_chain",
			mcp.WithDescription("Apply an ordered sequence of WorkspaceEdits to a fresh shadow view, accumulating overlay state between steps. Returns per-step impact (touched files, broken callers, broken implementors, diagnostics delta vs the previous step) and a cumulative impact rollup at the end. Disk is never written. Useful for previewing multi-step refactors where each step depends on the previous step's result (rename → fix callers → adjust signature, etc.). Pass `keep: true` to persist the final state as an editor overlay session — the response then includes `overlay_session_id` and the caller can `overlay_push` / `overlay_drop` / `compare_with_overlay` from there, or eventually write the changes to disk."),
			mcp.WithString("steps", mcp.Required(), mcp.Description("JSON array of LSP WorkspaceEdit objects, applied in order. Each step's edits are layered on top of the prior step's simulated state. An empty array is rejected; pass a single-element array for trivial chains.")),
			mcp.WithBoolean("inherit_overlay", mcp.Description("When true, start the simulation from the caller's current overlay (if any) instead of pristine base. Default false.")),
			mcp.WithBoolean("keep", mcp.Description("When true, the final simulated overlay is committed into a real overlay session bound to the calling MCP session and the response carries `overlay_session_id`. Default false — the simulation is fully discarded with the response. Mutually compatible with `inherit_overlay`: with both set, the final overlay replaces the inherited one. Has no effect when the calling context has no MCP session.")),
			mcp.WithBoolean("diagnostics", mcp.Description("Run LSP diagnostics on every touched file at each step and include the delta in the per-step output. Default true.")),
			mcp.WithNumber("diagnostics_timeout_ms", mcp.Description("Per-step LSP diagnostics wait (default 1500ms).")),
			mcp.WithBoolean("stop_on_error", mcp.Description("When true (default), the chain aborts as soon as a step introduces a new ERROR-severity diagnostic that wasn't there before. The response carries everything up to and including the failing step plus a `stopped_at` index. Set false to evaluate the chain in full regardless of intermediate errors.")),
		),
		s.handleSimulateChain,
	)
}

// ---------------------------------------------------------------------------
// preview_edit
// ---------------------------------------------------------------------------

func (s *Server) handlePreviewEdit(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s == nil || s.graph == nil {
		return mcp.NewToolResultError("simulation engine: server not fully initialised"), nil
	}
	raw, err := req.RequireString("workspace_edit")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	edit, parseErr := parseWorkspaceEdit(raw)
	if parseErr != nil {
		return mcp.NewToolResultError("invalid workspace_edit: " + parseErr.Error()), nil
	}
	if isEmptyEdit(edit) {
		return mcp.NewToolResultError("workspace_edit contains no document changes"), nil
	}

	inherit := req.GetBool("inherit_overlay", false)
	wantDiag := req.GetBool("diagnostics", true)
	diagTimeout := time.Duration(req.GetInt("diagnostics_timeout_ms", 1500)) * time.Millisecond

	// Snapshot the unpublished edits before the simulation reads relations;
	// the symbols that scope the label are known only once it has run.
	gaps := s.laggingMutationReceipts(ctx)
	simulate := func(ctx context.Context) (simulationStep, map[string]any, error) {
		sim, err := s.buildSimulation(ctx, []lsp.WorkspaceEdit{edit}, inherit)
		if err != nil {
			return simulationStep{}, nil, err
		}
		step := sim.steps[0]
		result := step.report()
		result["overlay_paths"] = sim.coveredPaths
		if wantDiag {
			diags := s.simulateDiagnostics(ctx, sim, step.touchedFiles, diagTimeout)
			result["diagnostics"] = diags
			result["diagnostics_summary"] = summariseDiagnostics(diags)
		}
		return step, result, ctx.Err()
	}
	step, result, err := simulate(ctx)
	if err != nil {
		return changeLoweringError(ctx, err)
	}

	// Scope both the wait and its label to the same pre-edit declarations
	// we walked, never the spelling of a removed binding.
	freshness := takeRequestFreshness(&req)
	behind := freshness.requireFresh &&
		s.labelRelations(ctx, gaps, step.impactSeeds, step.graphPaths).state != ""
	waitStarted := time.Now()
	if err := s.awaitConsumerFreshness(ctx, req, "relations", step.impactSeeds, step.graphPaths, time.Time{}); err != nil {
		return nil, err
	}
	waited := time.Since(waitStarted)
	// As in handleChangeContract: an edit that was unpublished during the
	// simulation and is published now can add callers, so simulate again.
	if behind && s.freshnessFor(ctx, "relations", step.impactSeeds, step.graphPaths).state == "" {
		var release func()
		ctx, gaps, release = s.renewReadEvidence(ctx, req)
		defer release()
		if step, result, err = simulate(ctx); err != nil {
			return changeLoweringError(ctx, err)
		}
	}
	label := s.labelRelations(ctx, gaps, step.impactSeeds, step.graphPaths)
	label.apply(result)
	res := mcp.NewToolResultText(jsonOK(result))
	if freshness.requireFresh && label.state == "" && step.issues == 0 {
		res = s.proveConsumerFreshness(ctx, req, freshness, step.impactSeeds, step.graphPaths, waited, res)
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// simulate_chain
// ---------------------------------------------------------------------------

func (s *Server) handleSimulateChain(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s == nil || s.graph == nil {
		return mcp.NewToolResultError("simulation engine: server not fully initialised"), nil
	}
	rawSteps, err := req.RequireString("steps")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if len(rawSteps) > overlaySimulationInputMaxBytes {
		return mcp.NewToolResultError(fmt.Sprintf("steps input exceeds limit %d bytes", overlaySimulationInputMaxBytes)), nil
	}
	var rawEdits []json.RawMessage
	if err := json.Unmarshal([]byte(rawSteps), &rawEdits); err != nil {
		return mcp.NewToolResultError("steps must be a JSON array of WorkspaceEdit objects: " + err.Error()), nil
	}
	if len(rawEdits) == 0 {
		return mcp.NewToolResultError("steps array is empty — pass at least one WorkspaceEdit"), nil
	}
	if len(rawEdits) > overlaySimulationMaxSteps {
		return mcp.NewToolResultError(fmt.Sprintf("steps exceed limit %d", overlaySimulationMaxSteps)), nil
	}
	edits := make([]lsp.WorkspaceEdit, 0, len(rawEdits))
	for i, raw := range rawEdits {
		edit, parseErr := parseWorkspaceEdit(string(raw))
		if parseErr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("step %d: invalid workspace_edit: %v", i, parseErr)), nil
		}
		if isEmptyEdit(edit) {
			return mcp.NewToolResultError(fmt.Sprintf("step %d: workspace_edit contains no document changes", i)), nil
		}
		edits = append(edits, edit)
	}

	inherit := req.GetBool("inherit_overlay", false)
	keep := req.GetBool("keep", false)
	wantDiag := req.GetBool("diagnostics", true)
	stopOnError := req.GetBool("stop_on_error", true)
	diagTimeout := time.Duration(req.GetInt("diagnostics_timeout_ms", 1500)) * time.Millisecond

	chain := simulationChainReport{stopOnError: stopOnError, stoppedAt: -1}
	if wantDiag {
		chain.diagnose = func(sim *simulation, i int) []map[string]any {
			return s.simulateDiagnosticsAtStep(ctx, sim, i, sim.steps[i].touchedFiles, diagTimeout)
		}
	}
	sim, simErr := s.simulateSteps(ctx, edits, inherit, &chain)
	if simErr != nil {
		if ctxErr := requestContextError(ctx, simErr); ctxErr != nil {
			return nil, ctxErr
		}
		return mcp.NewToolResultError(simErr.Error()), nil
	}

	result := map[string]any{
		"steps":           chain.steps,
		"total_steps":     len(edits),
		"applied_steps":   len(sim.steps),
		"stopped_at":      chain.stoppedAt,
		"overlay_paths":   sim.coveredPaths,
		"cumulative":      sim.cumulative,
		"inherit_overlay": inherit,
		"kept":            false,
	}
	sim.issues.apply(result)

	if keep {
		sessID, keepErr := s.persistSimulationOverlay(ctx, sim)
		if sessID != "" {
			// The snapshot is committed. A late cancellation must not hide it.
			result["kept"] = true
			result["overlay_session_id"] = sessID
		} else if err := ctx.Err(); err != nil {
			return nil, err
		} else if keepErr != nil {
			result["keep_error"] = keepErr.Error()
		}
	}

	return mcp.NewToolResultText(jsonOK(result)), nil
}

// ---------------------------------------------------------------------------
// simulation engine
// ---------------------------------------------------------------------------

// simulation is one speculative WorkspaceEdit sequence. It holds the
// post-step overlay snapshots (one per applied step) along with the
// per-step and cumulative impact rollups. Snapshots are
// []daemon.OverlayFile rather than parsed graph layers; the layer is
// rebuilt from snapshots on demand (so the impact pass and the
// optional `keep` promotion both read from the same source).
type simulation struct {
	// initial is the overlay state we start from — empty when not
	// inheriting, or a copy of the caller's current overlay files
	// when inherit_overlay=true. Snapshots in `snapshots` are
	// computed by applying each step on top of this base.
	initial []daemon.OverlayFile
	// steps holds per-step impact summaries, parallel to snapshots
	// (snapshots[i] is the overlay state AFTER step i applies).
	steps []simulationStep
	// snapshots is the post-step overlay state for each applied
	// step. snapshots[len-1] is the final cumulative state.
	snapshots [][]daemon.OverlayFile
	// coveredPaths is the union of every overlay path touched by
	// the simulation, sorted. Used by both the per-call response
	// and by `keep` to know which overlays to push.
	coveredPaths []string
	// cumulative is the post-final-step rollup of touched / added /
	// removed symbols across the whole chain.
	cumulative map[string]any
	issues     simulationIssues
}

type simulationStep struct {
	touchedFiles       []string
	graphPaths         []string // selected graph keys, including inherited buffers
	impactSeeds        []string // pre-edit declarations, not the raw inventory
	newFiles           []string
	deletedFiles       []string
	missingFiles       []string
	symbolsAdded       []string
	symbolsRemoved     []string
	symbolsRenamed     []map[string]string
	bindings           map[string]changedSymbolRef
	brokenCallers      []map[string]any
	brokenImplementors []map[string]any
	impact             *analysis.ImpactResult
	issues             simulationIssues
	deadline           time.Time
	testTargets        []string
	summary            string
}

// Keep added bindings in the change inventory even though they have no base node.
func (step *simulationStep) recordBinding(n *graph.Node) {
	if step.bindings == nil {
		step.bindings = make(map[string]changedSymbolRef)
	}
	step.bindings[n.ID] = refFromNode(n)
}

// Only steps that pass through this report can reach the cumulative result
// or keep. In particular, never build a later edit after a diagnostic stop.
type simulationChainReport struct {
	steps       []map[string]any
	diagnose    func(*simulation, int) []map[string]any
	previous    map[string]int
	stopOnError bool
	stoppedAt   int
}

func (r *simulationChainReport) record(sim *simulation, i int) bool {
	out := sim.steps[i].report()
	out["index"] = i
	r.steps = append(r.steps, out)
	if r.diagnose == nil {
		return false
	}
	diags := r.diagnose(sim, i)
	summary := summariseDiagnostics(diags)
	delta := make(map[string]int, len(summary))
	for sev, n := range r.previous {
		delta[sev] = -n
	}
	for sev, n := range summary {
		delta[sev] += n
	}
	r.previous = summary
	out["diagnostics"] = diags
	out["diagnostics_summary"] = summary
	out["diagnostics_delta"] = delta
	if r.stopOnError && delta["error"] > 0 {
		r.stoppedAt = i
		return true
	}
	return false
}

func (step *simulationStep) report() map[string]any {
	out := map[string]any{
		"touched_files":       step.touchedFiles,
		"new_files":           step.newFiles,
		"deleted_files":       step.deletedFiles,
		"missing_files":       step.missingFiles,
		"symbols_added":       step.symbolsAdded,
		"symbols_removed":     step.symbolsRemoved,
		"symbols_renamed":     step.symbolsRenamed,
		"broken_callers":      step.brokenCallers,
		"broken_implementors": step.brokenImplementors,
		"test_targets":        step.testTargets,
		"summary":             step.summary,
	}
	step.issues.apply(out)
	var impact map[string]any
	if result := step.impact; result != nil {
		impact = map[string]any{
			"assessed":          true,
			"risk":              result.Risk,
			"summary":           result.Summary,
			"total_affected":    result.TotalAffected,
			"by_depth":          result.ByDepth,
			"test_files":        result.TestFiles,
			"cross_repo_impact": result.CrossRepoImpact,
		}
		applyImpactStatus(impact, result)
	} else if step.issues != 0 {
		impact = map[string]any{"assessed": false, "risk": riskUnknown, "summary": "Impact not assessed"}
	}
	if step.issues != 0 {
		step.issues.apply(impact)
		impact["summary"] = fmt.Sprintf("%s — partial: %s", impact["summary"], strings.Join(step.issues.reasons(), "; "))
	}
	out["impact"] = impact
	return out
}

// buildSimulation runs every step without diagnostics or promotion.
func (s *Server) buildSimulation(ctx context.Context, edits []lsp.WorkspaceEdit, inherit bool) (*simulation, error) {
	return s.simulateSteps(ctx, edits, inherit, nil)
}

func (s *Server) simulateSteps(ctx context.Context, edits []lsp.WorkspaceEdit, inherit bool, report *simulationChainReport) (*simulation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(edits) > overlaySimulationMaxSteps {
		return nil, fmt.Errorf("simulation steps exceed limit %d", overlaySimulationMaxSteps)
	}
	sim := &simulation{}
	current := map[string]daemon.OverlayFile{}

	if inherit {
		if sessID := OverlayCohortIDFromContext(ctx); sessID != "" && s.overlays != nil && s.overlays.Has(sessID) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			_, files, err := s.overlays.SnapshotForBounded(
				sessID,
				overlayRequestSnapshotMaxFiles,
				overlayRequestSnapshotMaxBytes,
			)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if err != nil {
				if !errors.Is(err, daemon.ErrSessionNotFound) {
					return nil, fmt.Errorf("inherit overlay snapshot: %w", err)
				}
			} else {
				for _, f := range files {
					abs, err := s.resolveOverlayRequestAbsPath(ctx, f.Path)
					if err != nil {
						return nil, fmt.Errorf("inherit overlay path: %w", err)
					}
					if abs == "" && !filepath.IsLocal(f.Path) {
						return nil, fmt.Errorf("inherit overlay path: %w", errPathEscape)
					}
					if abs != "" {
						if err := s.guardSymlinkWithinRepo(ctx, abs); err != nil {
							return nil, fmt.Errorf("inherit overlay path: %w", err)
						}
					}
					current[simulationPathKey(abs, f.Path)] = f
				}
				sim.initial = files
			}
		}
	}

	coveredSet := map[string]struct{}{}
	cumulativeAdded := map[string]struct{}{}
	cumulativeRemoved := map[string]struct{}{}
	cumulativeRenamed := map[string]string{} // oldID -> newID

	for stepIdx, edit := range edits {
		// 1. Resolve the WorkspaceEdit into per-file (absPath,
		//    overlayPath, newContent) tuples. Each tuple replaces
		//    `current[path]` for downstream steps.
		fileEdits, err := s.groupEditByFileCtx(ctx, edit)
		if err != nil {
			return nil, fmt.Errorf("step %d: %w", stepIdx, err)
		}

		step := simulationStep{}
		for _, fe := range fileEdits {
			// Current pre-edit content: prior step's overlay if
			// present, otherwise the on-disk file. Missing files
			// are treated as empty (the edit's new content seeds
			// a fresh file).
			key := simulationPathKey(fe.absPath, fe.overlayPath)
			// Keep the inherited spelling so keep=true replaces that buffer
			// even when a later edit addresses it by a different URI.
			path := fe.overlayPath
			if prior, ok := current[key]; ok {
				path = prior.Path
			}
			pre, hadPre, err := s.contentForSim(ctx, current, fe.absPath, key)
			if err != nil {
				return nil, fmt.Errorf("step %d: read pre-edit file %s: %w", stepIdx, fe.overlayPath, err)
			}

			if fe.deleted {
				current[key] = daemon.OverlayFile{
					Path:    path,
					Deleted: true,
				}
				step.touchedFiles = append(step.touchedFiles, fe.overlayPath)
				step.deletedFiles = append(step.deletedFiles, fe.overlayPath)
				coveredSet[fe.overlayPath] = struct{}{}
				continue
			}

			if !hadPre && len(fe.edits) > 0 {
				// New file from absent target: walk the edits in
				// document order and concatenate the newText
				// fragments. Range data is ignored for new-file
				// inserts (no offsets to map).
				var b strings.Builder
				for _, te := range fe.edits {
					b.WriteString(te.NewText)
				}
				current[key] = daemon.OverlayFile{
					Path:    path,
					Content: b.String(),
				}
				step.touchedFiles = append(step.touchedFiles, fe.overlayPath)
				step.newFiles = append(step.newFiles, fe.overlayPath)
				coveredSet[fe.overlayPath] = struct{}{}
				continue
			}

			// Apply LSP TextEdits to the pre-content. We reuse
			// the same offset arithmetic the production
			// apply_code_action path uses so simulation matches
			// commit semantics exactly.
			next, applyErr := applySimulationEdits([]byte(pre), fe.edits)
			if applyErr != nil {
				return nil, fmt.Errorf("step %d: apply edits to %s: %w", stepIdx, fe.overlayPath, applyErr)
			}
			current[key] = daemon.OverlayFile{
				Path:    path,
				Content: string(next),
			}
			step.touchedFiles = append(step.touchedFiles, fe.overlayPath)
			if !hadPre {
				step.missingFiles = append(step.missingFiles, fe.overlayPath)
			}
			coveredSet[fe.overlayPath] = struct{}{}
		}

		sort.Strings(step.touchedFiles)
		sort.Strings(step.newFiles)
		sort.Strings(step.deletedFiles)
		sort.Strings(step.missingFiles)

		// 2. Snapshot the overlay state at this step. Reject an oversized map
		// before allocating or retaining its sorted slice representation.
		if err := validateOverlayBuildMapEnvelope(current); err != nil {
			return nil, fmt.Errorf("step %d: overlay snapshot: %w", stepIdx, err)
		}
		snap := make([]daemon.OverlayFile, 0, len(current))
		for _, f := range current {
			snap = append(snap, f)
		}
		sort.Slice(snap, func(i, j int) bool { return snap[i].Path < snap[j].Path })
		sim.snapshots = append(sim.snapshots, snap)

		// 3. Compute graph impact for this step: build the layer,
		//    diff vs base, surface broken callers / implementors,
		//    rank test targets.
		before := make(map[string]*graph.Node)
		layer, paths, layerErr := s.constructOverlayLayerWithInventory(ctx, snap, before)
		if layerErr != nil {
			return nil, fmt.Errorf("step %d: overlay parse: %w", stepIdx, layerErr)
		}
		step.graphPaths = paths
		if len(paths) < len(snap) || layer == nil {
			step.issues |= simulationCoverage
		}
		if err := s.fillStepImpact(ctx, &step, layer, before); err != nil {
			return nil, err
		}

		for _, id := range step.symbolsAdded {
			cumulativeAdded[id] = struct{}{}
		}
		for _, id := range step.symbolsRemoved {
			cumulativeRemoved[id] = struct{}{}
		}
		for _, ren := range step.symbolsRenamed {
			if from, to := ren["from"], ren["to"]; from != "" {
				cumulativeRenamed[from] = to
			}
		}

		sim.issues |= step.issues
		sim.steps = append(sim.steps, step)
		stop := report != nil && report.record(sim, stepIdx)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if stop {
			break
		}
	}

	sim.coveredPaths = make([]string, 0, len(coveredSet))
	for p := range coveredSet {
		sim.coveredPaths = append(sim.coveredPaths, p)
	}
	sort.Strings(sim.coveredPaths)

	sim.cumulative = map[string]any{
		"symbols_added":   sortedSetKeys(cumulativeAdded),
		"symbols_removed": sortedSetKeys(cumulativeRemoved),
		"symbols_renamed": renameMapToSlice(cumulativeRenamed),
		"files_touched":   sim.coveredPaths,
	}
	sim.issues.apply(sim.cumulative)
	return sim, nil
}

// simulationLSPAnchorPath is the spelling of a simulated file that the
// language-server lookup must be keyed on: the owning repository's canonical
// checkout, never the routed worktree the bytes come from.
//
// A routed checkout is deliberately not a registered MultiIndexer root — that
// is why overlayOwnerAbsPath (overlay_view.go) exists at all — so
// workspaceRootFor (tools_lsp.go) matches it against no tracked repo and falls
// through to its last-resort "the file's own directory" arm. The router keys
// its provider cache on (spec, workspace), so passing the worktree spelling
// spawns one language server per touched DIRECTORY, each rooted below the
// module root and each answering with degraded or empty diagnostics, while the
// correctly-rooted server for that repository sits idle beside it.
//
// The bytes stay the view's: the caller opens, reads and restores the re-rooted
// path. Only the workspace the analysis runs in is anchored back. Identity for
// every request that selected no working copy of its own.
func (s *Server) simulationLSPAnchorPath(ctx context.Context, absPath string) string {
	if anchored := s.overlayOwnerAbsPath(ctx, absPath); anchored != "" {
		return anchored
	}
	return absPath
}

// These are gaps in the assessment, not errors constructing the edit. Keep
// uncertainty about which declarations changed separate from checks that
// stopped after the targets were already known.
type simulationIssues uint16

const (
	simulationCoverage simulationIssues = 1 << iota
	simulationInventory
	simulationOwnership
	simulationOwnershipCut
	simulationCallerCut
	simulationImplementors
	simulationImplementorCut
	simulationBudget
	simulationImpactCut
	simulationDispatch
	simulationPending
)

func (issues simulationIssues) unknownTargets() bool {
	return issues&(simulationCoverage|simulationInventory|simulationOwnership|simulationOwnershipCut) != 0
}

func (issues simulationIssues) truncated() bool {
	return issues&(simulationOwnershipCut|simulationCallerCut|simulationImplementorCut|simulationBudget|simulationImpactCut) != 0
}

func (issues simulationIssues) reasons() []string {
	var reasons []string
	for _, reason := range []struct {
		flag simulationIssues
		text string
	}{
		{simulationCoverage, "some overlay paths could not be analyzed"},
		{simulationInventory, "pre-edit symbol metadata unavailable for some comparisons"},
		{simulationOwnership, "parameter ownership missing, ambiguous or unavailable"},
		{simulationOwnershipCut, "parameter ownership scan limit reached"},
		{simulationCallerCut, "broken caller check truncated"},
		{simulationImplementors, "implementor evidence unavailable"},
		{simulationImplementorCut, "implementor scan limit reached"},
		{simulationBudget, "step analysis deadline reached"},
		{simulationImpactCut, "impact walk truncated"},
		{simulationDispatch, "unresolved dispatch may add callers"},
		{simulationPending, "relations of recent edits are still being resolved"},
	} {
		if issues&reason.flag != 0 {
			reasons = append(reasons, reason.text)
		}
	}
	return reasons
}

func (issues simulationIssues) apply(out map[string]any) {
	out["complete"] = issues == 0
	out["truncated"] = issues.truncated()
	if issues != 0 {
		out["lower_bound"] = true
		out["incomplete_reasons"] = issues.reasons()
	}
}

func (issues simulationIssues) markImpact(result *analysis.ImpactResult) {
	if issues == 0 {
		return
	}
	result.LowerBound = true
	if result.Risk == analysis.RiskLow {
		result.Risk = analysis.RiskMedium
		result.RefreshSummary()
	}
	result.Truncated = result.Truncated || issues.truncated()
}

func (issues *simulationIssues) observeImpact(result *analysis.ImpactResult) {
	if result.Truncated {
		*issues |= simulationImpactCut
	}
	if graph.LowerBoundCaveat(result.Boundaries) {
		*issues |= simulationDispatch
	}
	if result.Pending {
		*issues |= simulationPending
	}
}

// Read only the metadata needed for comparisons or endpoint visibility.
// A missing body says nothing about membership in the staged snapshot.
func (step *simulationStep) readBodies(ctx context.Context, reader graph.Reader, ids []string, gap simulationIssues) map[string]*graph.Node {
	const batchSize = 128
	var bodies map[string]*graph.Node
	for batch := range slices.Chunk(ids, batchSize) {
		if ctx.Err() != nil {
			step.issues |= gap | simulationBudget
			break
		}
		nodes, err := graph.GetNodesByIDsContext(ctx, reader, batch)
		if err != nil {
			step.issues |= gap
		}
		for _, id := range batch {
			if nodes[id] == nil {
				step.issues |= gap
				break
			}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			step.issues |= simulationBudget
		}
		if len(ids) <= batchSize {
			return nodes
		}
		if bodies == nil {
			bodies = make(map[string]*graph.Node, len(ids))
		}
		maps.Copy(bodies, nodes)
	}
	return bodies
}

func simulationCallable(n *graph.Node) bool {
	return n != nil && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod || n.Kind == graph.KindClosure)
}

// Named Go receivers and results are bindings too, but are linked by
// member_of, not param_of, and have no argument position.
func simulationParameter(n *graph.Node) bool {
	return n != nil && n.Kind == graph.KindParam && n.Meta["receiver"] != true && n.Meta["result"] != true
}

func parameterShapeChanged(before, after *graph.Node) bool {
	return before.Name != after.Name ||
		metaString(before, "type") != metaString(after, "type") ||
		metaInt(before, "position") != metaInt(after, "position") ||
		(before.Meta["variadic"] == true) != (after.Meta["variadic"] == true) ||
		(before.Meta["optional"] == true) != (after.Meta["optional"] == true)
}

// Each side has one batch. Only a completed read proves uniqueness, but
// an invalid owner within a completed batch invalidates just that mapping.
func simulationOwners(ctx context.Context, reader graph.Reader, params []string, scan int) ([]string, int, simulationIssues) {
	if len(params) == 0 {
		return nil, 0, 0
	}
	sort.Strings(params)
	batch, err := graph.ReadImpactEdges(ctx, reader, params, graph.ImpactEdgeQuery{
		Outgoing: true, Accept: func(k graph.EdgeKind) bool { return k == graph.EdgeParamOf },
		Limit: scan, ScanLimit: scan,
	})
	if err != nil {
		issue := simulationOwnership
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			issue |= simulationBudget
		}
		return nil, batch.Scanned, issue
	}
	if batch.Truncated {
		return nil, batch.Scanned, simulationOwnershipCut
	}
	var issues simulationIssues
	owners := params[:0]
	for _, id := range params {
		var owner string
		for _, edge := range batch.Rows[id] {
			if edge.To == "" || owner != "" && owner != edge.To {
				owner = ""
				break
			}
			owner = edge.To
		}
		if owner == "" {
			issues |= simulationOwnership
			continue
		}
		owners = append(owners, owner)
	}
	return owners, batch.Scanned, issues
}

// diffSymbols compares every cumulative snapshot with the selected base,
// never with the preceding step. Only actual removals can break callers;
// signature changes and rename sources still contribute to impact.
func (step *simulationStep) diffSymbols(ctx context.Context, base graph.Reader, layer *graph.OverlayLayer, before map[string]*graph.Node) []*graph.Node {
	// Identities suffice for membership. Hydrate only signature comparisons,
	// potential rename sources and parameter shapes, in deterministic order.
	var ids []string
	for id, n := range before {
		if n.Kind == graph.KindParam || simulationCallable(n) || !reach.IsImpactBinding(n.Kind) && layer.NodeByID(id) == nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	bodies := step.readBodies(ctx, base, ids, simulationInventory)
	var removed []*graph.Node
	var changedParams, addedParams []string
	seeds := make(map[string]struct{})
	renamedFrom := make(map[string]string)
	for id, n := range before {
		after := layer.NodeByID(id)
		body := bodies[id]
		if simulationParameter(body) && (!simulationParameter(after) || parameterShapeChanged(body, after)) {
			changedParams = append(changedParams, id)
		}
		if after != nil {
			// Some declared types lose information on the parameter node
			// (e.g. Go's *pkg.T and T), and unnamed arguments have no node.
			if simulationCallable(body) {
				oldSig, newSig := metaString(body, "signature"), metaString(after, "signature")
				if oldSig != "" && newSig != "" && oldSig != newSig {
					seeds[id] = struct{}{}
				}
			}
			continue
		}
		if reach.IsImpactBinding(n.Kind) {
			step.recordBinding(n)
		} else {
			seeds[id] = struct{}{}
			if to, ok := matchRename(body, layer.FileNodes(n.FilePath)); ok && before[to] == nil {
				renamedFrom[to] = id
				step.symbolsRenamed = append(step.symbolsRenamed, map[string]string{"from": id, "to": to})
				continue
			}
			removed = append(removed, n)
		}
		step.symbolsRemoved = append(step.symbolsRemoved, id)
	}
	for n := range layer.Nodes() {
		if simulationParameter(n) {
			prior := before[n.ID]
			// An unreadable pre-edit parameter is not proof of an addition.
			if prior == nil || prior.Kind != graph.KindParam || bodies[n.ID] != nil && !simulationParameter(bodies[n.ID]) {
				addedParams = append(addedParams, n.ID)
			}
		}
		if before[n.ID] != nil || renamedFrom[n.ID] != "" ||
			n.Kind == graph.KindField || n.Kind == graph.KindImport || n.Kind == graph.KindFile {
			continue
		}
		if reach.IsImpactBinding(n.Kind) {
			step.recordBinding(n)
		}
		step.symbolsAdded = append(step.symbolsAdded, n.ID)
	}

	sort.Strings(step.symbolsAdded)
	sort.Strings(step.symbolsRemoved)
	sort.Slice(step.symbolsRenamed, func(i, j int) bool {
		return step.symbolsRenamed[i]["from"] < step.symbolsRenamed[j]["from"]
	})
	sort.Slice(removed, func(i, j int) bool { return removed[i].ID < removed[j].ID })

	// All edits in the step share one physical ownership budget. The node
	// inventories above already contain both sides' visible declarations.
	owners, scanned, issues := simulationOwners(ctx, base, changedParams, analysis.ImpactNeighborLimit)
	step.issues |= issues
	for _, id := range owners {
		if !simulationCallable(before[id]) {
			step.issues |= simulationOwnership
			continue
		}
		seeds[id] = struct{}{}
	}
	if len(addedParams) != 0 {
		view := graph.NewOverlaidView(base, layer)
		owners, _, issues := simulationOwners(ctx, view, addedParams, analysis.ImpactNeighborLimit-scanned)
		step.issues |= issues
		for _, id := range owners {
			if !simulationCallable(layer.NodeByID(id)) {
				step.issues |= simulationOwnership
				continue
			}
			if from := renamedFrom[id]; from != "" {
				id = from
			}
			if simulationCallable(before[id]) {
				seeds[id] = struct{}{}
			}
		}
	}
	step.impactSeeds = sortedSetKeys(seeds)
	return removed
}

// A mapped buffer without an extractor isn't staged. It can only hide a
// pre-edit target if the selected reader has an identity for that path.
// A missing projection or an incomplete read cannot prove absence.
func (s *Server) skippedSimulationFilesEmpty(ctx context.Context, paths []string, layer *graph.OverlayLayer) bool {
	var reader graph.BoundedFileNodeReader
	for _, path := range paths {
		if layer.HasFile(path) {
			continue
		}
		if reader == nil {
			reader, _ = s.requestBaseReader(ctx).(graph.BoundedFileNodeReader)
		}
		if reader == nil || !filepath.IsLocal(path) {
			return false
		}
		rows, err := reader.FindFileNodesBounded(ctx, path, graph.LocalizationNodeScope{}, 1)
		if err != nil || rows.Truncated || rows.Total != 0 || len(rows.Nodes) != 0 {
			return false
		}
	}
	return true
}

func (s *Server) fillStepImpact(ctx context.Context, step *simulationStep, layer *graph.OverlayLayer, before map[string]*graph.Node) error {
	if layer == nil {
		step.summary = "partial simulation: no covered paths"
		return ctx.Err()
	}
	impactCtx, cancel := withDiffImpactBudget(ctx, s.diffImpactBudgetCap())
	defer cancel()
	step.deadline, _ = impactCtx.Deadline()
	if step.issues&simulationCoverage == 0 && !s.skippedSimulationFilesEmpty(impactCtx, step.graphPaths, layer) {
		step.issues |= simulationCoverage
	}
	s.analyzeSimulationStep(impactCtx, step, layer, before)
	// Only the parent can invalidate an otherwise valid snapshot.
	return ctx.Err()
}

func (s *Server) analyzeSimulationStep(ctx context.Context, step *simulationStep, layer *graph.OverlayLayer, before map[string]*graph.Node) {
	base := s.overlayBaseReaderFor(ctx)
	removed := step.diffSymbols(ctx, base, layer, before)
	requested := requestViewFromContext(ctx)
	baseEng := s.engine
	if requested.readsOwnCheckout() {
		// Built off the same seam every other routed handler uses
		// (engineFor, overlay_view.go): WithReader on its own CLEARS the
		// layer stack (query/engine.go — "a reader swap re-decides which
		// corpora answer"), so an engine built that way enumerates
		// candidates from the base search index even while it reads the
		// view. GetCallers below is a pure walk and does not enumerate, so
		// this is seam consistency rather than an observable fix — and it is
		// what keeps the next query added here from being wrong.
		//
		// readsOwnCheckout, not routed(): a labelled base selector is routed
		// and still reads the shared corpus, only narrowed to one repository
		// (view_request.go, baseNarrowed). Swapping the engine for THAT reader
		// would silently shrink the cross-repo broken-caller and broken-
		// implementor contract this tool advertises to the one repo the label
		// named — the foreign in-edges are filtered out by newBaseGraphReader
		// (view_request.go) before GetCallers ever sees them.
		baseEng = s.engine.WithViewLayers(requested.reader, requested.candidateLayers())
	}
	if allowed := s.requestAllowedWithdrawnPrefixes(ctx); len(allowed) > 0 {
		baseEng = baseEng.WithAllowedWithdrawnRepos(allowed...)
	}
	if requested.routed() && !requested.readsOwnCheckout() {
		// Routed, but reading the shared corpus: the layer's removal markers,
		// the diff, the callers and the impact rollup below all describe the
		// indexed corpus rather than the narrowed view the caller selected.
		// Say so — this is the one arm on which CapResolutionLocal is true.
		annotateBaseScoped(ctx, graphview.CapSyntaxGraph, graphview.CapResolutionLocal)
	}
	brokenCallers := map[string]map[string]any{}
	testTargetSet := map[string]struct{}{}
	var methods []string

	for _, n := range removed {
		if ctx.Err() != nil {
			break
		}
		id := n.ID
		// Broken-caller pass: every base caller of `id` whose
		// edge target is no longer reachable. Note: a caller
		// that lives in an overlaid file may have been re-
		// emitted by the user's edit, but the *edge* to the
		// removed target is still gone — so we flag
		// regardless, leaving it to the agent to verify.
		callerSG := baseEng.GetCallers(id, query.QueryOptions{Context: ctx, Depth: 1, Limit: 200})
		if callerSG.Truncated {
			step.issues |= simulationCallerCut
		}
		for _, c := range callerSG.Nodes {
			if c == nil || c.ID == id {
				continue
			}
			brokenCallers[c.ID+"->"+id] = map[string]any{
				"caller_id":   c.ID,
				"caller_name": c.Name,
				"caller_path": c.FilePath,
				"caller_line": c.StartLine,
				"target_id":   id,
				"target_name": n.Name,
				"target_kind": string(n.Kind),
				"reason":      "target removed or renamed",
			}
			if isTestNode(c) {
				testTargetSet[c.FilePath] = struct{}{}
			}
		}
		if n.Kind == graph.KindMethod {
			methods = append(methods, id)
		}
	}
	for _, bc := range brokenCallers {
		step.brokenCallers = append(step.brokenCallers, bc)
	}
	sort.Slice(step.brokenCallers, func(i, j int) bool {
		a, b := step.brokenCallers[i], step.brokenCallers[j]
		if a["caller_id"] == b["caller_id"] {
			return a["target_id"].(string) < b["target_id"].(string)
		}
		return a["caller_id"].(string) < b["caller_id"].(string)
	})
	if len(methods) != 0 && ctx.Err() == nil {
		step.checkImplementors(ctx, base, methods, before)
	}

	if len(step.impactSeeds) > 0 && ctx.Err() == nil {
		s.analysisMu.RLock()
		comms := s.communities
		procs := s.processes
		s.analysisMu.RUnlock()
		// The dependency walk runs over the view. The community partition and
		// the process discovery that grade it do not: both are the per-server
		// analysis of the indexed corpus (server.go, communityCacheToken names
		// exactly that corpus), so the risk band and the community-crossing
		// term of this rollup are base-scoped even now that the walk is not.
		if comms != nil || procs != nil {
			annotateBaseScoped(ctx, graphview.CapSyntaxGraph)
		}
		step.impact = analysis.AnalyzeImpactContext(ctx, base, step.impactSeeds, comms, procs)
		step.issues.observeImpact(step.impact)
		for _, p := range step.impact.TestFiles {
			testTargetSet[p] = struct{}{}
		}
	}
	if len(testTargetSet) > 0 {
		step.testTargets = sortedSetKeys(testTargetSet)
	}
	if ctx.Err() != nil {
		step.issues |= simulationBudget
	}
	step.summary = fmt.Sprintf(
		"touched=%d added=%d removed=%d renamed=%d broken_callers=%d broken_implementors=%d",
		len(step.touchedFiles),
		len(step.symbolsAdded),
		len(step.symbolsRemoved),
		len(step.symbolsRenamed),
		len(step.brokenCallers),
		len(step.brokenImplementors),
	)
	if step.impact != nil {
		step.issues.markImpact(step.impact)
	}
	if step.issues != 0 {
		step.summary += " (partial: " + strings.Join(step.issues.reasons(), "; ") + ")"
	}
}

// Check method removals together. Only expose endpoints the selected
// reader can hydrate; a failed check isn't proof of zero implementors.
func (step *simulationStep) checkImplementors(ctx context.Context, base graph.Reader, methods []string, before map[string]*graph.Node) {
	batch, err := graph.ReadImpactEdges(ctx, base, methods, graph.ImpactEdgeQuery{
		Accept: func(k graph.EdgeKind) bool { return k == graph.EdgeImplements },
		Limit:  analysis.ImpactNeighborLimit, ScanLimit: analysis.ImpactNeighborLimit,
	})
	if err != nil {
		step.issues |= simulationImplementors
		if errors.Is(err, context.DeadlineExceeded) {
			step.issues |= simulationBudget
		}
	} else if batch.Truncated {
		step.issues |= simulationImplementorCut
	}
	var ids []string
	for _, id := range methods {
		for _, edge := range batch.Rows[id] {
			ids = append(ids, edge.From)
		}
	}
	sort.Strings(ids)
	nodes := step.readBodies(ctx, base, slices.Compact(ids), simulationImplementors)
	for _, id := range methods {
		seen := make(map[string]bool)
		for _, edge := range batch.Rows[id] {
			if nodes[edge.From] == nil || seen[edge.From] {
				continue
			}
			seen[edge.From] = true
			step.brokenImplementors = append(step.brokenImplementors, map[string]any{
				"implementor_id": edge.From,
				"target_id":      id,
				"target_name":    before[id].Name,
				"reason":         "interface contract changed",
			})
		}
	}
	sort.SliceStable(step.brokenImplementors, func(i, j int) bool {
		return step.brokenImplementors[i]["implementor_id"].(string) < step.brokenImplementors[j]["implementor_id"].(string)
	})
}

// matchRename heuristically pairs a removed base node with an added
// overlay node when they share kind and signature shape. Returns the
// overlay ID and true on a CONFIDENT match. Pure-name renames are
// matched when the signature is distinctive enough to rule out a
// coincidental utility-function pairing.
//
// Two guards keep false positives under control:
//
//  1. The signature must be non-trivial. A bare `func ()` matches
//     every other void no-arg function in the file — declaring those
//     as renames would burn the agent's attention on phantom
//     refactors. We require either a non-empty parameter list, a
//     return type, or a receiver to declare a rename.
//
//  2. The match must be unambiguous. If two or more overlay
//     candidates share the same kind+signature shape, we can't tell
//     which one is the renamed-to target, so we bail to the
//     removed+added classification instead of guessing.
func matchRename(base *graph.Node, overlayNodes []*graph.Node) (string, bool) {
	if base == nil {
		return "", false
	}
	baseSig := metaString(base, "signature")
	if !signatureIsDistinctive(baseSig, base.Name) {
		return "", false
	}
	normBase := stripIdentifier(baseSig, base.Name)

	var matches []string
	for _, n := range overlayNodes {
		if n == nil || n.Kind != base.Kind {
			continue
		}
		if n.Name == base.Name {
			continue // same name → not a rename
		}
		nSig := metaString(n, "signature")
		if nSig == "" {
			continue
		}
		if stripIdentifier(nSig, n.Name) == normBase {
			matches = append(matches, n.ID)
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	return "", false
}

// signatureIsDistinctive rejects trivially-shaped signatures that
// would create ambiguous rename matches (every void no-arg function
// looks identical to every other one). A signature is distinctive
// when it carries a parameter, a return type, or a receiver — any
// piece that distinguishes it from the empty `func ()` shape.
func signatureIsDistinctive(sig, name string) bool {
	if sig == "" {
		return false
	}
	stripped := strings.TrimSpace(stripIdentifier(sig, name))
	// Common shapes for parameterless void functions across
	// languages: `func <id>()`, `func <id>() {}`, `def <id>()`,
	// `<id>(): void`. We reject the canonical empty forms and
	// accept anything that contains a substantive parameter or
	// return component.
	trivials := []string{
		"func <id>()",
		"func <id>() {}",
		"<id>()",
		"<id>() {}",
		"def <id>()",
		"def <id>(): void",
		"def <id>(self)",
	}
	return !slices.Contains(trivials, stripped)
}

func metaString(n *graph.Node, key string) string {
	if n == nil || n.Meta == nil {
		return ""
	}
	if v, ok := n.Meta[key].(string); ok {
		return v
	}
	return ""
}

// stripIdentifier rewrites the symbol's own identifier inside the
// signature to a placeholder so two signatures that differ only in
// the function name compare equal.
func stripIdentifier(sig, name string) string {
	if sig == "" || name == "" {
		return sig
	}
	return strings.ReplaceAll(sig, name, "<id>")
}

func isTestNode(n *graph.Node) bool {
	if n == nil {
		return false
	}
	p := strings.ToLower(n.FilePath)
	return strings.HasSuffix(p, "_test.go") || strings.Contains(p, "/test/") || strings.Contains(p, "/__tests__/") || strings.HasSuffix(p, ".test.ts") || strings.HasSuffix(p, ".test.tsx") || strings.HasSuffix(p, ".test.js") || strings.HasSuffix(p, "_test.py") || strings.HasSuffix(p, "_spec.rb")
}

// ---------------------------------------------------------------------------
// edit grouping + apply
// ---------------------------------------------------------------------------

type simulationFileEdit struct {
	absPath     string
	overlayPath string
	edits       []lsp.TextEdit
	deleted     bool
}

// groupEditByFileCtx resolves a WorkspaceEdit's TextEdits into per-file
// tuples keyed by absolute path. URI scheme is recognised; otherwise
// the path is taken verbatim. Files that don't resolve to any
// tracked workspace fall through with empty absPath — the simulator
// still tracks them as "touched_files" but the graph layer will skip
// them (silently, matching the disk path's behaviour for untracked
// files).
//
// The absolute path is placed in the checkout THIS request reads
// (resolveOverlayRequestAbsPath, overlay_view.go:561-574), not in the
// repository's canonical checkout. It is what the pre-edit content is then
// read from (contentForSim → readSimFile), so a simulation under a worktree
// view applies the caller's TextEdits to the worktree's bytes instead of to a
// different branch's bytes that happen to live at the same repo-relative path.
// Identity for every request that selected no working copy of its own, so the
// unrouted answer is unchanged.
func (s *Server) groupEditByFileCtx(ctx context.Context, edit lsp.WorkspaceEdit) ([]simulationFileEdit, error) {
	bucket := map[string]*simulationFileEdit{}
	addEdits := func(rawURI string, edits []lsp.TextEdit) error {
		path := normaliseEditURI(rawURI)
		if path == "" {
			return fmt.Errorf("workspace_edit entry has empty path or unsupported URI: %q", rawURI)
		}
		abs, err := s.resolveOverlayRequestAbsPath(ctx, path)
		if err != nil {
			return err
		}
		// The pre-edit content is read from abs, and keep:true promotes the
		// result into the session overlay. A caller-supplied absolute path
		// outside every indexed root, or an indexed file since replaced by an
		// outward link, is refused before any of its bytes are read.
		if abs == "" && !filepath.IsLocal(path) {
			return errPathEscape
		}
		if abs != "" {
			if err := s.guardSymlinkWithinRepo(ctx, abs); err != nil {
				return err
			}
		}
		key := simulationPathKey(abs, path)
		fe, ok := bucket[key]
		if !ok {
			fe = &simulationFileEdit{absPath: abs, overlayPath: path}
			bucket[key] = fe
		}
		for _, edit := range edits {
			start, end := edit.Range.Start, edit.Range.End
			if start.Line < 0 || start.Character < 0 || end.Character < 0 || end.Line < start.Line || end.Line == start.Line && end.Character < start.Character {
				return fmt.Errorf("invalid edit range for %s", path)
			}
		}
		fe.edits = append(fe.edits, edits...)
		return nil
	}
	if len(edit.DocumentChanges) > 0 {
		for _, dc := range edit.DocumentChanges {
			if err := addEdits(dc.TextDocument.URI, dc.Edits); err != nil {
				return nil, err
			}
		}
	}
	if len(edit.Changes) > 0 {
		for uri, edits := range edit.Changes {
			if err := addEdits(uri, edits); err != nil {
				return nil, err
			}
		}
	}
	out := make([]simulationFileEdit, 0, len(bucket))
	for _, fe := range bucket {
		out = append(out, *fe)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].overlayPath < out[j].overlayPath })
	return out, nil
}

// normaliseEditURI accepts native paths and file URIs only. A malformed
// URI must not fall through as a new, relative filename on keep.
func normaliseEditURI(raw string) string {
	if i := strings.IndexByte(raw, ':'); i > 0 && !strings.ContainsAny(raw[:i], "/\\") && filepath.VolumeName(raw) == "" {
		if !strings.HasPrefix(raw, "file://") {
			return ""
		}
		return lspuri.URIToAbsPath(raw)
	}
	return raw
}

func simulationPathKey(abs, path string) string {
	if abs != "" {
		return abs
	}
	return filepath.Clean(path)
}

// Only a genuinely absent file (or a deletion marker) is a new buffer.
func (s *Server) contentForSim(ctx context.Context, current map[string]daemon.OverlayFile, absPath, key string) (string, bool, error) {
	if cur, ok := current[key]; ok {
		return cur.Content, !cur.Deleted, nil
	}
	if absPath == "" {
		return "", false, nil
	}
	b, err := s.readSimFile(ctx, absPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return b, err == nil, err
}

// applySimulationEdits is a thin wrapper around lsp.ApplyEditsToContent
// that returns the resulting byte slice. We avoid taking a hard
// dependency on the package's private helper by re-implementing the
// reverse-sort apply here — keeps the simulation engine self-contained
// against future refactors of the action package.
func applySimulationEdits(content []byte, edits []lsp.TextEdit) ([]byte, error) {
	if len(edits) == 0 {
		return content, nil
	}
	sorted := make([]lsp.TextEdit, len(edits))
	copy(sorted, edits)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Range.Start.Line != sorted[j].Range.Start.Line {
			return sorted[i].Range.Start.Line > sorted[j].Range.Start.Line
		}
		return sorted[i].Range.Start.Character > sorted[j].Range.Start.Character
	})
	out := make([]byte, len(content))
	copy(out, content)
	for _, e := range sorted {
		startOff, err := lspPositionToByteOffset(out, e.Range.Start)
		if err != nil {
			return nil, err
		}
		endOff, err := lspPositionToByteOffset(out, e.Range.End)
		if err != nil {
			return nil, err
		}
		if startOff > endOff || startOff < 0 || endOff > len(out) {
			return nil, fmt.Errorf("invalid edit range: start=%d end=%d len=%d", startOff, endOff, len(out))
		}
		newBytes := []byte(e.NewText)
		merged := make([]byte, 0, len(out)-(endOff-startOff)+len(newBytes))
		merged = append(merged, out[:startOff]...)
		merged = append(merged, newBytes...)
		merged = append(merged, out[endOff:]...)
		out = merged
	}
	return out, nil
}

// lspPositionToByteOffset maps an LSP (line, char) — character is in
// UTF-16 code units per spec but we treat it as bytes here for ASCII
// fast-path, matching the production apply path's behaviour. This is
// fine for simulation: any UTF-16 mismatch shows up identically on
// commit since both paths use the same arithmetic.
func lspPositionToByteOffset(content []byte, pos lsp.Position) (int, error) {
	line := 0
	for i := range content {
		if line == pos.Line {
			if pos.Character == 0 {
				return i, nil
			}
			// Walk forward `pos.Character` bytes within this line
			// (counting newline as out-of-line).
			end := min(i+pos.Character, len(content))
			for j := i; j < end; j++ {
				if content[j] == '\n' {
					return j, nil
				}
			}
			return end, nil
		}
		if content[i] == '\n' {
			line++
		}
	}
	if line == pos.Line && pos.Character == 0 {
		return len(content), nil
	}
	if pos.Line == line+1 && pos.Character == 0 {
		// "Insert at EOF" — common shape for append-style edits.
		return len(content), nil
	}
	if pos.Line > line {
		return len(content), nil
	}
	return 0, fmt.Errorf("position line=%d char=%d out of range", pos.Line, pos.Character)
}

// ---------------------------------------------------------------------------
// diagnostics integration
// ---------------------------------------------------------------------------

// simulateDiagnostics runs the LSP didOpen / didChange / wait /
// revert sequence for every touched file in the simulation's final
// state. The implementation is delicate — we MUST restore the LSP
// server to the on-disk state once the simulation completes, even on
// error, otherwise a subsequent get_diagnostics call from another
// session would see the simulated content as authoritative.
func (s *Server) simulateDiagnostics(ctx context.Context, sim *simulation, touched []string, timeout time.Duration) []map[string]any {
	if len(sim.snapshots) == 0 {
		return nil
	}
	return s.simulateDiagnosticsAtStep(ctx, sim, len(sim.snapshots)-1, touched, timeout)
}

// simulateDiagnosticsAtStep drives the language server. The paths it opens are
// placed in the checkout this request reads, so the on-disk content it reads to
// restore afterwards is the content it displaced.
//
// What it deliberately does NOT place there is the language server itself: the
// provider is resolved off the canonical-checkout spelling of the same file
// (simulationLSPAnchorPath), because a routed worktree is not a registered root
// and keying the provider cache on it would spawn a per-directory server rooted
// below the module root. The consequence is that the analysis behind these
// diagnostics — every other file in the workspace, the module graph, the type
// information — is the canonical checkout's, not the view's, even though the
// simulated buffer pushed into it is the view's. That is a base-scoped answer
// inside a routed request and it says so.
//
// The statement is made once, where this request decides to consult a language
// server at all, and not per resolved provider. Where the server is rooted is a
// property of this daemon's workspace registry; whether a provider then answers
// for one file is that server's availability (installed, spawned, handshaked).
// Keying the rider on the second would make two otherwise identical routed
// requests disagree about the scope of their answer because a subprocess was
// slow to start.
func (s *Server) simulateDiagnosticsAtStep(ctx context.Context, sim *simulation, stepIdx int, touched []string, timeout time.Duration) []map[string]any {
	if s.semanticMgr == nil || sim == nil || stepIdx < 0 || stepIdx >= len(sim.snapshots) {
		return nil
	}
	if len(touched) > 0 {
		annotateBaseScoped(ctx, graphview.CapLSPDiagnostics)
	}
	snapshot := sim.snapshots[stepIdx]
	// Build a lookup from absPath -> overlay content for this step.
	bySnapshotPath := map[string]daemon.OverlayFile{}
	for _, f := range snapshot {
		abs, _ := s.resolveOverlayRequestAbsPath(ctx, f.Path)
		if abs == "" {
			continue
		}
		bySnapshotPath[filepath.Clean(abs)] = f
	}

	out := []map[string]any{}
	for _, overlayPath := range touched {
		absPath, err := s.resolveOverlayRequestAbsPath(ctx, overlayPath)
		if err != nil || absPath == "" {
			continue
		}
		if entry := s.simulateFileDiagnostics(ctx, overlayPath, absPath, bySnapshotPath, timeout); entry != nil {
			out = append(out, entry)
		}
	}
	return out
}

// simulateFileDiagnostics pushes one file's simulated content to its
// language server, collects the diagnostics and restores the on-disk
// content. The server stays pinned for the whole exchange and is released on
// every return, a panic included. Nil means no server or no exchange.
func (s *Server) simulateFileDiagnostics(ctx context.Context, overlayPath, absPath string, bySnapshotPath map[string]daemon.OverlayFile, timeout time.Duration) map[string]any {
	// The provider is selected off the canonical-checkout spelling so the
	// SERVER stays repo-rooted; every path handed to it below is still the
	// view's (simulationLSPAnchorPath).
	provider, _, release, perr := s.lspProviderForPath(s.simulationLSPAnchorPath(ctx, absPath))
	if perr != nil || provider == nil {
		return nil
	}
	defer release()
	// Open the file on the LSP server (idempotent — keeps base
	// content visible to other sessions until the change pass).
	if err := provider.EnsureFileOpen(filepath.Dir(absPath), filepath.Base(absPath)); err != nil {
		return nil
	}
	// Read the on-disk authoritative content so we can restore.
	original, readErr := s.readSimFile(ctx, absPath)
	if readErr != nil {
		// File may not exist on disk yet (new file via overlay).
		// Treat the LSP server as having "" as the prior state;
		// restore via didChange("") at the end.
		original = ""
	}
	// Push the simulated content via didChange (full-text
	// replace) so the server re-analyses.
	ov, hadSim := bySnapshotPath[filepath.Clean(absPath)]
	simContent := ""
	if hadSim && !ov.Deleted {
		simContent = ov.Content
	}
	if err := provider.PushSimulatedContent(absPath, simContent); err != nil {
		return nil
	}
	if s.simulateDiagnosticsHook != nil {
		s.simulateDiagnosticsHook(absPath)
	}
	diags := provider.WaitForDiagnostics(ctx, absPath, timeout)
	// Restore the on-disk state so other sessions don't see the
	// simulation. We use the same didChange path, which bumps
	// the version monotonically (the simulated push already
	// did) — no leaks.
	_ = provider.PushSimulatedContent(absPath, original)
	return map[string]any{
		"path":        overlayPath,
		"server":      provider.Name(),
		"diagnostics": diagsToWire(diags),
		"total":       len(diags),
	}
}

// summariseDiagnostics buckets a per-file diagnostics payload into
// counts by severity. Severity numbers follow LSP convention (1=error,
// 2=warning, 3=info, 4=hint). The summary keys are stable strings so
// chain-step deltas read cleanly.
func summariseDiagnostics(payload []map[string]any) map[string]int {
	out := map[string]int{}
	for _, fileEntry := range payload {
		raw, ok := fileEntry["diagnostics"].([]map[string]any)
		if !ok {
			continue
		}
		for _, d := range raw {
			sev := severityLabel(d["severity"])
			out[sev]++
		}
	}
	return out
}

func severityLabel(v any) string {
	n, ok := toInt(v)
	if !ok {
		return "unknown"
	}
	switch n {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "info"
	case 4:
		return "hint"
	default:
		return "unknown"
	}
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int32:
		return int(x), true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// keep: promote the final simulation overlay to a real session
// ---------------------------------------------------------------------------

// persistSimulationOverlay copies the simulation's final snapshot
// into a real overlay session bound to the calling MCP session and
// returns the session ID. When the calling context has no MCP
// session (embedded stdio, no Mcp-Session-Id) the promotion fails
// cleanly with an empty ID and no error so the chain response still
// reports `kept: false` and the simulation result is otherwise
// complete.
func (s *Server) persistSimulationOverlay(ctx context.Context, sim *simulation) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if sim == nil || len(sim.snapshots) == 0 {
		return "", nil
	}
	if s.overlays == nil {
		return "", errors.New("overlay support is not enabled on this server")
	}
	sessID := OverlayCohortIDFromContext(ctx)
	if sessID == "" {
		return "", nil
	}
	var registerWorkspace *string
	if !s.overlays.Has(sessID) {
		workspace, _, _ := s.sessionScope(ctx)
		registerWorkspace = &workspace
	}
	final := sim.snapshots[len(sim.snapshots)-1]
	if err := s.overlays.PromoteSnapshot(ctx, sessID, final, registerWorkspace); err != nil {
		return "", err
	}
	s.overlayCacheInvalidate(sessID)
	return sessID, nil
}

// ---------------------------------------------------------------------------
// parsing helpers
// ---------------------------------------------------------------------------

// parseWorkspaceEdit accepts the WorkspaceEdit JSON form the agent
// supplies. We trim leading whitespace because some clients
// pretty-print the payload before stringifying it inside the tool
// argument. The unmarshaller accepts either `changes` (legacy form,
// `{uri: [TextEdit,...]}`) or `documentChanges` (modern form) — both
// are valid LSP shapes.
func parseWorkspaceEdit(raw string) (lsp.WorkspaceEdit, error) {
	if len(raw) > overlaySimulationInputMaxBytes {
		return lsp.WorkspaceEdit{}, fmt.Errorf("workspace_edit input exceeds limit %d bytes", overlaySimulationInputMaxBytes)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return lsp.WorkspaceEdit{}, errors.New("workspace_edit is empty")
	}
	var edit lsp.WorkspaceEdit
	if err := json.Unmarshal([]byte(raw), &edit); err != nil {
		return lsp.WorkspaceEdit{}, err
	}
	return edit, nil
}

func isEmptyEdit(edit lsp.WorkspaceEdit) bool {
	if len(edit.Changes) > 0 {
		for _, edits := range edit.Changes {
			if len(edits) > 0 {
				return false
			}
		}
	}
	if len(edit.DocumentChanges) > 0 {
		for _, dc := range edit.DocumentChanges {
			if len(dc.Edits) > 0 {
				return false
			}
		}
	}
	return len(edit.Changes) == 0 && len(edit.DocumentChanges) == 0
}

// sortedSetKeys returns the map keys in sorted order. Helper to keep
// JSON output deterministic.
func sortedSetKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func renameMapToSlice(renames map[string]string) []map[string]string {
	out := make([]map[string]string, 0, len(renames))
	for from, to := range renames {
		out = append(out, map[string]string{"from": from, "to": to})
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["from"] < out[j]["from"] })
	return out
}
