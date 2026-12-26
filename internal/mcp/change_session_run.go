package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// The operations on a change record. A planned change is begun before editing
// and finished after it; an existing diff is validated in one call and only
// keeps a record so that a partial answer can be continued. Both end in the
// same evaluation and the same report.

const (
	changeModePlanned = "planned"
	changeModeDiff    = "diff"

	changeMaxIntent    = 8 << 10
	changeMaxSignature = 8 << 10
	changeMaxSymbols   = 256
	changeMaxProposals = 64
	// changeMaxTargets bounds the declarations a file selector expands to.
	changeMaxTargets = 1024
	// changeMaxItems caps the example list of a coverage entry.
	changeMaxItems = 64
	// changeMaxRelationBytes is the largest relation evidence a record keeps
	// for reuse. Beyond it the evidence is recomputed; the report is whole.
	changeMaxRelationBytes = 2 << 20
)

// changeProposalInput is a signature a caller intends to give a declaration.
type changeProposalInput struct {
	Symbol    string
	Signature string
}

// changeAnchors selects declarations: symbols or one file, plus the subjects
// of the proposals.
type changeAnchors struct {
	Symbols   []string
	File      string
	Proposals []changeProposalInput
}

func (a changeAnchors) empty() bool {
	return len(a.Symbols) == 0 && a.File == "" && len(a.Proposals) == 0
}

func (a changeAnchors) validate() error {
	invalid := func(message string) error {
		return &changeError{changeInvalid, message, "correct the arguments"}
	}
	if a.File != "" && len(a.Symbols) > 0 {
		return invalid("give a file or symbols, not both")
	}
	if len(a.Symbols) > changeMaxSymbols || len(a.Proposals) > changeMaxProposals {
		return invalid(fmt.Sprintf("a change record takes at most %d symbols and %d proposals", changeMaxSymbols, changeMaxProposals))
	}
	for _, symbol := range a.Symbols {
		if strings.TrimSpace(symbol) == "" {
			return invalid("a symbol is empty")
		}
	}
	for _, p := range a.Proposals {
		if strings.TrimSpace(p.Symbol) == "" || strings.TrimSpace(p.Signature) == "" || len(p.Signature) > changeMaxSignature {
			return invalid("a proposal needs a symbol and a signature of at most 8 KiB")
		}
	}
	return nil
}

// changeTarget is one selected declaration, or the reason a selector did not
// resolve to exactly one.
type changeTarget struct {
	Selector   string   `json:"selector"`
	ID         string   `json:"id,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	File       string   `json:"file,omitempty"` // repository-relative
	Line       int      `json:"line,omitempty"`
	Problem    string   `json:"problem,omitempty"`
	Candidates []string `json:"candidates,omitempty"`
	// Status is set once there is an observation to compare with: untouched,
	// file_changed, edited, missing, pending or unresolved.
	Status string `json:"status,omitempty"`
}

// changeProposal is one proposal with its check and its outcome.
type changeProposal struct {
	Target    changeTarget `json:"target"`
	Signature string       `json:"signature"`
	Indexed   string       `json:"indexed_signature,omitempty"`  // when the proposal was made
	ShapeHash string       `json:"indexed_shape_hash,omitempty"` // Rust types have no call signature
	Check     *changeCheck `json:"preflight,omitempty"`
	// Outcome compares the declaration as it is now with the proposal:
	// unchanged, matches, parameters_match, differs, missing, pending or
	// unable_to_verify. Empty before the first observation after begin.
	Outcome string `json:"outcome,omitempty"`
	// Edited says that the graph shows the declaration changed since then.
	Edited bool `json:"edited,omitempty"`
	// Untouched are the predicted conflicts in files that have not changed
	// since begin, once the declaration has.
	Untouched []analysis.ContractViolation `json:"untouched_sites,omitempty"`
	// Unconfirmed are those in files that did change, for whatever reason, or
	// that belong to another repository, as long as the graph does not show
	// that the conflict is gone.
	Unconfirmed []analysis.ContractViolation `json:"unconfirmed_sites,omitempty"`
}

// changeImpact summarizes one set of relations.
type changeImpact struct {
	Seeds      int                    `json:"seeds"`
	Affected   int                    `json:"affected"`
	Inferred   int                    `json:"inferred,omitempty"`
	LowerBound bool                   `json:"lower_bound,omitempty"`
	Risk       string                 `json:"risk"`
	Direct     []analysis.ImpactEntry `json:"direct"`
	Tests      changeTests            `json:"tests"`
}

// changeReport is the answer of every operation, and what a record keeps to
// answer again.
type changeReport struct {
	ID          string    `json:"change_id"`
	Mode        string    `json:"mode"`
	Intent      string    `json:"intent,omitempty"`
	Scope       string    `json:"scope"`
	BaseRef     string    `json:"base_ref,omitempty"`
	Revision    int       `json:"revision"`
	Observation string    `json:"observation"`
	ObservedAt  time.Time `json:"observed_at"`
	Closed      bool      `json:"closed"`
	// Saved marks a report read back from the record. It describes
	// ObservedAt, not the present.
	Saved bool `json:"saved,omitempty"`

	Verdict  changeVerdict  `json:"verdict"`
	Complete bool           `json:"complete"`
	Reasons  []changeReason `json:"reasons"`
	Risk     changeRisk     `json:"risk"`

	Files   []changeFile       `json:"files"`
	Symbols []changedSymbolRef `json:"changed_symbols"`
	Removed []changedSymbolRef `json:"removed_declarations,omitempty"`
	Targets []changeTarget     `json:"targets,omitempty"`
	// Candidates are suggestions found from the intent. Nothing was checked
	// for them, and none is a target until a refresh names it.
	Candidates []changeCandidate `json:"candidates,omitempty"`
	Proposals  []changeProposal  `json:"proposals,omitempty"`
	Planned    *changeImpact     `json:"planned,omitempty"`  // reach of the targets
	Observed   *changeImpact     `json:"observed,omitempty"` // reach of the edits

	Coverage []changeCoverage `json:"coverage"`
	Work     changeWork       `json:"work"`
	// External are checks Gortex does not run.
	External   []string `json:"external_checks,omitempty"`
	NextAction string   `json:"next_action"`
}

// changeState is everything a record retains. It is only ever held encoded.
type changeState struct {
	Mode     string             `json:"mode"`
	Intent   string             `json:"intent,omitempty"`
	Scope    string             `json:"scope"`
	BaseRef  string             `json:"base_ref,omitempty"`
	Binding  changeBinding      `json:"binding"`
	Baseline *changeObservation `json:"baseline"`
	Targets  []changeTarget     `json:"targets,omitempty"`
	// Candidates is null until a localization finished.
	Candidates []changeCandidate `json:"candidates"`
	Proposals  []changeProposal  `json:"proposals,omitempty"`
	// Checks holds, by declaration, the last complete check of a proposal
	// against the declaration as it was when the proposal was made.
	Checks     map[string]*changeCheck     `json:"checks,omitempty"`
	Predicted  []string                    `json:"predicted_files"` // null until predicted
	Relations  map[string]*changeRelations `json:"relations,omitempty"`
	Signatures []changeSignature           `json:"signatures,omitempty"`
	Report     *changeReport               `json:"report"`
}

// Keys of changeState.Relations.
const (
	changeOfTargets = "targets"
	changeOfEdits   = "edits"
)

func decodeChangeState(state []byte) (*changeState, error) {
	st := &changeState{}
	if err := json.Unmarshal(state, st); err != nil {
		return nil, fmt.Errorf("read change record: %w", err)
	}
	return st, nil
}

// encode returns the state to retain. Relations that are incomplete or too
// large are left out, which only means that the next call computes them again.
func (st *changeState) encode() ([]byte, error) {
	kept := *st
	kept.Relations = make(map[string]*changeRelations, len(st.Relations))
	for key, rel := range st.Relations {
		if !rel.Complete {
			continue
		}
		raw, err := json.Marshal(rel)
		if err != nil {
			return nil, err
		}
		if len(raw) <= changeMaxRelationBytes {
			kept.Relations[key] = rel
		}
	}
	return json.Marshal(&kept)
}

// changeOwner is the session that owns the records of this request. The
// embedded stdio server has one unnamed session. Any other request without an
// id would share its records with every caller like it, so it gets none.
func changeOwner(ctx context.Context) (string, error) {
	id := SessionIDFromContext(ctx)
	if id == "" && !isEmbeddedStdio(ctx) {
		return "", &changeError{changeNoSession, "a change record belongs to an MCP session, and this request names none",
			"send the Mcp-Session-Id header, or use the change operations that keep no record"}
	}
	return id, nil
}

// changeBegin records a planned change: the working copy as it is now and a
// check of what the plan will affect.
func (s *Server) changeBegin(ctx context.Context, intent, repo string, anchors changeAnchors) (*changeReport, error) {
	intent = strings.TrimSpace(intent)
	if intent == "" || len(intent) > changeMaxIntent {
		return nil, &changeError{changeInvalid, "begin needs an intent of at most 8 KiB", "say what the change is for"}
	}
	if err := anchors.validate(); err != nil {
		return nil, err
	}
	owner, err := changeOwner(ctx)
	if err != nil {
		return nil, err
	}
	binding, err := s.bindChange(ctx, repo)
	if err != nil {
		return nil, err
	}
	st := &changeState{Mode: changeModePlanned, Intent: intent, Scope: "all", Binding: binding}
	op, ctx, err := s.changes.start(ctx, owner)
	if err != nil {
		return nil, err
	}
	defer op.release()

	budget := newDetectBudget(ctx)
	baseline, diff, err := s.observeChange(ctx, budget, binding, "all", "")
	if err != nil {
		return nil, changeRunError(ctx, err)
	}
	if !baseline.proven() {
		return nil, &changeError{changeBaselineUnsure,
			"the files already changed cannot all be read, so later edits could not be told from them: " + baseline.unproven(),
			"clean up those files, or validate the diff after editing"}
	}
	st.Baseline = baseline
	if err := s.changeResolveTargets(ctx, st, anchors); err != nil {
		return nil, changeRunError(ctx, err)
	}
	run := s.newChangeRun(ctx, budget, st, baseline, baseline)
	run.localizing = true
	report := &changeReport{Files: changeFiles(ctx, binding.Root, baseline, baseline, diff), Symbols: []changedSymbolRef{}}
	if err := run.checkPlan(ctx, report); err != nil {
		return nil, changeRunError(ctx, err)
	}
	return s.changePublish(ctx, op, run, report, false)
}

// changeValidate checks an existing diff. It says nothing about intent or
// about who made the edits.
func (s *Server) changeValidate(ctx context.Context, repo, scope, baseRef string) (*changeReport, error) {
	switch scope {
	case "all", "unstaged", "staged":
		if baseRef != "" {
			return nil, &changeError{changeInvalid, "base_ref applies to the compare scope only", "drop it or use scope compare"}
		}
	case "compare":
		if baseRef == "" {
			return nil, &changeError{changeInvalid, "the compare scope needs a base_ref", "name the ref to compare with"}
		}
	default:
		return nil, &changeError{changeInvalid, "validate needs a scope", "use all, unstaged, staged or compare"}
	}
	owner, err := changeOwner(ctx)
	if err != nil {
		return nil, err
	}
	binding, err := s.bindChange(ctx, repo)
	if err != nil {
		return nil, err
	}
	st := &changeState{Mode: changeModeDiff, Scope: scope, BaseRef: baseRef, Binding: binding}
	op, ctx, err := s.changes.start(ctx, owner)
	if err != nil {
		return nil, err
	}
	defer op.release()
	report, err := s.changeCheckDiff(ctx, op, st)
	return report, changeRunError(ctx, err)
}

// changeRefresh reconciles a planned change without closing it. New anchors
// replace the targets and proposals, and are checked against the code as it is
// now. The baseline stays the one of begin.
func (s *Server) changeRefresh(ctx context.Context, id string, anchors changeAnchors) (*changeReport, error) {
	if err := anchors.validate(); err != nil {
		return nil, err
	}
	return s.changeContinue(ctx, id, func(ctx context.Context, op *changeOp, st *changeState) (*changeReport, error) {
		if st.Mode != changeModePlanned {
			return nil, &changeError{changeInvalid, "refresh is for a planned change", "continue this record with finish"}
		}
		if op.closed {
			return nil, &changeError{changeInvalid, "the change record is closed", "read it with status, or begin again"}
		}
		if !anchors.empty() {
			if err := s.changeResolveTargets(ctx, st, anchors); err != nil {
				return nil, err
			}
		}
		return s.changeReconcile(ctx, op, st, false)
	})
}

// changeFinish validates a record and closes it once nothing more can be
// checked, also when it found violations or when a gap remains that no later
// call could close. Such a report stays incomplete. A closed record answers its
// last report.
func (s *Server) changeFinish(ctx context.Context, id string) (*changeReport, error) {
	return s.changeContinue(ctx, id, func(ctx context.Context, op *changeOp, st *changeState) (*changeReport, error) {
		if op.closed {
			st.Report.Saved = true
			return st.Report, nil
		}
		if st.Mode == changeModeDiff {
			return s.changeCheckDiff(ctx, op, st)
		}
		return s.changeReconcile(ctx, op, st, true)
	})
}

// changeStatus returns a record's last report without checking anything.
func (s *Server) changeStatus(ctx context.Context, id string) (*changeReport, error) {
	owner, err := changeOwner(ctx)
	if err != nil {
		return nil, err
	}
	snapshot, err := s.changes.read(owner, id)
	if err != nil {
		return nil, err
	}
	st, err := decodeChangeState(snapshot.state)
	if err != nil {
		return nil, err
	}
	if err := s.rebindChange(ctx, st.Binding); err != nil {
		return nil, err
	}
	st.Report.Saved = true
	return st.Report, nil
}

// changeSummary is one line of a session's list of records.
type changeSummary struct {
	ID         string    `json:"change_id"`
	Mode       string    `json:"mode"`
	Intent     string    `json:"intent,omitempty"`
	Scope      string    `json:"scope"`
	Repo       string    `json:"repo,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
	Complete   bool      `json:"complete"`
	Closed     bool      `json:"closed"`
	Busy       bool      `json:"busy,omitempty"`
}

// changeList names the session's records in repositories it may still read.
func (s *Server) changeList(ctx context.Context) ([]changeSummary, error) {
	owner, err := changeOwner(ctx)
	if err != nil {
		return nil, err
	}
	out := []changeSummary{}
	for _, snapshot := range s.changes.list(owner) {
		st, err := decodeChangeState(snapshot.state)
		if err != nil {
			return nil, err
		}
		if s.repoPrefixInSessionScope(ctx, st.Binding.RepoPrefix, "the record's repository") != nil {
			continue
		}
		out = append(out, changeSummary{ID: snapshot.ID, Mode: st.Mode, Intent: st.Intent, Scope: st.Scope,
			Repo: st.Binding.RepoPrefix, ObservedAt: st.Report.ObservedAt, Complete: st.Report.Complete,
			Closed: snapshot.Closed, Busy: snapshot.Busy})
	}
	return out, nil
}

// changeDiscard drops a record and cancels the call working on it. It touches
// no file, and needs no access to the repository.
func (s *Server) changeDiscard(ctx context.Context, id string) error {
	owner, err := changeOwner(ctx)
	if err != nil {
		return err
	}
	return s.changes.discard(owner, id)
}

// changeContinue claims a record, checks that the request may use it and hands
// its decoded state to work.
func (s *Server) changeContinue(ctx context.Context, id string, work func(context.Context, *changeOp, *changeState) (*changeReport, error)) (*changeReport, error) {
	owner, err := changeOwner(ctx)
	if err != nil {
		return nil, err
	}
	op, ctx, err := s.changes.resume(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	defer op.release()
	st, err := decodeChangeState(op.state)
	if err != nil {
		return nil, err
	}
	if err := s.rebindChange(ctx, st.Binding); err != nil {
		return nil, changeRunError(ctx, err)
	}
	report, err := work(ctx, op, st)
	return report, changeRunError(ctx, err)
}

// changeRunError prefers the reason the operation's context ended.
func changeRunError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := changeContextError(ctx); ctxErr != nil {
		return ctxErr
	}
	return err
}

// changeCheckDiff validates the record's diff. The first observation binds the
// record; a later one has to equal it.
func (s *Server) changeCheckDiff(ctx context.Context, op *changeOp, st *changeState) (*changeReport, error) {
	budget := newDetectBudget(ctx)
	obs, diff, err := s.observeChange(ctx, budget, st.Binding, st.Scope, st.BaseRef)
	if err != nil {
		return nil, err
	}
	if st.Baseline != nil && st.Baseline.Digest != obs.Digest {
		return nil, &changeError{changeInputsMoved, "the diff this record validates has changed",
			"its progress cannot be continued; validate again"}
	}
	st.Baseline = obs
	tree := obs
	if st.Scope != "all" {
		if tree, _, err = s.observeChange(ctx, budget, st.Binding, "all", ""); err != nil {
			return nil, err
		}
	}
	run := s.newChangeRun(ctx, budget, st, obs, tree)
	run.files = changeFiles(ctx, st.Binding.Root, nil, obs, diff)
	report, err := run.evaluate(ctx, diff)
	if err != nil {
		return nil, err
	}
	return s.changePublish(ctx, op, run, report, true)
}

// changeReconcile compares the working copy with a planned record's baseline
// and validates what changed since.
func (s *Server) changeReconcile(ctx context.Context, op *changeOp, st *changeState, closing bool) (*changeReport, error) {
	budget := newDetectBudget(ctx)
	obs, diff, err := s.observeChange(ctx, budget, st.Binding, "all", "")
	if err != nil {
		return nil, err
	}
	if obs.Head != st.Baseline.Head {
		return nil, &changeError{changeHeadMoved, "HEAD is not the commit this change began from",
			"the baseline no longer applies; begin again, or validate the diff"}
	}
	run := s.newChangeRun(ctx, budget, st, obs, obs)
	run.localizing = !closing
	run.files = changeFiles(ctx, st.Binding.Root, st.Baseline, obs, diff)
	report, err := run.evaluate(ctx, narrowChange(run.files, diff))
	if err != nil {
		return nil, err
	}
	return s.changePublish(ctx, op, run, report, closing)
}

// changePublish observes the inputs once more and saves the report. Edits made
// while the check ran make it partial; so does running out of time to look.
func (s *Server) changePublish(ctx context.Context, op *changeOp, run *changeRun, report *changeReport, closing bool) (*changeReport, error) {
	st := run.st
	moved, err := run.inputsMoved(ctx)
	if err != nil {
		return nil, changeRunError(ctx, err)
	}
	if moved != "" {
		run.cover(changeCoverage{Check: "stability", Unit: "observations", Processed: 1, Total: changeTotal(2),
			State: changePartial, WaitingHelps: true, Detail: moved})
	}
	run.coverPublication(ctx)
	run.conclude(report, closing)
	report.ID, report.Mode, report.Intent, report.Scope, report.BaseRef = op.id, st.Mode, st.Intent, st.Scope, st.BaseRef
	report.Observation, report.ObservedAt = run.obs.Digest, s.changes.clock().UTC()
	report.Revision = 1
	if st.Report != nil {
		report.Revision = st.Report.Revision + 1
	}
	st.Report = report
	state, err := st.encode()
	if err != nil {
		return nil, err
	}
	if callerCancelled(ctx) {
		return nil, changeContextError(ctx)
	}
	if err := op.publish(state, report.Closed); err != nil {
		return nil, err
	}
	return report, nil
}

// changeResolveTargets replaces the record's targets and proposals. A selector
// that does not name exactly one declaration of the bound repository stays
// unresolved, with candidates; nothing is chosen for the caller.
func (s *Server) changeResolveTargets(ctx context.Context, st *changeState, anchors changeAnchors) error {
	var targets []changeTarget
	if anchors.File != "" {
		selected, refusal := s.fileSymbolIDs(ctx, anchors.File)
		if refusal != nil {
			return &changeError{changeInvalid, "the file selects no indexed declaration of this repository", "check the path, or name symbols"}
		}
		ids := selected.IDs
		if len(ids) > changeMaxTargets {
			return &changeError{changeLimit, fmt.Sprintf("the file has %d declarations, more than %d", len(ids), changeMaxTargets), "name the symbols that change"}
		}
		for _, id := range ids {
			targets = append(targets, s.changeTargetFor(ctx, st.Binding, id))
		}
	}
	for _, symbol := range anchors.Symbols {
		targets = append(targets, s.changeTargetFor(ctx, st.Binding, strings.TrimSpace(symbol)))
	}
	proposals := make([]changeProposal, 0, len(anchors.Proposals))
	for _, p := range anchors.Proposals {
		target := s.changeTargetFor(ctx, st.Binding, strings.TrimSpace(p.Symbol))
		for _, earlier := range proposals {
			if earlier.Target.Selector == target.Selector || target.ID != "" && earlier.Target.ID == target.ID {
				return &changeError{changeInvalid, "two proposals name the same declaration", "keep one"}
			}
		}
		targets = append(targets, target)
		proposal := changeProposal{Target: target, Signature: p.Signature}
		if node := s.changeNode(ctx, target.ID); node != nil {
			proposal.Indexed, _ = node.Meta["signature"].(string)
			proposal.ShapeHash, _ = node.Meta["rust_decl_hash"].(string)
		}
		proposals = append(proposals, proposal)
	}
	st.Targets = nil
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		key := target.ID
		if key == "" {
			key = "\x00" + target.Selector
		}
		if !seen[key] {
			seen[key] = true
			st.Targets = append(st.Targets, target)
		}
	}
	st.Proposals, st.Checks, st.Predicted = proposals, nil, nil
	if len(st.Targets) > 0 {
		st.Candidates = nil
	}
	return nil
}

func (s *Server) changeNode(ctx context.Context, id string) *graph.Node {
	if reader := s.readerFor(ctx); reader != nil && id != "" {
		return reader.GetNode(id)
	}
	return nil
}

func (s *Server) changeTargetFor(ctx context.Context, b changeBinding, selector string) changeTarget {
	target := changeTarget{Selector: selector}
	inRepo := func(ids []string) []string {
		var kept []string
		for _, id := range ids {
			if node := s.changeNode(ctx, id); node != nil && node.RepoPrefix == b.RepoPrefix {
				kept = append(kept, id)
			}
		}
		return kept
	}
	id, candidates := s.resolveSymbolTarget(ctx, selector)
	node := s.changeNode(ctx, id)
	if node == nil {
		if len(candidates) == 0 {
			// Offer what the last part of a qualified name matches.
			candidates = s.resolveNameToIDs(ctx, selector[strings.LastIndexAny(selector, ":./")+1:])
		} else if kept := inRepo(candidates); len(kept) == 1 {
			node = s.changeNode(ctx, kept[0])
		}
	}
	switch {
	case node == nil:
		target.Candidates = capStrings(inRepo(candidates), changeMaxItems)
		target.Problem = "no indexed declaration has this name"
		if len(target.Candidates) > 0 {
			target.Problem = "the name does not select one declaration; repeat it as one of the candidates"
		}
	case node.RepoPrefix != b.RepoPrefix || !s.nodeInSessionScope(ctx, node):
		target.Problem = "the declaration is not in the record's repository"
	case reach.IsImpactBinding(node.Kind) || node.Kind == graph.KindFile:
		target.Problem = "a file, local or parameter cannot be a target; name its declaration"
	default:
		target.ID, target.Kind, target.Line = node.ID, string(node.Kind), node.StartLine
		target.File = analysis.RepoRelPath(b.RepoPrefix, node.FilePath, analysis.GraphKeyedPath)
	}
	return target
}

// changeRun is one evaluation of a record. It belongs to one call.
type changeRun struct {
	s       *Server
	st      *changeState
	budget  *detectBudget
	obs     *changeObservation // the selected change
	tree    *changeObservation // the whole working copy, which holds every possible caller
	files   []changeFile       // nil at begin, when there is nothing to compare yet
	reader  graph.Reader       // nil while the graph cannot speak for the working copy
	witness changeWitness
	// versions is what the graph holds of obs.
	versions changeVersions
	settled  bool // no edit that could add a relation is waiting for the graph
	// localizing says that suggestions from the intent are still of use.
	localizing bool
	gaps       []*mutationReceipt
	seeds      []string // every declaration whose relations were read
	label      relationFreshness
	deadline   time.Time
	coverage   []changeCoverage
	work       changeWork
}

func changeTotal(n int) *int { return &n }

func (r *changeRun) cover(c changeCoverage) {
	c.Items = capStrings(c.Items, changeMaxItems)
	r.coverage = append(r.coverage, c)
}

// newChangeRun settles what the evaluation reads: it waits briefly for edits
// in the working copy to be published and records which are not.
func (s *Server) newChangeRun(ctx context.Context, budget *detectBudget, st *changeState, obs, tree *changeObservation) *changeRun {
	r := &changeRun{s: s, st: st, budget: budget, obs: obs, tree: tree}
	pending, freshnessErr := false, error(nil)
	if st.Binding.CheckoutID != "" {
		pending, freshnessErr = s.mutationFreshnessSummaryForRepos(ctx, st.Binding.RepoPrefix)
	}
	if status, detail := checkoutGraphStatus(ctx, pending, freshnessErr); status != "ready" {
		r.cover(changeCoverage{Check: "graph", Unit: "files", Total: changeTotal(len(tree.Paths)),
			State: changePending, WaitingHelps: status == "pending", Detail: detail})
		return r
	}
	r.reader = s.readerFor(ctx)
	r.deadline = budget.bound(relationWaitDeadline(ctx, requestFreshness{}))
	if keys := r.treeKeys(); len(keys) > 0 {
		r.label = s.awaitRelationFreshness(ctx, nil, keys, r.deadline)
	}
	r.gaps = s.laggingMutationReceipts(ctx)
	// Read the revision first: a publication during the version check below
	// then makes the witness stale rather than wrong.
	r.witness = s.newChangeWitness(ctx, r.reader, st.Binding, tree)
	versions := s.changeGraphVersions(ctx, r.reader, st.Binding, tree)
	r.settled = r.label.state == "" && len(versions.pending)+len(versions.unverified) == 0 && !tree.Truncated
	r.coverVersions("relations", tree, versions)
	r.versions = versions
	if obs != tree {
		r.versions = s.changeGraphVersions(ctx, r.reader, st.Binding, obs)
		r.coverVersions("selected_content", obs, r.versions)
	}
	return r
}

func (r *changeRun) treeKeys() []string {
	keys := make([]string, 0, len(r.tree.Paths))
	for _, path := range r.tree.sortedPaths() {
		keys = append(keys, analysis.GraphKey(r.st.Binding.RepoPrefix, path, analysis.RepoRelativePath))
	}
	return keys
}

// coverVersions reports whether the graph holds what obs selected. For the
// working tree this is the coverage of every relation: a caller in a file the
// graph has not read is invisible to all checks alike.
func (r *changeRun) coverVersions(check string, obs *changeObservation, v changeVersions) {
	total := len(obs.Paths) - v.skipped
	entry := changeCoverage{Check: check, Unit: "files", State: changeCovered,
		Processed: total - len(v.pending) - len(v.unverified), Total: changeTotal(total)}
	var details []string
	if v.skipped > 0 {
		details = append(details, fmt.Sprintf("%d changed files are not indexed", v.skipped))
	}
	if len(v.pending) > 0 {
		entry.State, entry.WaitingHelps, entry.Items = changePending, true, v.pending
		details = append(details, "the graph has not read the current version of the listed files")
	}
	if len(v.unverified) > 0 || obs.Truncated {
		entry.State = changeUnsure
		entry.Items = append(slices.Clone(v.pending), v.unverified...)
		details = append(details, v.reasons...)
	}
	if obs.Truncated {
		entry.Total = nil
		details = append(details, "there are more untracked files than were listed")
	}
	entry.Detail = strings.Join(details, "; ")
	r.cover(entry)
}

// checkPlan evaluates the targets of a planned change before it is made.
func (r *changeRun) checkPlan(ctx context.Context, report *changeReport) error {
	if r.reader == nil {
		return nil
	}
	p, err := r.planned(ctx, report)
	if err != nil {
		return err
	}
	r.predict(p)
	r.judge(ctx, report, p)
	return nil
}

// planned computes the reach of the targets and checks the proposals.
func (r *changeRun) planned(ctx context.Context, report *changeReport) (*prediction, error) {
	st := r.st
	p := &prediction{source: "symbols", repoPrefixes: []string{st.Binding.RepoPrefix}}
	if len(st.Targets) == 0 {
		r.cover(changeCoverage{Check: "targets", Unit: "symbols", State: changeCovered, Total: changeTotal(0),
			Detail: "no target is confirmed, so nothing was checked against the plan"})
		return p, r.localize(ctx, report)
	}
	var unresolved []string
	for _, target := range st.Targets {
		if target.ID == "" {
			unresolved = append(unresolved, target.Selector)
			continue
		}
		if node := r.reader.GetNode(target.ID); node != nil {
			p.nodes = append(p.nodes, node)
			p.changed = append(p.changed, refFromNode(node))
			p.changedIDs = append(p.changedIDs, node.ID)
			p.touchedFiles = append(p.touchedFiles, target.File)
		}
	}
	p.impactIDs, p.touchedFiles = p.changedIDs, dedupeStrings(p.touchedFiles)
	p.verificationFiles = verificationFilesForNodes(p.nodes)
	entry := changeCoverage{Check: "targets", Unit: "symbols", State: changeCovered,
		Processed: len(st.Targets) - len(unresolved), Total: changeTotal(len(st.Targets))}
	if len(unresolved) > 0 {
		entry.State, entry.Items, entry.Detail = changeUnsure, unresolved, "refresh the record with exact symbol ids"
	}
	r.cover(entry)

	settled := r.settledFor(ctx, p.impactIDs)
	rel, err := r.relations(ctx, changeOfTargets, p, settled)
	if err != nil {
		return nil, err
	}
	report.Planned = summarizeRelations(rel, p)
	r.checkProposals(ctx, settled)
	return p, nil
}

// settledFor also asks for edits the freshness tracker knows of outside the
// changed files, such as one in another repository that names a seed.
func (r *changeRun) settledFor(ctx context.Context, ids []string) bool {
	if len(ids) == 0 {
		return r.settled
	}
	r.seeds = append(r.seeds, ids...)
	label := r.s.awaitRelationFreshness(ctx, ids, r.treeKeys(), r.deadline)
	r.label = r.label.merge(label)
	return r.settled && label.state == ""
}

func (r *changeRun) relations(ctx context.Context, key string, p *prediction, settled bool) (*changeRelations, error) {
	rel, err := r.s.changeRelationsFor(ctx, r.budget, p, r.witness, settled, r.st.Relations[key], &r.work)
	if err != nil {
		return nil, err
	}
	if r.st.Relations == nil {
		r.st.Relations = make(map[string]*changeRelations, 2)
	}
	r.st.Relations[key] = rel
	entry := changeCoverage{Check: "impact_of_" + key, Unit: "symbols", State: changeCovered,
		Processed: len(p.impactIDs), Total: changeTotal(len(p.impactIDs))}
	switch {
	case len(rel.Cut) > 0:
		entry.State, entry.WaitingHelps = changePartial, true
		entry.Detail = "stopped at a limit: " + strings.Join(rel.Cut, ", ")
	case rel.Impact != nil && !impactComplete(rel.Impact):
		entry.State, entry.Final = changeUnsure, true
		entry.Detail = "the graph shows calls it could not resolve, so there may be more dependents"
	}
	r.cover(entry)
	return rel, nil
}

func summarizeRelations(rel *changeRelations, p *prediction) *changeImpact {
	out := &changeImpact{Seeds: len(p.impactIDs), Risk: "NONE", Direct: []analysis.ImpactEntry{}, Tests: rel.Tests}
	if rel.Impact != nil {
		out.Affected, out.Inferred = rel.Impact.TotalAffected, rel.Impact.InferredCount
		out.LowerBound, out.Risk = rel.Impact.LowerBound, string(rel.Impact.Risk)
		if direct := rel.Impact.ByDepth[1]; direct != nil {
			out.Direct = direct
		}
	}
	return out
}

// predict remembers the files the plan is expected to touch. Later reports
// compare with this prediction, not with what the graph says by then.
func (r *changeRun) predict(p *prediction) {
	prefix := r.st.Binding.RepoPrefix
	files := make(map[string]bool)
	add := func(path string) {
		files[analysis.RepoRelPath(prefix, path, analysis.GraphKeyedPath)] = true
	}
	if p.impact != nil {
		for _, entries := range p.impact.ByDepth {
			for _, e := range entries {
				if e.RepoPrefix == prefix {
					add(e.FilePath)
				}
			}
		}
	}
	if rel := r.st.Relations[changeOfTargets]; rel != nil {
		for _, target := range rel.Tests.Targets {
			add(target.File)
		}
	}
	for _, proposal := range r.st.Proposals {
		if proposal.Check != nil {
			for _, site := range proposal.Check.Sites {
				add(site.FilePath)
			}
		}
	}
	r.st.Predicted = make([]string, 0, len(files))
	for path := range files {
		r.st.Predicted = append(r.st.Predicted, path)
	}
	sort.Strings(r.st.Predicted)
}

// changedPaths are the paths that changed since the record's baseline.
func (r *changeRun) changedPaths() map[string]bool {
	changed := make(map[string]bool, len(r.files))
	for _, f := range r.files {
		if f.Class != changeClassPreExisting {
			changed[f.Path] = true
		}
	}
	return changed
}

// checkProposals checks each proposal against the callers and, once there is
// something to compare, against the declaration as it is now.
func (r *changeRun) checkProposals(ctx context.Context, settled bool) {
	st := r.st
	if len(st.Proposals) == 0 {
		return
	}
	changed := r.changedPaths()
	signatures := make([]changeSignature, 0, len(st.Proposals))
	verified, waiting := 0, false
	var open []string
	for i := range st.Proposals {
		p := &st.Proposals[i]
		sig, waits, ok := r.checkProposal(ctx, p, settled, changed)
		if sig != nil {
			signatures = append(signatures, *sig)
		}
		if ok {
			verified++
		} else {
			open, waiting = append(open, p.Target.Selector), waiting || waits
		}
	}
	st.Signatures = signatures
	entry := changeCoverage{Check: "proposals", Unit: "proposals", State: changeCovered, Processed: verified, Total: changeTotal(len(st.Proposals))}
	if len(open) > 0 {
		entry.State, entry.Items, entry.Detail = changeUnsure, open, "the listed proposals could not be fully checked"
		entry.Final = !waiting
		if waiting {
			entry.State, entry.WaitingHelps = changePending, true
		}
	}
	r.cover(entry)
}

// checkProposal fills one proposal's check and outcome. ok means that nothing
// about it is left open; waits, that a later call may close what is.
func (r *changeRun) checkProposal(ctx context.Context, p *changeProposal, settled bool, changed map[string]bool) (kept *changeSignature, waits, ok bool) {
	st := r.st
	observed := r.files != nil
	p.Outcome, p.Edited, p.Untouched, p.Unconfirmed = "", false, nil, nil
	if p.Target.ID == "" {
		p.Check = &changeCheck{State: changeUnverified, Sites: []analysis.ContractViolation{}, Detail: p.Target.Problem}
		if observed {
			p.Outcome = changeUnverified
		}
		return nil, false, false
	}
	_, listed := r.tree.Paths[p.Target.File]
	published := !listed || r.versions.current[p.Target.File]
	node := r.reader.GetNode(p.Target.ID)
	if node == nil {
		p.Outcome = "missing"
		if !published {
			p.Outcome = changePending
		}
		return nil, !published, false
	}
	sig := changeSignatureFor(r.reader, node, p.Target.File, p.Signature, r.tree, r.witness.View, st.Signatures, &r.work)
	if published {
		kept = &sig
	}
	edited := sig.Indexed != p.Indexed
	if p.ShapeHash != "" || analysis.HasRustTypeShape(node) {
		current, _ := node.Meta["rust_decl_hash"].(string)
		edited = current != p.ShapeHash
	}
	p.Edited = edited
	if edited {
		// The graph now shows the edited declaration. What the proposal would
		// have broken is only known from before.
		// A partial Rust shape check can still identify broken sites. Keep its
		// evidence after the edit, but never reuse it as a complete check.
		if p.ShapeHash == "" {
			p.Check = st.Checks[p.Target.ID]
		}
		if p.Check == nil {
			p.Check = &changeCheck{State: changeUnverified, Sites: []analysis.ContractViolation{},
				Detail: "the declaration changed before its callers could be checked"}
		}
	} else {
		p.Check = r.s.changeCheckFor(ctx, r.reader, node.ID, p.Signature, sig.Match, r.witness, settled, st.Checks[p.Target.ID], &r.work)
		if p.Check.Complete {
			if st.Checks == nil {
				st.Checks = make(map[string]*changeCheck)
			}
			st.Checks[p.Target.ID] = p.Check
		}
	}
	if !observed {
		return kept, !settled, p.Check.Complete
	}
	switch {
	case !published:
		p.Outcome = changePending
		return kept, true, false
	case !edited && sig.Match != analysis.SignatureSame:
		p.Outcome = "unchanged"
	case sig.Match == analysis.SignatureSame:
		p.Outcome = "matches"
	case sig.Match == analysis.SignatureParameters:
		p.Outcome = "parameters_match"
	case sig.Match == analysis.SignatureDifferent:
		p.Outcome = "differs"
	default:
		p.Outcome = changeUnverified
	}
	if edited {
		for _, site := range p.Check.Sites {
			// The diff says nothing about a site in another repository.
			prefix := st.Binding.RepoPrefix
			elsewhere := prefix != "" && !strings.HasPrefix(site.FilePath, prefix+"/")
			switch {
			case !elsewhere && !changed[analysis.RepoRelPath(prefix, site.FilePath, analysis.GraphKeyedPath)]:
				p.Untouched = append(p.Untouched, site)
			case !settled || !changeSiteFixed(r.reader, node, site):
				p.Unconfirmed = append(p.Unconfirmed, site)
			}
		}
	}
	return kept, !settled && (!edited || len(p.Unconfirmed) > 0),
		p.Check.Complete && p.Outcome != changeUnverified && len(p.Unconfirmed) == 0
}

// evaluate validates diff, the files of which are r.files or, for a planned
// change, those of them that changed since the baseline.
func (r *changeRun) evaluate(ctx context.Context, diff *analysis.DiffResult) (*changeReport, error) {
	report := &changeReport{Files: r.files, Symbols: []changedSymbolRef{}}
	if report.Files == nil {
		report.Files = []changeFile{}
	}
	r.coverDetection()
	if r.reader == nil {
		return report, nil
	}
	if r.st.Mode == changeModePlanned {
		targets, err := r.planned(ctx, report)
		if err != nil {
			return nil, err
		}
		if r.st.Predicted == nil {
			r.predict(targets) // the targets are new, or could not be read before
		}
	}
	joined, unjoined, err := r.s.detectLower(ctx, r.budget, r.reader, r.st.Binding.RepoPrefix, diff)
	if err != nil {
		return nil, err
	}
	entry := changeCoverage{Check: "changed_symbols", Unit: "files", State: changeCovered,
		Processed: len(diff.ChangedFiles) - len(unjoined), Total: changeTotal(len(diff.ChangedFiles))}
	if len(unjoined) > 0 {
		entry.State, entry.WaitingHelps, entry.Items = changePartial, true, unjoined
		entry.Detail = "ran out of time before the listed files"
	}
	r.cover(entry)

	p := diffPrediction(r.st.Binding.RepoPrefix, joined)
	if p.changed != nil {
		report.Symbols = p.changed
	}
	if err := r.oldSide(ctx, report); err != nil {
		return nil, err
	}
	rel, err := r.relations(ctx, changeOfEdits, p, r.settledFor(ctx, p.impactIDs))
	if err != nil {
		return nil, err
	}
	report.Observed = summarizeRelations(rel, p)
	p.nodes = r.s.nodesForIDs(ctx, p.impactIDs)
	r.placeInPlan(report, joined)
	r.judge(ctx, report, p)
	return report, nil
}

// coverDetection reports the paths whose content could not be compared.
func (r *changeRun) coverDetection() {
	entry := changeCoverage{Check: "detection", Unit: "files", State: changeCovered, Total: changeTotal(len(r.files))}
	for _, f := range r.files {
		if r.obs.Paths[f.Path].Gap != "" || f.Class == changeClassUnresolved {
			entry.Items = append(entry.Items, f.Path)
		}
	}
	entry.Processed = len(r.files) - len(entry.Items)
	if len(entry.Items) > 0 {
		entry.State, entry.Detail = changeUnsure, "the listed files could not be compared"
	}
	if r.obs.Truncated {
		entry.State, entry.Total, entry.Detail = changeUnsure, nil, "there are more untracked files than were listed"
	}
	r.cover(entry)
}

// oldSide reports declarations the change removed. Nothing in the graph refers
// to them any more, so who still used them is left to the compiler.
func (r *changeRun) oldSide(ctx context.Context, report *changeReport) error {
	var files []changeFile
	noBase := make(map[string]bool)
	for _, f := range r.files {
		switch f.Class {
		case changeClassPreExisting:
			continue
		case changeClassMixed, changeClassRestored, changeClassRemoved:
			// The version of begin was never committed and is not kept.
			noBase[f.Path] = true
		}
		files = append(files, f)
	}
	old, err := r.s.changeOldDeclarations(ctx, r.budget, r.reader, r.st.Binding, r.obs, files, r.versions.current, noBase)
	if err != nil {
		return err
	}
	report.Removed = old.removed
	entry := changeCoverage{Check: "removed_declarations", Unit: "files", State: changeCovered,
		Processed: old.compared, Total: changeTotal(old.attempted)}
	var details []string
	if len(old.retry) > 0 {
		entry.State, entry.WaitingHelps, entry.Items = changePartial, true, old.retry
		details = append(details, "ran out of time before some of the listed files")
	}
	if len(old.unproven) > 0 {
		entry.State, entry.Items = changeUnsure, append(entry.Items, old.unproven...)
		details = append(details, "the earlier declarations of the listed files are not known")
	}
	if len(old.removed) > 0 {
		entry.State = changeUnsure
		details = append(details, fmt.Sprintf("%d declarations are gone and their users cannot be looked up", len(old.removed)))
	}
	entry.Detail = strings.Join(details, "; ")
	entry.Final = entry.State == changeUnsure && !entry.WaitingHelps
	r.cover(entry)
	return nil
}

// placeInPlan relates the observed edits to the plan.
func (r *changeRun) placeInPlan(report *changeReport, joined *analysis.DiffResult) {
	if r.st.Mode != changeModePlanned || len(r.st.Targets) == 0 {
		return // without a target there is no plan to compare with
	}
	edited := make(map[string]bool, len(joined.ChangedSymbols))
	for _, symbol := range joined.ChangedSymbols {
		edited[symbol.ID] = true
	}
	changed := r.changedPaths()
	planned := make(map[string]bool, len(r.st.Targets))
	for i := range r.st.Targets {
		t := &r.st.Targets[i]
		if t.ID == "" {
			t.Status = changeUnsure
			continue
		}
		planned[t.File] = true
		_, listed := r.tree.Paths[t.File]
		switch {
		case !changed[t.File]:
			t.Status = "untouched"
		case listed && !r.versions.current[t.File]:
			t.Status = changePending
		case r.reader.GetNode(t.ID) == nil:
			t.Status = "missing"
		case edited[t.ID]:
			t.Status = "edited"
		default:
			t.Status = "file_changed"
		}
	}
	for i := range report.Files {
		f := &report.Files[i]
		switch {
		case f.Class == changeClassPreExisting:
		case f.Class == changeClassUnresolved:
			f.Plan = changeUnsure
		case planned[f.Path] || f.PreviousPath != "" && planned[f.PreviousPath]:
			f.Plan = "in_plan"
		case slices.Contains(r.st.Predicted, f.Path):
			f.Plan = "affected"
		default:
			f.Plan = "unexpected"
		}
	}
}

// judge runs the guards and the change contract over the whole set at once.
// These are cheap and depend on configuration, so they are never reused.
func (r *changeRun) judge(ctx context.Context, report *changeReport, p *prediction) {
	violations := r.s.evaluateChange(ctx, p)
	env := r.s.assembleEnvelope(ctx, p, violations)
	report.Verdict, report.Reasons, report.Risk = env.Verdict, env.Reasons, env.Risk
	if env.VerificationCommand != "" {
		report.External = append(report.External, env.VerificationCommand)
	}
	entry := changeCoverage{Check: "rules", Unit: "symbols", State: changeCovered, Processed: len(p.changedIDs), Total: changeTotal(len(p.changedIDs))}
	if ctx.Err() != nil {
		entry.State, entry.WaitingHelps, entry.Processed, entry.Detail = changePartial, true, 0, "ran out of time"
	}
	r.cover(entry)
}

// inputsMoved says whether the working copy still is what was evaluated.
func (r *changeRun) inputsMoved(ctx context.Context) (string, error) {
	budget := newDetectBudget(ctx)
	check := func(was *changeObservation, baseRef string) (string, error) {
		now, _, err := r.s.observeChange(ctx, budget, r.st.Binding, was.Scope, baseRef)
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded) || err != nil && len(budget.budgetHits()) > 0:
			return "there was no time left to confirm that the files did not change", nil
		case err != nil:
			return "", err
		case now.Digest != was.Digest:
			return "the files changed while they were checked", nil
		}
		return "", nil
	}
	if moved, err := check(r.tree, ""); err != nil || moved != "" || r.obs == r.tree {
		return moved, err
	}
	return check(r.obs, r.st.BaseRef)
}

// coverPublication reports edits that were unpublished at any point while the
// relations were read, including ones that started or completed meanwhile.
func (r *changeRun) coverPublication(ctx context.Context) {
	if r.reader == nil {
		return
	}
	if keys := r.treeKeys(); len(keys)+len(r.seeds) > 0 {
		r.label = r.label.merge(r.s.labelRelations(ctx, r.gaps, r.seeds, keys))
	}
	if r.label.state == "" {
		return
	}
	entry := changeCoverage{Check: "publication", Unit: "files", State: changePending, WaitingHelps: true,
		Items: r.label.files, Detail: "edits that can change relations were not published"}
	if r.label.state == "failed" {
		entry.State, entry.WaitingHelps = changeUnsure, false
		entry.Detail = "publishing the listed edits failed; " + mutationFreshnessRecoveryHint()
	}
	r.cover(entry)
}

// conclude decides completeness, closes the record and says what to do next.
func (r *changeRun) conclude(report *changeReport, closing bool) {
	st := r.st
	report.Coverage, report.Work, report.Targets, report.Proposals = r.coverage, r.work, st.Targets, st.Proposals
	if report.Reasons == nil {
		report.Reasons = []changeReason{}
	}
	if report.Verdict == "" {
		report.Verdict = verdictAllow
	}
	warn := func(family, message, symbol string) {
		report.Reasons = append(report.Reasons, changeReason{Family: family, Severity: "warn", Confidence: 1, Message: message, Symbol: symbol})
		report.Verdict = escalate(report.Verdict, verdictWarn)
	}
	for _, p := range st.Proposals {
		if (p.Outcome == "" || p.Outcome == "unchanged") && p.Check != nil && p.Check.State == changeIncompatible {
			warn("proposal", fmt.Sprintf("the proposed signature conflicts with %d call sites or implementors", len(p.Check.Sites)), p.Target.ID)
		}
		if p.Outcome == "differs" || p.Outcome == "missing" {
			warn("proposal", "the declaration is not what was proposed: "+p.Outcome, p.Target.ID)
		}
		if len(p.Untouched) > 0 {
			warn("proposal", fmt.Sprintf("%d call sites or implementors that conflicted with the proposal are in files that have not changed", len(p.Untouched)), p.Target.ID)
		}
		if len(p.Unconfirmed) > 0 {
			warn("proposal", fmt.Sprintf("%d call sites or implementors that conflicted with the proposal are in changed files or another repository, and the graph does not show that they were fixed", len(p.Unconfirmed)), p.Target.ID)
		}
	}
	var open []string
	waiting, final := false, true
	for _, c := range report.Coverage {
		if c.State != changeCovered {
			open = append(open, c.Check)
			waiting, final = waiting || c.WaitingHelps, final && c.Final
		}
	}
	report.Complete = len(open) == 0
	if !report.Complete {
		warn("coverage", "the check is incomplete: "+strings.Join(open, ", "), "")
	}
	report.Closed = closing && final
	switch {
	case slices.Contains(open, "targets"):
		report.NextAction = "refresh with exact symbol ids"
	case !closing && len(st.Targets) == 0 && len(report.Candidates) > 0:
		report.NextAction = "refresh with the ids of the candidates that will change, or edit without a preflight, then finish"
	case !closing && len(st.Targets) == 0:
		report.NextAction = "refresh with a file or symbols to check the plan, or edit without a preflight, then finish"
	case !closing:
		report.NextAction = "edit, then finish"
	case report.Complete:
		report.NextAction = "run the external checks; this record is closed"
	case report.Closed:
		report.NextAction = "check the listed gaps with the compiler and the tests; this record is closed and cannot close them"
	case waiting:
		report.NextAction = "finish again with the same change_id once the pending work is done"
	default:
		report.NextAction = "resolve what the listed checks name, then finish again with the same change_id, or discard the record"
	}
}
