package mcp

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	mcp "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/review"
	"github.com/zzet/gortex/internal/semantic/lsp"
	"github.com/zzet/gortex/internal/textsafe"
)

// change_contract is the one envelope every change source lowers into. Rather
// than a sibling verb per question (api_drift, refuse_gate, risk_guard, …) it
// runs one pipeline — LOWER → PREDICT → EVALUATE → SCORE → CLASSIFY → EMIT —
// and returns one verdict envelope. The analysis emits data the agent reads;
// a thin enforcement layer (a pretooluse hook) is the only thing that turns a
// `refuse` verdict into a block. The graph advises; it does not wall.

// changeVerdict is the top-level decision an agent (or hook) acts on.
type changeVerdict string

const (
	verdictAllow  changeVerdict = "allow"
	verdictWarn   changeVerdict = "warn"
	verdictRefuse changeVerdict = "refuse"
)

func verdictRank(v changeVerdict) int {
	switch v {
	case verdictRefuse:
		return 2
	case verdictWarn:
		return 1
	default:
		return 0
	}
}

// escalate returns the stricter of two verdicts.
func escalate(a, b changeVerdict) changeVerdict {
	if verdictRank(b) > verdictRank(a) {
		return b
	}
	return a
}

// verdictForSeverity maps a rule severity to the verdict it implies:
// error → refuse, warn → warn, info → annotate (allow).
func verdictForSeverity(sev string) changeVerdict {
	switch strings.ToLower(sev) {
	case "error", "critical":
		return verdictRefuse
	case "warn", "warning":
		return verdictWarn
	default:
		return verdictAllow
	}
}

// changeReason is one finding carrying its provenance (which rule family) and
// a confidence — a `warn` from a heuristic is not the same as a `refuse` from
// a compile-breaking caller, and the envelope says which.
type changeReason struct {
	Family     string  `json:"family"`
	Severity   string  `json:"severity"`
	Message    string  `json:"message"`
	Confidence float64 `json:"confidence"`
	Symbol     string  `json:"symbol,omitempty"`
	Stale      bool    `json:"stale,omitempty"`
}

// changeRisk is the SCORE stage output — PageRank·blast·class folded to 0..100.
type changeRisk struct {
	Score      int     `json:"score"`
	Tier       string  `json:"tier"` // low | medium | high
	PageRank   float64 `json:"pagerank,omitempty"`
	BlastSize  int     `json:"blast_size"`
	LowerBound bool    `json:"lower_bound,omitempty"`
}

// changedSymbolRef is a thin symbol descriptor carried in the envelope.
type changedSymbolRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	File string `json:"file"`
}

// editStrategy is the "here is the safe path" remedy — refuse + remedy in one
// reply. Populated for symbol/range/edit sources where a single dominant
// changed symbol has a recognised refactor shape.
type editStrategy struct {
	Technique string   `json:"technique,omitempty"`
	Steps     []string `json:"steps,omitempty"`
	CCImpact  string   `json:"cc_impact,omitempty"`
	Safety    []string `json:"safety_signals,omitempty"`
}

// changeEnvelope is the packaged verdict — the output contract of the whole
// pipeline.
type changeEnvelope struct {
	Verdict             changeVerdict           `json:"verdict"`
	Source              string                  `json:"source"`
	Classification      string                  `json:"classification"`
	ChangedSymbols      []changedSymbolRef      `json:"changed_symbols"`
	Reasons             []changeReason          `json:"reasons"`
	Risk                changeRisk              `json:"risk"`
	Blast               map[string]any          `json:"blast,omitempty"`
	VerificationCommand string                  `json:"verification_command,omitempty"`
	StopCondition       string                  `json:"stop_condition,omitempty"`
	EditStrategy        *editStrategy           `json:"edit_strategy,omitempty"`
	InferredCandidates  []inferredTestCandidate `json:"inferred_candidates,omitempty"`
	InferredRunCommands []string                `json:"inferred_run_commands,omitempty"`
	APISurface          []apiSurfaceEntry       `json:"api_surface,omitempty"`
}

// prediction is the normalised PREDICT-stage result. step is non-nil only for
// the workspace_edit source (a true speculative simulation); the other sources
// fill blast/impact from the change set without an edit to apply.
type verificationFile struct {
	repoPrefix string
	path       string
}

type prediction struct {
	source            string
	lens              string
	riskGate          bool
	changed           []changedSymbolRef
	changedIDs        []string // raw inventory for guards and freshness
	impactIDs         []string // structural seeds for blast radius and centrality
	centrality        *riskGateCentrality
	nodes             []*graph.Node
	step              *simulationStep
	impact            *analysis.ImpactResult
	touchedFiles      []string
	verificationFiles []verificationFile
	repoPrefixes      []string

	// Kept by impactWalk and guardFindings (change_analysis.go).
	walk      *analysis.ImpactResult
	guards    []analysis.GuardViolation
	guarded   bool           // guards holds a finished evaluation, possibly an empty one
	rustLinks *rustTestLinks // when tests already ran at the contract depth on these seeds
}

// whole reports whether the prediction read all it was asked about: every seed
// is in the graph, and no simulation, impact or linked-test walk stopped early.
func (p *prediction) whole() bool {
	if len(p.nodes) != len(p.impactIDs) || p.step != nil && p.step.issues != 0 {
		return false
	}
	if p.rustLinks != nil && len(p.rustLinks.truncated) != 0 {
		return false
	}
	return p.impact == nil || !p.impact.LowerBound && !p.impact.Pending && p.impact.Risk != riskUnknown
}

// nodesForIDs resolves symbol IDs to graph nodes, dropping any that no longer
// exist.
func (s *Server) nodesForIDs(ctx context.Context, ids []string) []*graph.Node {
	g := s.readerFor(ctx)
	if g == nil {
		return nil
	}
	out := make([]*graph.Node, 0, len(ids))
	for _, id := range ids {
		if n := g.GetNode(id); n != nil {
			out = append(out, n)
		}
	}
	return out
}

func refFromNode(n *graph.Node) changedSymbolRef {
	return changedSymbolRef{ID: n.ID, Name: n.Name, Kind: string(n.Kind), File: n.FilePath}
}

func verificationFilesForNodes(nodes []*graph.Node) []verificationFile {
	seen := map[verificationFile]bool{}
	files := make([]verificationFile, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.FilePath == "" {
			continue
		}
		file := verificationFile{
			repoPrefix: node.RepoPrefix,
			path:       strings.TrimPrefix(filepath.ToSlash(node.FilePath), "./"),
		}
		if file.repoPrefix != "" {
			file.path = strings.TrimPrefix(file.path, filepath.ToSlash(file.repoPrefix)+"/")
		}
		if file.path == "" || seen[file] {
			continue
		}
		seen[file] = true
		files = append(files, file)
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].repoPrefix != files[j].repoPrefix {
			return files[i].repoPrefix < files[j].repoPrefix
		}
		return files[i].path < files[j].path
	})
	return files
}

// lowerChange dispatches on the requested source and returns a normalised
// prediction. source "auto" picks the most specific input present.
func (s *Server) lowerChange(ctx context.Context, req mcp.CallToolRequest) (*prediction, error) {
	source := strings.ToLower(strings.TrimSpace(req.GetString("source", "auto")))
	if source == "auto" {
		switch {
		case strings.TrimSpace(req.GetString("workspace_edit", "")) != "":
			source = "edit"
		case strings.TrimSpace(req.GetString("ranges", "")) != "" || strings.TrimSpace(req.GetString("path", "")) != "":
			source = "ranges"
		case strings.TrimSpace(req.GetString("symbols", "")) != "":
			source = "symbols"
		default:
			source = "diff"
		}
	}

	var p *prediction
	var err error
	switch source {
	case "edit":
		p, err = s.lowerEditSource(ctx, req)
	case "ranges":
		p, err = s.lowerRangeSource(ctx, req)
	case "symbols":
		p, err = s.lowerSymbolSource(ctx, req)
	case "diff":
		p, err = s.lowerDiffSource(ctx, req)
	default:
		return nil, fmt.Errorf("unknown source %q (want auto|edit|diff|symbols|ranges)", source)
	}
	if err != nil {
		return nil, err
	}
	p.lens = strings.ToLower(strings.TrimSpace(req.GetString("lens", "")))
	p.riskGate = riskGateEnabled(req)
	return p, nil
}

// lowerEditSource runs a real speculative simulation of a WorkspaceEdit.
func (s *Server) lowerEditSource(ctx context.Context, req mcp.CallToolRequest) (*prediction, error) {
	raw, err := req.RequireString("workspace_edit")
	if err != nil {
		return nil, fmt.Errorf("source=edit requires workspace_edit")
	}
	edit, perr := parseWorkspaceEdit(raw)
	if perr != nil {
		return nil, fmt.Errorf("invalid workspace_edit: %w", perr)
	}
	if isEmptyEdit(edit) {
		return nil, fmt.Errorf("workspace_edit contains no document changes")
	}
	sim, serr := s.buildSimulation(ctx, []lsp.WorkspaceEdit{edit}, false)
	if serr != nil {
		return nil, serr
	}
	step := sim.steps[0]

	ids := append([]string{}, step.symbolsAdded...)
	ids = append(ids, step.symbolsRemoved...)
	for _, r := range step.symbolsRenamed {
		ids = append(ids, r["from"], r["to"])
	}
	// Use the selected checkout's graph keys for both range ownership and
	// verification, including when an editor supplied an absolute worktree URI.
	fileEdits, err := s.groupEditByFileCtx(ctx, edit)
	if err != nil {
		return nil, err
	}
	for i, fe := range fileEdits {
		if fe.absPath != "" {
			fileEdits[i].overlayPath = s.resolveOverlayGraphPathForRequest(ctx, fe.overlayPath, fe.absPath)
		}
	}
	// Edited ranges that did not add/remove a symbol still touch their
	// enclosing symbol — lower the edit's ranges so a body change counts.
	loweredEdit := s.lowerWorkspaceEditRanges(ctx, fileEdits)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(loweredEdit.saturated) > 0 {
		return nil, saturatedRangeLoweringError(loweredEdit.saturated)
	}
	// Only pre-edit declarations have callers. Keep additions and bindings
	// in the raw inventory, and include changed owners even when the edited
	// range falls outside the old declaration (e.g. a replacement insertion).
	impactIDs := step.impactSeeds
	if len(loweredEdit.hits) > 0 {
		for _, h := range loweredEdit.hits {
			impactIDs = append(impactIDs, h.ID)
		}
		impactIDs = dedupeStrings(impactIDs)
	}
	ids = dedupeStrings(append(ids, impactIDs...))

	nodes := s.nodesForIDs(ctx, impactIDs)
	changed := make([]changedSymbolRef, 0, len(nodes)+len(step.bindings))
	for _, n := range nodes {
		changed = append(changed, refFromNode(n))
	}
	if len(step.bindings) != 0 {
		for _, id := range ids {
			if binding, ok := step.bindings[id]; ok {
				changed = append(changed, binding)
			}
		}
	}
	verificationFiles, verr := s.workspaceEditVerificationFiles(ctx, fileEdits)
	if verr != nil {
		return nil, verr
	}
	// Range lowering can add body-only targets. Use only the remaining step
	// budget, without losing a successful walk if the second one expires.
	impact := step.impact
	if !step.deadline.IsZero() && (len(impactIDs) > 0 || step.issues == 0) {
		walkCtx, cancel := context.WithDeadline(ctx, step.deadline)
		if walkCtx.Err() == nil {
			graded := s.analyzeImpactLazy(walkCtx, impactIDs)
			step.issues.observeImpact(graded)
			if walkCtx.Err() == nil || impact == nil {
				impact = graded
			}
		}
		if walkCtx.Err() != nil {
			step.issues |= simulationBudget
		}
		cancel()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if impact == nil {
		impact = &analysis.ImpactResult{Risk: riskUnknown}
	}
	step.issues.markImpact(impact)
	return &prediction{
		source:            "edit",
		changed:           changed,
		changedIDs:        ids,
		impactIDs:         impactIDs,
		nodes:             nodes,
		step:              &step,
		impact:            impact,
		touchedFiles:      step.touchedFiles,
		verificationFiles: verificationFiles,
	}, nil
}

// workspaceEditVerificationFiles resolves every caller path to one repository
// owner and one repository-local path. Verification command synthesis consumes
// only this canonical form, never the caller's absolute, URI, or graph-qualified
// spelling.
func (s *Server) workspaceEditVerificationFiles(ctx context.Context, fileEdits []simulationFileEdit) ([]verificationFile, error) {
	files := make([]verificationFile, 0, len(fileEdits))
	for _, fe := range fileEdits {
		_, rel, err := s.resolveFilePath(ctx, fe.overlayPath)
		if err != nil {
			return nil, fmt.Errorf("cannot determine repository ownership for workspace edit path %q: %w", fe.overlayPath, err)
		}
		rel = strings.TrimPrefix(filepath.ToSlash(rel), "./")
		vf := verificationFile{path: rel}
		if s.multiIndexer != nil {
			vf.repoPrefix = matchedRepoPrefix(s.multiIndexer, rel)
			if vf.repoPrefix == "" {
				return nil, fmt.Errorf("cannot determine repository ownership for workspace edit path %q", fe.overlayPath)
			}
			vf.path = strings.TrimPrefix(rel, vf.repoPrefix+"/")
		}
		if vf.path == "" || vf.path == "." || vf.path == ".." || strings.HasPrefix(vf.path, "../") {
			return nil, fmt.Errorf("workspace edit path %q has no repository-local file path", fe.overlayPath)
		}
		files = append(files, vf)
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].repoPrefix != files[j].repoPrefix {
			return files[i].repoPrefix < files[j].repoPrefix
		}
		return files[i].path < files[j].path
	})
	return files, nil
}

// lowerWorkspaceEditRanges maps each TextEdit's range to its enclosing symbols.
func (s *Server) lowerWorkspaceEditRanges(ctx context.Context, fileEdits []simulationFileEdit) loweredRanges {
	var specs []rangeSpec
	for _, fe := range fileEdits {
		for _, te := range fe.edits {
			// LSP positions are 0-based; graph lines are 1-based.
			specs = append(specs, rangeSpec{
				File:      fe.overlayPath,
				StartLine: te.Range.Start.Line + 1,
				EndLine:   te.Range.End.Line + 1,
			})
		}
	}
	return s.lowerRangesDetailedContext(ctx, specs)
}

func saturatedRangeLoweringError(paths []string) error {
	paths = append([]string(nil), paths...)
	sort.Strings(paths)
	return fmt.Errorf("bounded range ownership is unavailable for: %s", strings.Join(dedupeStrings(paths), ", "))
}

func (s *Server) lowerRangeSource(ctx context.Context, req mcp.CallToolRequest) (*prediction, error) {
	specs, err := parseRangeSpecs(req)
	if err != nil {
		return nil, err
	}
	lowered := s.lowerRangesDetailedContext(ctx, specs)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(lowered.saturated) > 0 {
		return nil, saturatedRangeLoweringError(lowered.saturated)
	}
	hits := lowered.hits
	ids := make([]string, 0, len(hits))
	changed := make([]changedSymbolRef, 0, len(hits))
	files := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.ID)
		changed = append(changed, changedSymbolRef{ID: h.ID, Name: h.Name, Kind: h.Kind, File: h.File})
		files = append(files, h.File)
	}
	// Retain every requested range path independently of the initial hits:
	// a range in a file whose declaration is not published yet resolves to
	// no hit, and dropping that file would drop it from the wait/label
	// scope, letting a positive proof be taken over a stale read. The
	// wait then re-reads (handleChangeContract) once the file publishes;
	// paths outside the request are never added.
	for _, sp := range specs {
		if absPath, relPath, err := s.resolveFilePath(ctx, sp.File); err == nil {
			files = append(files, s.resolveOverlayGraphPath(relPath, absPath))
		} else {
			files = append(files, sp.File)
		}
	}
	ids = dedupeStrings(ids)
	nodes := s.nodesForIDs(ctx, ids)
	p := &prediction{
		source:            "ranges",
		changed:           changed,
		changedIDs:        ids,
		impactIDs:         ids,
		nodes:             nodes,
		touchedFiles:      dedupeStrings(files),
		verificationFiles: verificationFilesForNodes(nodes),
	}
	s.predictImpact(ctx, p)
	return p, nil
}

func (s *Server) lowerSymbolSource(ctx context.Context, req mcp.CallToolRequest) (*prediction, error) {
	ids := splitSymbolIDField(req.GetString("symbols", ""))
	if len(ids) == 0 {
		return nil, fmt.Errorf("source=symbols requires a comma-separated `symbols` list")
	}
	for i, id := range ids {
		ids[i] = s.resolveSymbolID(ctx, id)
	}
	ids = dedupeStrings(ids)
	p := symbolPrediction(ids, s.nodesForIDs(ctx, ids))
	if len(p.impactIDs) > 0 {
		s.predictImpact(ctx, p)
	}
	return p, nil
}

// symbolPrediction takes resolved, distinct IDs. A detect bundle already
// has the walk for these exact seeds and supplies it instead of walking again.
func symbolPrediction(ids []string, nodes []*graph.Node) *prediction {
	changed := make([]changedSymbolRef, 0, len(nodes))
	files := make([]string, 0, len(nodes))
	// Like the diff and edit sources, keep locals and parameters (which
	// change.detect reports) in the inventory the rules evaluate, but seed
	// impact only from declarations: bindings have no callers of their own.
	bindings := make(map[string]bool)
	seedNodes := make([]*graph.Node, 0, len(nodes))
	for _, n := range nodes {
		if reach.IsImpactBinding(n.Kind) {
			bindings[n.ID] = true
		} else {
			seedNodes = append(seedNodes, n)
		}
		changed = append(changed, refFromNode(n))
		files = append(files, n.FilePath)
	}
	impactIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if !bindings[id] {
			impactIDs = append(impactIDs, id)
		}
	}
	return &prediction{
		source:            "symbols",
		changed:           changed,
		changedIDs:        ids,
		impactIDs:         impactIDs,
		nodes:             seedNodes,
		touchedFiles:      dedupeStrings(files),
		verificationFiles: verificationFilesForNodes(seedNodes),
	}
}

func (s *Server) lowerDiffSource(ctx context.Context, req mcp.CallToolRequest) (*prediction, error) {
	scope := strings.TrimSpace(req.GetString("scope", "unstaged"))
	base := strings.TrimSpace(req.GetString("base", ""))
	if base != "" && (scope == "" || scope == "unstaged") {
		scope = "compare"
	}
	if scope == "" {
		scope = "unstaged"
	}
	repoRoot, repoPrefix, rootErr := s.resolveDiffRoot(ctx, strings.TrimSpace(req.GetString("repo", "")))
	if rootErr != nil {
		return nil, rootErr
	}
	diff, err := contractGitDiffFn(ctx, s.readerFor(ctx), repoRoot, repoPrefix, scope, base)
	if err != nil {
		return nil, err
	}
	p := diffPrediction(repoPrefix, diff)
	s.predictDiff(ctx, p)
	return p, nil
}

// extraRuleFamilies returns the change-gate rule families beyond the always-on
// guards + architecture pair (guardRuleFamilies). Each implements
// analysis.RuleFamily; adding a family (events, taint) is a registration here,
// not a new pipeline branch.
func (s *Server) extraRuleFamilies() []analysis.RuleFamily {
	var fams []analysis.RuleFamily
	if len(s.eventRules) > 0 {
		fams = append(fams, analysis.EventBoundaryFamily{Rules: s.eventRules})
	}
	return fams
}

// evaluateChange runs every registered rule family over the changed set,
// reading through the request's reader so a gate fires on the caller's own
// buffers rather than on the last-indexed state.
func (s *Server) evaluateChange(ctx context.Context, p *prediction) []analysis.GuardViolation {
	if len(p.changedIDs) == 0 {
		return nil
	}
	violations := s.guardFindings(ctx, p)
	reader := s.readerFor(ctx)
	for _, fam := range s.extraRuleFamilies() {
		violations = append(violations, fam.Evaluate(reader, p.changedIDs)...)
	}
	return violations
}

// severityForViolation prefers the severity the rule stamped; absent that it
// falls back to a conservative family default (advisory rules warn).
func severityForViolation(v analysis.GuardViolation) string {
	if v.Severity != "" {
		return v.Severity
	}
	switch v.Kind {
	case "layer", "boundary", "fan_out", "caller_boundary", "co-change":
		return "warn"
	default:
		return "info"
	}
}

func familyForViolation(v analysis.GuardViolation) string {
	switch v.Kind {
	case "co-change":
		return "co_change"
	case "layer", "boundary", "fan_out", "caller_boundary":
		return "architecture"
	default:
		return "guards"
	}
}

// scoreChangeRisk folds blast radius and centrality into a 0..100 score.
func (s *Server) scoreChangeRisk(p *prediction) changeRisk {
	blast := 0
	lowerBound := false
	var impactRisk analysis.RiskLevel
	if p.impact != nil {
		blast = p.impact.ScoredTotal()
		lowerBound = p.impact.LowerBound
		impactRisk = p.impact.Risk
	}
	centrality := s.changeCentrality(p)
	maxPR, prNorm := centrality.maxPR, centrality.normalized()
	// saturate already answers on the 0..100 scale.
	score := int(0.6*saturate(float64(blast), 30) + 40*prNorm)
	if score > 100 {
		score = 100
	}

	tier := "low"
	switch {
	case score >= 67 || impactRisk == analysis.RiskHigh || impactRisk == analysis.RiskCritical:
		tier = "high"
	case score >= 34 || impactRisk == analysis.RiskMedium || impactRisk == riskUnknown || lowerBound:
		tier = "medium"
	}
	return changeRisk{Score: score, Tier: tier, PageRank: maxPR, BlastSize: blast, LowerBound: lowerBound}
}

var configExts = map[string]bool{
	".yaml": true, ".yml": true, ".json": true, ".toml": true, ".ini": true,
	".env": true, ".tf": true, ".hcl": true, ".conf": true, ".properties": true,
}

var docExts = map[string]bool{
	".md": true, ".markdown": true, ".rst": true, ".txt": true, ".adoc": true,
}

func allMatch(files []string, pred func(string) bool) bool {
	if len(files) == 0 {
		return false
	}
	for _, f := range files {
		if !pred(f) {
			return false
		}
	}
	return true
}

func isConfigFile(f string) bool {
	base := strings.ToLower(filepath.Base(f))
	if base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") || base == "makefile" {
		return true
	}
	return configExts[strings.ToLower(filepath.Ext(f))]
}

func isDocFile(f string) bool { return docExts[strings.ToLower(filepath.Ext(f))] }

// classifyChange tags the change behavioral / structural / runtime_drift /
// metadata_only — a pure function of the prediction, feeding both the risk
// reasoning and the verdict.
func classifyChange(p *prediction) string {
	if p.step != nil {
		renamedOnly := len(p.step.symbolsRenamed) > 0 &&
			len(p.step.symbolsAdded) == 0 &&
			len(p.step.symbolsRemoved) == 0 &&
			len(p.step.brokenCallers) == 0
		if renamedOnly {
			return "structural"
		}
	}
	if allMatch(p.touchedFiles, isConfigFile) {
		return "runtime_drift"
	}
	if len(p.changedIDs) == 0 {
		if allMatch(p.touchedFiles, isDocFile) {
			return "metadata_only"
		}
		// No symbols resolved and not pure-docs — most likely a non-indexed
		// or comment-only change; treat as metadata unless config-driven.
		return "metadata_only"
	}
	return "behavioral"
}

// verificationRepoPrefixes returns the repositories that contain changed
// files or seed symbols. Impacted dependents may live in other repositories,
// but they do not change the working directory in which this command runs.
func verificationRepoPrefixes(p *prediction) []string {
	prefixes := map[string]bool{}
	for _, prefix := range p.repoPrefixes {
		if prefix = strings.TrimSpace(prefix); prefix != "" {
			prefixes[prefix] = true
		}
	}
	for _, file := range p.verificationFiles {
		if prefix := strings.TrimSpace(file.repoPrefix); prefix != "" {
			prefixes[prefix] = true
		}
	}
	for _, n := range p.nodes {
		if n != nil && n.RepoPrefix != "" {
			prefixes[n.RepoPrefix] = true
		}
	}
	out := make([]string, 0, len(prefixes))
	for prefix := range prefixes {
		out = append(out, prefix)
	}
	sort.Strings(out)
	return out
}

func repoLocalVerificationPath(file, repoPrefix string, graphQualified bool) string {
	file = strings.TrimPrefix(strings.ReplaceAll(file, "\\", "/"), "./")
	prefix := strings.Trim(strings.ReplaceAll(repoPrefix, "\\", "/"), "/")
	if graphQualified && prefix != "" {
		file = strings.TrimPrefix(file, prefix+"/")
	}
	return file
}

func verificationPathInRepo(file, repoPrefix string) bool {
	prefix := strings.Trim(strings.ReplaceAll(repoPrefix, "\\", "/"), "/")
	if prefix == "" {
		return true
	}
	file = strings.TrimPrefix(strings.ReplaceAll(file, "\\", "/"), "./")
	return strings.HasPrefix(file, prefix+"/")
}

// errVerificationPathUnquotable: a package path with control characters is
// never put into a command.
var errVerificationPathUnquotable = errors.New("no verification command: a package path contains control characters")

// verificationGraphPath is file's graph path: repo-local paths gain the prefix.
func verificationGraphPath(file, repoPrefix string, graphQualified bool) string {
	file = strings.TrimPrefix(strings.ReplaceAll(file, "\\", "/"), "./")
	prefix := strings.Trim(strings.ReplaceAll(repoPrefix, "\\", "/"), "/")
	if graphQualified || prefix == "" {
		return file
	}
	return prefix + "/" + file
}

func verificationPackageDir(file, repoPrefix string, recursive, graphQualified bool) string {
	dir := path.Dir(repoLocalVerificationPath(file, repoPrefix, graphQualified))
	pkg := "."
	if dir != "." && dir != "" {
		pkg = "./" + strings.TrimPrefix(dir, "/")
	}
	if recursive {
		return strings.TrimSuffix(pkg, "/") + "/..."
	}
	return pkg
}

// goPackageLocation places a Go file, named by its graph path, in the
// checkout this request reads: the directory of the module that holds it and
// the package directory relative to that module. A view with no working copy,
// or a file under no go.mod, has no location.
func (s *Server) goPackageLocation(ctx context.Context, graphPath string) (moduleDir, pkgDir string, ok bool) {
	abs, err := s.resolveGraphPath(ctx, graphPath)
	if err != nil {
		return "", "", false
	}
	moduleDir = findGoModRoot(abs)
	if moduleDir == "" {
		return "", "", false
	}
	rel, err := filepath.Rel(moduleDir, filepath.Dir(abs))
	if err != nil {
		return "", "", false
	}
	return moduleDir, filepath.ToSlash(rel), true
}

// goPackageLocator binds goPackageLocation to one request.
func (s *Server) goPackageLocator(ctx context.Context) review.GoPackageLocator {
	return func(graphPath string) (string, string, bool) {
		return s.goPackageLocation(ctx, graphPath)
	}
}

// buildVerificationCommand synthesises the command that proves the change is
// safe — drawn from the covering tests of the changed set. With a locator
// that places every package on disk, each module's packages run from that
// module's directory; otherwise they are relative to the repository root.
func buildVerificationCommand(p *prediction, locate review.GoPackageLocator) (string, error) {
	files := p.verificationFiles
	if len(files) == 0 {
		files = make([]verificationFile, 0, len(p.touchedFiles))
		for _, file := range p.touchedFiles {
			files = append(files, verificationFile{path: file})
		}
	}

	goChange := false
	for _, file := range files {
		if strings.HasSuffix(strings.ReplaceAll(file.path, "\\", "/"), ".go") {
			goChange = true
			break
		}
	}

	prefixes := verificationRepoPrefixes(p)
	if len(prefixes) > 1 {
		return "", fmt.Errorf("cannot synthesize one verification command for multiple repositories: %s", strings.Join(prefixes, ", "))
	}
	repoPrefix := ""
	if len(prefixes) == 1 {
		repoPrefix = prefixes[0]
	}

	// Impact tests are graph-qualified and may include dependents from other
	// repositories. Keep only tests runnable from the changed repository;
	// refusing the entire command would discard valid local verification.
	testFiles := map[string]bool{}
	if p.impact != nil {
		for _, f := range p.impact.TestFiles {
			// Rust tests have target-specific Cargo selectors. A directory is
			// neither a Cargo invocation nor a Go package to pass to go test.
			if path.Ext(f) != ".rs" && verificationPathInRepo(f, repoPrefix) {
				testFiles[f] = true
			}
		}
	}
	if p.step != nil {
		for _, t := range p.step.testTargets {
			if strings.HasSuffix(strings.ReplaceAll(t, "\\", "/"), "_test.go") &&
				verificationPathInRepo(t, repoPrefix) {
				testFiles[t] = true
			}
		}
	}
	if len(testFiles) == 0 && !goChange {
		return "", nil
	}

	if len(testFiles) > 0 {
		dirs := map[string]bool{}
		for f, graphQualified := range testFiles {
			dirs[verificationPackageDir(f, repoPrefix, false, graphQualified)] = true
		}
		ds := make([]string, 0, len(dirs))
		for d := range dirs {
			ds = append(ds, d)
		}
		sort.Strings(ds)
		if goChange {
			graphPaths := make([]string, 0, len(testFiles))
			for f, graphQualified := range testFiles {
				graphPaths = append(graphPaths, verificationGraphPath(f, repoPrefix, graphQualified))
			}
			if pkgs, ok := review.LocateGoPackages(graphPaths, locate); ok {
				if cmd, ok := review.GoModuleCommand("test -race", pkgs, false); ok {
					return cmd, nil
				}
				return "", errVerificationPathUnquotable
			}
			words, ok := textsafe.ShellWords(ds...)
			if !ok {
				return "", errVerificationPathUnquotable
			}
			return "go test -race " + words, nil
		}
		labels := make([]string, len(ds))
		for i, d := range ds {
			labels[i] = textsafe.InlineLabel(d, 200)
		}
		return "run the covering tests in: " + strings.Join(labels, " "), nil
	}

	dirs := map[string]bool{}
	var graphPaths []string
	for _, file := range files {
		if strings.HasSuffix(strings.ReplaceAll(file.path, "\\", "/"), ".go") {
			dirs[verificationPackageDir(file.path, file.repoPrefix, true, false)] = true
			graphPaths = append(graphPaths, verificationGraphPath(file.path, file.repoPrefix, false))
		}
	}
	if pkgs, ok := review.LocateGoPackages(graphPaths, locate); ok {
		build, buildOK := review.GoModuleCommand("build", pkgs, true)
		test, testOK := review.GoModuleCommand("test -race", pkgs, true)
		if !buildOK || !testOK {
			return "", errVerificationPathUnquotable
		}
		return build + " && " + test, nil
	}
	ds := make([]string, 0, len(dirs))
	for d := range dirs {
		ds = append(ds, d)
	}
	sort.Strings(ds)
	if len(ds) > 0 {
		words, ok := textsafe.ShellWords(ds...)
		if !ok {
			return "", errVerificationPathUnquotable
		}
		return "go build " + words + " && go test -race " + words, nil
	}
	return "go build ./... && go test -race ./...", nil
}

// buildStopCondition states the checkable predicate that, once true, means the
// change is safe to land — the one field with no pre-existing source.
func buildStopCondition(p *prediction, risk changeRisk, verCmd string) string {
	var parts []string
	if p.step != nil && p.step.issues != 0 {
		parts = append(parts, "the incomplete simulation checks have been resolved")
	}
	if p.step != nil && len(p.step.brokenCallers) > 0 {
		parts = append(parts, fmt.Sprintf("the %d broken caller(s) are updated to the new signature", len(p.step.brokenCallers)))
	}
	if p.step != nil && len(p.step.brokenImplementors) > 0 {
		parts = append(parts, fmt.Sprintf("the %d affected interface implementor(s) are reconciled", len(p.step.brokenImplementors)))
	}
	parts = append(parts, "no new tree-sitter parse errors are introduced")
	if verCmd != "" {
		parts = append(parts, fmt.Sprintf("`%s` exits 0", verCmd))
	}
	if risk.Tier == "high" {
		parts = append(parts, "the blast radius has been reviewed (re-run change_contract to confirm the verdict clears)")
	}
	return "Done when " + strings.Join(parts, " AND ") + "."
}

// assembleEnvelope is the EMIT stage — fold prediction + violations + risk +
// classification into one verdict.
func (s *Server) assembleEnvelope(ctx context.Context, p *prediction, violations []analysis.GuardViolation) changeEnvelope {
	p, cargoCommands := s.rustContractTests(ctx, p)
	risk := s.scoreChangeRisk(p)
	verdict := verdictAllow
	var reasons []changeReason

	for _, v := range violations {
		sev := severityForViolation(v)
		reasons = append(reasons, changeReason{
			Family:     familyForViolation(v),
			Severity:   sev,
			Message:    v.Description,
			Confidence: 0.85,
			Symbol:     v.Violator,
		})
		verdict = escalate(verdict, verdictForSeverity(sev))
	}

	if p.step != nil && p.step.issues != 0 {
		r := changeReason{
			Family: "simulation_incomplete", Severity: "warn", Confidence: 1,
			Message: "Partial simulation: " + strings.Join(p.step.issues.reasons(), "; "),
		}
		if p.riskGate && p.step.issues.unknownTargets() {
			r.Family, r.Severity = "risk_gate", "error"
			r.Message += ". Cannot determine all required risk-gate targets."
		}
		reasons = append(reasons, r)
		verdict = escalate(verdict, verdictForSeverity(r.Severity))
	}
	if p.step != nil && len(p.step.brokenCallers) > 0 {
		reasons = append(reasons, changeReason{
			Family:     "broken_callers",
			Severity:   "error",
			Message:    fmt.Sprintf("%d caller(s) would no longer compile against the changed signature", len(p.step.brokenCallers)),
			Confidence: 0.95,
		})
		verdict = escalate(verdict, verdictRefuse)
	}
	if p.step != nil && len(p.step.brokenImplementors) > 0 {
		reasons = append(reasons, changeReason{
			Family:     "broken_implementors",
			Severity:   "error",
			Message:    fmt.Sprintf("%d interface implementor(s) would break", len(p.step.brokenImplementors)),
			Confidence: 0.9,
		})
		verdict = escalate(verdict, verdictRefuse)
	}

	if risk.Tier == "high" {
		reasons = append(reasons, changeReason{
			Family:     "risk",
			Severity:   "warn",
			Message:    fmt.Sprintf("high change risk (score %d, blast %d) — review impact before landing", risk.Score, risk.BlastSize),
			Confidence: 0.7,
		})
		verdict = escalate(verdict, verdictWarn)
	}

	// A partial simulation already explains its own cuts, including any
	// other step limits folded into the impact result.
	if p.impact != nil && (p.step == nil || p.step.issues == 0) {
		if p.impact.Truncated {
			message := "Impact is a lower bound: the graph lookup was incomplete. Retry after indexing or narrow the request."
			switch {
			case p.impact.SaveRunning:
				message = "Impact is a lower bound: a save was running during the lookup. Retry when it finishes."
			case p.impact.ResultLimitOnly:
				message = fmt.Sprintf("Impact is a lower bound: results are capped at %d per depth. Narrow the request to see more callers.", reach.MaxImpactEntriesPerTier)
			}
			reasons = append(reasons, changeReason{
				Family: "impact_incomplete", Severity: "warn", Confidence: 1,
				Message: message,
			})
			verdict = escalate(verdict, verdictWarn)
		}
		if p.impact.Pending {
			reasons = append(reasons, changeReason{
				Family: "impact_pending", Severity: "info", Confidence: 1,
				Message: "Relations of recent edits are still being resolved; check impact again shortly.",
			})
		}
	}

	if p.impact != nil && p.impact.UnverifiedParameterType {
		reasons = append(reasons, changeReason{
			Family:     "unverified_parameter_type",
			Severity:   "info",
			Message:    "Inferred parameter types are not scored and their callers are not followed.",
			Confidence: 1,
		})
	}

	// Co-change omissions: files this set historically moves with but left out.
	for _, r := range s.coChangeOmissions(p.touchedFiles) {
		reasons = append(reasons, r)
		verdict = escalate(verdict, verdictForSeverity(r.Severity))
	}

	// API-drift lens: focus the verdict on the public surface and its consumers.
	var apiSurface []apiSurfaceEntry
	if p.lens == "api" {
		var apiReasons []changeReason
		apiReasons, apiSurface = s.apiDriftReasons(ctx, p)
		for _, r := range apiReasons {
			reasons = append(reasons, r)
			verdict = escalate(verdict, verdictForSeverity(r.Severity))
		}
	}

	// Risk gate: load-bearing symbols need a fresh impact-review ack.
	if p.riskGate {
		for _, r := range s.riskGateReasons(ctx, p, risk) {
			reasons = append(reasons, r)
			verdict = escalate(verdict, verdictForSeverity(r.Severity))
		}
	}

	inference := contractRustInference(p)
	candidates, commands := s.rustTestCandidates(ctx, &inference)
	verCmd, verificationErr := buildVerificationCommand(p, s.goPackageLocator(ctx))
	if verificationErr == nil && len(cargoCommands) != 0 {
		if strings.HasPrefix(verCmd, "go ") {
			cargoCommands = append(cargoCommands, verCmd)
		} else if verCmd != "" {
			// A directory hint is useful guidance, not a shell command.
			reasons = append(reasons, changeReason{
				Family: "verification", Severity: "info", Message: verCmd, Confidence: 1,
			})
		}
		verCmd = strings.Join(cargoCommands, " && ")
	}
	if verificationErr != nil {
		reasons = append(reasons, changeReason{
			Family:     "verification",
			Severity:   "warn",
			Message:    verificationErr.Error(),
			Confidence: 1,
		})
		verdict = escalate(verdict, verdictWarn)
	}
	classification := classifyChange(p)
	stopCondition := buildStopCondition(p, risk, verCmd)
	if verificationErr != nil {
		stopCondition = "Done when repository-scoped verification commands have been run separately for every changed repository, all commands exit 0, and no new tree-sitter parse errors are introduced."
	}

	env := changeEnvelope{
		Verdict:             verdict,
		Source:              p.source,
		Classification:      classification,
		ChangedSymbols:      p.changed,
		Reasons:             reasons,
		Risk:                risk,
		VerificationCommand: verCmd,
		StopCondition:       stopCondition,
		EditStrategy:        s.buildEditStrategy(ctx, p),
		InferredCandidates:  candidates,
		InferredRunCommands: commands,
		APISurface:          apiSurface,
	}
	if p.impact != nil {
		env.Blast = map[string]any{
			"total_affected":       p.impact.TotalAffected,
			"risk":                 p.impact.Risk,
			"affected_communities": p.impact.AffectedCommunities,
			"affected_processes":   p.impact.AffectedProcesses,
			"test_files":           p.impact.TestFiles,
			"lower_bound":          p.impact.LowerBound,
		}
		if p.impact.Pending {
			env.Blast["pending"] = true
		}
		if p.impact.UnverifiedParameterType {
			env.Blast["unverified_parameter_type"] = true
			env.Blast["inferred_count"] = p.impact.InferredCount
		}
	}
	if p.step != nil && p.step.issues != 0 {
		if env.Blast == nil {
			env.Blast = make(map[string]any)
		}
		p.step.issues.apply(env.Blast)
		assessed := p.impact != nil && p.impact.Risk != riskUnknown
		env.Blast["assessed"] = assessed
		if !assessed {
			delete(env.Blast, "total_affected")
		}
	}
	if env.ChangedSymbols == nil {
		env.ChangedSymbols = []changedSymbolRef{}
	}
	if env.Reasons == nil {
		env.Reasons = []changeReason{}
	}
	return env
}

func changeLoweringError(ctx context.Context, err error) (*mcp.CallToolResult, error) {
	if ctxErr := requestContextError(ctx, err); ctxErr != nil {
		return nil, ctxErr
	}
	return mcp.NewToolResultError(err.Error()), nil
}

func (s *Server) handleChangeContract(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s == nil || s.graph == nil {
		return mcp.NewToolResultError("change_contract: server not fully initialised"), nil
	}
	// Snapshot the unpublished edits before the walk; the changed symbols
	// that scope the label are known only once it has run.
	gaps := s.laggingMutationReceipts(ctx)
	p, err := s.lowerChange(ctx, req)
	if err != nil {
		return changeLoweringError(ctx, err)
	}
	if req.GetBool("ack", false) {
		return s.handleRiskAck(ctx, req, p)
	}
	freshness := takeRequestFreshness(&req)
	behind := freshness.requireFresh &&
		s.labelRelations(ctx, gaps, p.changedIDs, p.touchedFiles).state != ""
	waitStarted := time.Now()
	if err := s.awaitConsumerFreshness(ctx, req, "relations", p.changedIDs, p.touchedFiles, time.Time{}); err != nil {
		return nil, err
	}
	waited := time.Since(waitStarted)
	// The change had to be read to learn what to wait for. If an edit in that
	// scope was unpublished then and is published now, that read is out of
	// date: take new evidence and read again. Otherwise the label still says
	// what the answer lacks.
	if behind && s.freshnessFor(ctx, "relations", p.changedIDs, p.touchedFiles).state == "" {
		var release func()
		ctx, gaps, release = s.renewReadEvidence(ctx, req)
		defer release()
		if p, err = s.lowerChange(ctx, req); err != nil {
			return changeLoweringError(ctx, err)
		}
	}
	violations := s.evaluateChange(ctx, p)
	env := s.assembleEnvelope(ctx, p, violations)
	// Label the files actually touched (including requested ranges with
	// no hit yet), not the changed symbols alone.
	label := s.labelRelations(ctx, gaps, p.changedIDs, p.touchedFiles)
	res, err := s.respondJSONOrTOON(ctx, req, label.labelled(env))
	res = label.decorate(res)
	if err == nil && freshness.requireFresh && label.state != "" {
		res = s.labelConsumerFreshness(label, waited, res)
	}
	if err == nil && freshness.requireFresh && label.state == "" && p.whole() {
		res = s.proveConsumerFreshness(ctx, req, freshness, p.changedIDs, p.touchedFiles, waited, res)
	}
	return res, err
}
