package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// Evidence behind a change report, and the rule for using it twice. A result
// is reused only when its witness proves that nothing it was computed from
// could have changed; an unknown input never matches, not even itself.

// States of a coverage entry. Only changeCovered counts towards a complete
// report.
const (
	changeCovered = "complete"
	changePending = "pending"    // the graph has not published an edit yet
	changePartial = "partial"    // the check stopped at a limit
	changeUnsure  = "unresolved" // the evidence does not exist here
)

// changeCoverage says how much of its input one check saw.
type changeCoverage struct {
	Check        string `json:"check"`
	Unit         string `json:"unit"`
	Processed    int    `json:"processed"`
	Total        *int   `json:"total,omitempty"` // absent when unknown
	State        string `json:"state"`
	WaitingHelps bool   `json:"waiting_helps,omitempty"`
	// Final marks a gap that nothing done with this record can close.
	Final  bool     `json:"final,omitempty"`
	Detail string   `json:"detail,omitempty"`
	Items  []string `json:"items,omitempty"`
}

// changeWork counts what one call computed and what it took from the record.
type changeWork struct {
	Walks            int `json:"walks"`
	WalksReused      int `json:"walks_reused"`
	Verified         int `json:"proposals_verified"`
	VerifiedReused   int `json:"proposals_reused"`
	Signatures       int `json:"signatures_compared"`
	SignaturesReused int `json:"signatures_reused"`
}

// changeWitness identifies what callers, implementors, impact and tests were
// read from. The graph revision covers the whole store, because a caller that
// did not exist before can appear in any file; the tree covers edits the graph
// has not read.
type changeWitness struct {
	View     string `json:"view,omitempty"`
	Revision uint64 `json:"revision"`
	Tree     string `json:"tree"`
	Known    bool   `json:"known"`
}

func (w changeWitness) proves(earlier changeWitness) bool {
	return w.Known && w == earlier
}

func (s *Server) newChangeWitness(ctx context.Context, reader graph.Reader, b changeBinding, tree *changeObservation) changeWitness {
	view := sha256.Sum256([]byte(strings.Join([]string{requestOverlayViewCacheKey(ctx), b.CheckoutID, b.Incarnation, s.changeScope(ctx)}, "\x00")))
	w := changeWitness{View: hex.EncodeToString(view[:]), Tree: tree.Digest}
	if reader != nil && tree.proven() {
		w.Revision, w.Known = readerSearchMutationRevision(reader)
	}
	return w
}

// changeScope names what the session may read. Evidence gathered under one
// scope is not reused under another.
func (s *Server) changeScope(ctx context.Context) string {
	workspace, project, bound := s.sessionScope(ctx)
	if !bound {
		return ""
	}
	repos := slices.Sorted(maps.Keys(s.sessionRepoCeiling(ctx)))
	return strings.Join(append([]string{workspace, project}, repos...), "\x00")
}

// changeRelations is the callers, impact and test reach of one set of seeds.
type changeRelations struct {
	Seeds    string                 `json:"seeds"`
	Witness  changeWitness          `json:"witness"`
	Complete bool                   `json:"complete"`
	Impact   *analysis.ImpactResult `json:"impact,omitempty"`
	Tests    changeTests            `json:"tests"`
	Cut      []string               `json:"cut,omitempty"` // phases that ran out of time
}

// changeTests is what the graph recommends to run. Nothing here was executed.
type changeTests struct {
	Targets          []testTarget            `json:"targets"`
	Commands         []string                `json:"commands,omitempty"`
	Uncovered        []string                `json:"uncovered,omitempty"`
	Candidates       []inferredTestCandidate `json:"inferred_candidates,omitempty"`
	InferredCommands []string                `json:"inferred_commands,omitempty"`
}

const (
	changeTestDepth   = 3 // caller hops, the default of change.tests
	changeTestCap     = 10 * time.Second
	changeTestShare   = 0.5
	changeOldSideCap  = 10 * time.Second
	changeOldSidePart = 0.4
)

func changeSeeds(ids []string) string {
	sorted := slices.Sorted(slices.Values(ids))
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\x00")))
	return hex.EncodeToString(sum[:])
}

// changeRelationsFor returns the relations of p's seeds, from prior when the
// witness proves it still holds. It fills p.impact for the contract verdict.
// settled says that no edit is waiting for publication; a result read while
// one was is never marked complete, so it is never reused.
func (s *Server) changeRelationsFor(ctx context.Context, budget *detectBudget, p *prediction, witness changeWitness, settled bool, prior *changeRelations, work *changeWork) (*changeRelations, error) {
	seeds := changeSeeds(p.impactIDs)
	if prior != nil && prior.Complete && prior.Seeds == seeds && settled && witness.proves(prior.Witness) {
		work.WalksReused++
		p.impact = prior.Impact
		return prior, nil
	}
	rel := &changeRelations{Seeds: seeds, Witness: witness, Tests: changeTests{Targets: []testTarget{}}}
	if len(p.impactIDs) == 0 {
		rel.Complete = settled
		return rel, nil
	}
	work.Walks++
	walkCtx, waits := withImpactCoordinationWaits(ctx)
	impact, enrichment, err := s.analyzeDiffImpactBudget(walkCtx, budget, p)
	if err != nil {
		return nil, err
	}
	if waits.cutShort() || impact.Truncated {
		rel.Cut = append(rel.Cut, "impact")
	}
	if enrichment.cut {
		rel.Cut = append(rel.Cut, "memberships")
	}
	testCtx, cancel := budget.phaseContext(ctx, changeTestCap, changeTestShare)
	tests := s.testTargetsFor(testCtx, p.impactIDs, changeTestDepth)
	if testCtx.Err() != nil {
		rel.Cut = append(rel.Cut, "tests")
	}
	cancel()
	if callerCancelled(ctx) {
		return nil, ctx.Err()
	}
	rel.Impact, p.impact = impact, impact
	if tests.targets != nil {
		rel.Tests.Targets = tests.targets
	}
	rel.Tests.Commands, rel.Tests.Uncovered = tests.runCommands, tests.uncovered
	rel.Tests.Candidates, rel.Tests.InferredCommands = tests.candidates, tests.inferredCommands
	rel.Complete = settled && len(rel.Cut) == 0
	return rel, nil
}

// changeSignature compares a declaration with a proposal in the scope of
// its declaring file, including that file's imports.
type changeSignature struct {
	ID       string                  `json:"id"`
	View     string                  `json:"view"`
	Content  string                  `json:"content"` // the declaring file's version
	Indexed  string                  `json:"indexed"`
	Proposed string                  `json:"proposed"`
	Match    analysis.SignatureMatch `json:"match"`
}

// changeSignatureFor compares node with proposed, or reuses the comparison
// made for the same declaration, file version and proposal.
func changeSignatureFor(reader graph.Reader, node *graph.Node, path, proposed string, tree *changeObservation, view string, prior []changeSignature, work *changeWork) changeSignature {
	indexed, _ := node.Meta["signature"].(string)
	sig := changeSignature{ID: node.ID, View: view, Content: "head:" + tree.Head, Indexed: indexed, Proposed: proposed}
	if p, dirty := tree.Paths[path]; dirty {
		sig.Content = p.Content
	}
	for _, old := range prior {
		sig.Match = old.Match
		if sig.Content != "" && sig == old {
			work.SignaturesReused++
			return sig
		}
	}
	work.Signatures++
	sig.Match = analysis.CompareSignature(reader, node, proposed)
	return sig
}

// changeCheck is a proposal checked against the declaration's callers and
// implementors before it is applied.
type changeCheck struct {
	State        string                       `json:"state"` // compatible | incompatible | unable_to_verify
	Sites        []analysis.ContractViolation `json:"sites"`
	Callers      int                          `json:"checked_callers"`
	Implementors int                          `json:"checked_implementors"`
	Detail       string                       `json:"detail,omitempty"`
	Complete     bool                         `json:"complete"`
	Witness      changeWitness                `json:"witness"`
}

const (
	changeCompatible   = "compatible"
	changeIncompatible = "incompatible"
	changeUnverified   = "unable_to_verify"
)

// changeCheckFor checks one proposal, or reuses prior under the same rule as
// relations: no callers is an answer only while none can have appeared.
func (s *Server) changeCheckFor(ctx context.Context, reader graph.Reader, id, proposed string, match analysis.SignatureMatch, witness changeWitness, settled bool, prior *changeCheck, work *changeWork) *changeCheck {
	if prior != nil && prior.Complete && settled && witness.proves(prior.Witness) {
		work.VerifiedReused++
		return prior
	}
	node := reader.GetNode(id)
	shape := analysis.HasRustTypeShape(node)
	if node != nil && !shape && !analysis.HasCallSignature(node) {
		return &changeCheck{State: changeUnverified, Sites: []analysis.ContractViolation{}, Witness: witness,
			Detail: analysis.UnsupportedSignature(node)}
	}
	// Data types have no call signature. Their evidence is the declaration
	// and its members, not the result of the parameter comparison.
	if !shape && match == analysis.SignatureUnknown {
		return &changeCheck{State: changeUnverified, Sites: []analysis.ContractViolation{}, Witness: witness,
			Detail: "the indexed or the proposed signature is missing or cannot be read"}
	}
	work.Verified++
	result := analysis.VerifyChanges(reader, s.engineFor(ctx), []analysis.SignatureChange{{SymbolID: id, NewSignature: proposed}})
	check := &changeCheck{Sites: result.Violations, Callers: result.CheckedCallers, Implementors: result.CheckedImpls, Witness: witness}
	if check.Sites == nil {
		check.Sites = []analysis.ContractViolation{}
	}
	capped := result.CheckedCallers >= analysis.MaxVerifiedCallers-1
	check.Complete = settled && !capped && !result.CallersLowerBound && ctx.Err() == nil && len(result.Errors) == 0
	switch {
	case len(result.Violations) > 0:
		// A known conflict stands whatever else could not be read.
		check.State = changeIncompatible
		if shape {
			check.Detail = strings.Join(result.Errors, "; ")
		}
	case len(result.Errors) > 0:
		check.State, check.Detail = changeUnverified, strings.Join(result.Errors, "; ")
	case capped:
		check.State, check.Detail = changeUnverified, "the declaration has more callers than one check reads"
	case !check.Complete:
		check.State, check.Detail = changeUnverified, "edits that could add callers are not published yet"
	case result.CheckedCallers > 0 && match == analysis.SignatureParameters:
		check.State, check.Detail = changeUnverified, "only parameters are compared, and the text differs elsewhere"
	default:
		check.State = changeCompatible
	}
	return check
}

// changeSiteFixed reports whether the graph shows that a conflict predicted for
// an earlier version of declaration is gone. A call that is still there is not
// fixed: the graph does not say which arguments it passes.
func changeSiteFixed(reader graph.Reader, declaration *graph.Node, site analysis.ContractViolation) bool {
	if analysis.HasRustTypeShape(declaration) {
		// Losing an edge to a removed variant doesn't prove that its uses
		// were fixed. Keep these sites unconfirmed until checked by Rust.
		return false
	}
	if site.Kind == "receiver_change" {
		return false // the graph does not know which receivers are addressable
	}
	if node := reader.GetNode(site.SymbolID); node != nil {
		return changeSiteNodeFixed(reader, declaration, node, site.Kind)
	}
	// The site may only have moved to another file.
	_, name, _ := strings.Cut(site.SymbolID, "::")
	name = changeIDLine.ReplaceAllString(name, "")
	for _, node := range reader.FindNodesByName(site.Name) {
		if changeDeclarationOf(node).name == name && !changeSiteNodeFixed(reader, declaration, node, site.Kind) {
			return false
		}
	}
	return true
}

func changeSiteNodeFixed(reader graph.Reader, declaration, node *graph.Node, kind string) bool {
	if kind == "interface_violation" {
		return analysis.SameParameters(reader, node, declaration)
	}
	for _, e := range reader.GetOutEdges(node.ID) {
		if e.To == declaration.ID {
			return false
		}
		// A resolver may unlink a call whose arguments no longer fit.
		if name := graph.UnresolvedName(e.To); name[strings.LastIndexAny(name, ":.")+1:] == declaration.Name {
			return false
		}
	}
	return true
}

// changeOldSide is what a diff removed that the current graph no longer shows.
type changeOldSide struct {
	removed   []changedSymbolRef
	unproven  []string // files whose earlier declarations cannot be listed
	retry     []string // files the time ran out for
	compared  int
	attempted int
}

// changeDeclaration identifies a declaration within its file, across versions
// and renames of that file.
type changeDeclaration struct {
	kind graph.NodeKind
	name string // qualified by its owner, as in the id
}

// changeIDLine is the position extractors append to an id that is taken.
var changeIDLine = regexp.MustCompile(`(_L\d+(C\d+)?|@\d+)$`)

func changeDeclarationOf(n *graph.Node) changeDeclaration {
	name, ok := strings.CutPrefix(n.ID, n.FilePath+"::")
	if !ok {
		if _, name, ok = strings.Cut(n.ID, "::"); !ok {
			name = n.Name
		}
	}
	return changeDeclaration{n.Kind, changeIDLine.ReplaceAllString(name, "")}
}

// changeOldDeclarations lists the declarations each changed file had in the
// compared version and has no more. The detection it complements reads the
// current graph, where a deleted function leaves no trace once the deletion is
// published. Files whose graph version is not the selected one are left out:
// their gap is already reported. noBase names files that have to be compared
// with a version nobody kept.
func (s *Server) changeOldDeclarations(ctx context.Context, budget *detectBudget, reader graph.Reader, b changeBinding, obs *changeObservation, files []changeFile, current map[string]bool, noBase map[string]bool) (changeOldSide, error) {
	var out changeOldSide
	ctx, cancel := budget.phaseContext(ctx, changeOldSideCap, changeOldSidePart)
	defer cancel()
	movedTo := make(map[string]string)
	for _, f := range files {
		if f.PreviousPath != "" {
			movedTo[f.PreviousPath] = f.Path
		}
	}
	type oldFile struct{ path, now string }
	var old []oldFile
	var oids []string
	for _, f := range files {
		p := obs.Paths[f.Path]
		if noBase[f.Path] {
			if isCodeExt(f.Path) {
				out.attempted++
				out.unproven = append(out.unproven, f.Path)
			}
			continue
		}
		now := f.Path
		if to := movedTo[f.Path]; to != "" {
			now = to
		}
		if p.Base == "" || !isCodeExt(f.Path) || !current[f.Path] || !current[now] {
			continue
		}
		out.attempted++
		old, oids = append(old, oldFile{f.Path, now}), append(oids, p.Base)
	}
	done := 0
	err := analysis.ReadGitBlobs(ctx, b.Root, oids, changeMaxFileBytes, func(i int, content []byte) {
		done = i + 1
		f := old[i]
		owner, _, rel, graphPath := s.fileMetaTarget(ctx, analysis.GraphKey(b.RepoPrefix, f.path, analysis.RepoRelativePath))
		if content == nil || owner == nil || !owner.CanProjectPath(rel) {
			out.unproven = append(out.unproven, f.path)
			return
		}
		before, err := owner.ProjectSource(ctx, filepath.Join(owner.RootPath(), filepath.FromSlash(rel)), content)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, indexer.ErrProjectionDeadline) || errors.Is(err, indexer.ErrProjectionNoSlot) {
				out.retry = append(out.retry, f.path)
			} else {
				out.unproven = append(out.unproven, f.path)
			}
			return
		}
		out.compared++
		have := make(map[changeDeclaration]int)
		for _, n := range reader.GetFileNodes(analysis.GraphKey(b.RepoPrefix, f.now, analysis.RepoRelativePath)) {
			if n != nil {
				have[changeDeclarationOf(n)]++
			}
		}
		seen := make(map[string]bool)
		for _, n := range before.Nodes {
			if n == nil || n.Kind == graph.KindFile || !exploreLocalizableKind(n.Kind) || seen[n.ID] {
				continue
			}
			seen[n.ID] = true
			key := changeDeclarationOf(n)
			if have[key]--; have[key] < 0 {
				out.removed = append(out.removed, changedSymbolRef{ID: n.ID, Name: n.Name, Kind: string(n.Kind), File: graphPath})
			}
		}
	})
	if err != nil {
		if ctx.Err() == nil {
			return out, err
		}
		for _, f := range old[done:] {
			out.retry = append(out.retry, f.path)
		}
	}
	sort.Slice(out.removed, func(i, j int) bool { return out.removed[i].ID < out.removed[j].ID })
	return out, nil
}
