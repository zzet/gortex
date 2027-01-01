package mcp

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/reconcile"
)

// Only read-only relation consumers can discard an answer on late proof loss.
func strictRelationRequest(tool string, freshness requestFreshness) bool {
	if !freshness.requireFresh || !freshness.requireExact || freshness.scope != "" && freshness.scope != "relations" {
		return false
	}
	switch tool {
	case "explain_change_impact", "get_callers", "find_usages", "check_references", "get_call_chain",
		"get_dependencies", "get_dependents", "find_implementations", "walk_graph":
		return true
	}
	return false
}

// strictRelationPublicOpsText is the written form of the
// strictRelationRequest allowlist, for the one piece of prose (the guide)
// that names every supported operation exactly once. Per-operation schemas
// derive their public name from the facade registry instead (see
// strictPublicOperation).
const strictRelationPublicOpsText = "`change.impact`, `relations.callers`, `relations.usages`, `relations.references`, `relations.dependencies`, `relations.dependents`, `relations.implementations`, `trace.call_chain`, `trace.walk`"

// strictPublicOperation resolves a strict-supported legacy tool to its
// public facade name through the facade registry, so guidance and schemas
// never carry a second legacy-to-public map.
func strictPublicOperation(legacy string) (string, bool) {
	if !strictRelationRequest(legacy, requestFreshness{requireFresh: true, requireExact: true}) {
		return "", false
	}
	for _, spec := range facadeOperationSpecs() {
		if spec.Legacy == legacy && !spec.Hidden {
			return spec.Facade + "." + spec.Operation, true
		}
	}
	return "", false
}

// A dedicated read has no checkout route. Its authority is the live corpus,
// including every owner the shared AUTO reader can consult. A named base
// already has a narrowed reader and must prove just that reader, not the CWD.
type dedicatedRelationRead struct {
	watcher  watcherHistory
	owners   []dedicatedRelationOwner
	ids      []string // canonical targets of the normalized leaf, never the outer facade
	files    []string // impact paths, including those without indexed declarations
	guidance bool     // a guarded lookup miss, not a relation answer
}

type dedicatedRelationOwner struct {
	graphview.RepositoryOwner
	index *indexer.Indexer
	root  os.FileInfo
	proof *indexer.RelationRead
}

// Each owner waits on its own watcher stream. Keep the work bounded even
// when a miss needs a full refresh, and join before the request can release
// any of its owner leases or base pins. Slots always follow witness order.
func (read *dedicatedRelationRead) forEachOwner(ctx context.Context, check func(context.Context, int, *dedicatedRelationOwner) error) error {
	if len(read.owners) == 1 {
		return check(ctx, 0, &read.owners[0])
	}
	workCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var workers sync.WaitGroup
	var next atomic.Uint64
	var panicOnce sync.Once
	var panicValue any
	for range min(4, len(read.owners)) {
		workers.Go(func() {
			// The tool panic firewall runs on the request goroutine.
			defer func() {
				if v := recover(); v != nil {
					panicOnce.Do(func() { panicValue = v })
					cancel(nil)
				}
			}()
			for workCtx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= len(read.owners) {
					return
				}
				if err := check(workCtx, i, &read.owners[i]); err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	workers.Wait()
	if panicValue != nil {
		panic(panicValue)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Cause(workCtx)
}

func (s *Server) dedicatedOwnerCurrent(ctx context.Context, owner *dedicatedRelationOwner) bool {
	catalog := s.materializer.Catalog
	checkout, found, err := catalog.GetCheckout(ctx, owner.CheckoutID)
	if err != nil || !found || checkout.State != store_sqlite.CheckoutStateReady || checkout.EffectiveMode != store_sqlite.CheckoutModeDedicated ||
		checkout.Incarnation != owner.Incarnation || !pathkey.EqualPaths(checkout.RootPath, owner.index.RootPath()) || s.verifyCheckoutFolder(checkout) != nil {
		return false
	}
	binding, found, err := catalog.GetDedicatedGraphByOwner(ctx, owner.CheckoutID)
	if err != nil || !found || binding.State != reconcile.GraphStateReady || binding.GraphID != owner.GraphID ||
		binding.FamilyID != checkout.FamilyID || binding.RepoPrefix != owner.RepoPrefix {
		return false
	}
	info, err := indexer.SourceRootFileInfo(checkout.RootPath)
	return err == nil && os.SameFile(info, owner.root)
}

func (s *Server) dedicatedRelationOwners(ctx context.Context, selector graphview.Selector, view *requestView) (*dedicatedRelationRead, error) {
	current := s.currentWatcher()
	watcher, ok := current.(interface {
		TierAuthority(string) bool
		TierPaths() map[string]indexer.MutationTierState
	})
	if !ok || s.multiIndexer == nil || s.materializer == nil || s.materializer.Catalog == nil {
		return nil, nil
	}
	var selected string
	switch selector.Kind {
	case graphview.SelectorAuto:
		if view != nil {
			return nil, nil // never bless a fallback
		}
		cwd := SessionCWDFromContext(ctx)
		if cwd == "" {
			return nil, nil
		}
		checkout, found, err := s.checkoutForRequestPath(ctx, cwd)
		if err != nil {
			return nil, err
		}
		if found {
			if checkout.EffectiveMode != store_sqlite.CheckoutModeDedicated || checkout.State != store_sqlite.CheckoutStateReady {
				return nil, nil
			}
			selected = checkout.CheckoutID
		} else if _, _, contained := s.multiIndexer.ContainedReposScope(cwd); !contained {
			return nil, nil
		}
	case graphview.SelectorBase:
		if baseNarrowedRepoPrefix(view) == "" || !view.rider.Exact {
			return nil, nil
		}
	default:
		return nil, nil
	}
	prefixes := s.canonicalFreshnessPrefixes(withRequestView(ctx, view))
	if len(prefixes) == 0 {
		return nil, nil
	}
	// The serving lease and canonical prefixes are both ordered by prefix.
	// Consume matches once, skipping any admissions outside a narrowed BASE.
	admitted := requestRepositoryScopeFromContext(ctx).Owners()
	if len(admitted) < len(prefixes) {
		return nil, nil
	}
	read := &dedicatedRelationRead{watcher: current, owners: make([]dedicatedRelationOwner, len(prefixes))}
	for i, prefix := range prefixes {
		j := slices.IndexFunc(admitted, func(o graphview.RepositoryOwner) bool { return o.RepoPrefix == prefix })
		idx := s.multiIndexer.GetIndexer(prefix)
		if j < 0 || idx == nil || !watcher.TierAuthority(prefix) {
			return nil, nil
		}
		owner := &read.owners[i]
		owner.RepositoryOwner, owner.index = admitted[j], idx
		admitted = admitted[j+1:]
		if selector.Kind == graphview.SelectorBase && owner.GraphID != selector.GraphID {
			return nil, nil
		}
		info, err := indexer.SourceRootFileInfo(idx.RootPath())
		if err != nil {
			return nil, nil
		}
		owner.root = info
		if !s.dedicatedOwnerCurrent(ctx, owner) {
			return nil, nil
		}
		if owner.CheckoutID == selected {
			selected = ""
		}
	}
	if selected != "" {
		return nil, nil
	}
	return read, nil
}

func (s *Server) settleDedicatedRelations(ctx context.Context, selector graphview.Selector, view *requestView, started, deadline time.Time) (*requestView, error) {
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	read, err := s.dedicatedRelationOwners(waitCtx, selector, view)
	if ctx.Err() != nil {
		return nil, freshnessExactRefusal(freshReasonInterrupted, time.Since(started))
	}
	if waitCtx.Err() != nil {
		return nil, freshnessDeadlineRefusal(deadline, time.Since(started))
	}
	if err != nil {
		return nil, err
	}
	if read == nil {
		return nil, freshnessExactRefusal(freshReasonCommittedBaseAdvance, time.Since(started))
	}
	watcher, _ := read.watcher.(*indexer.MultiWatcher)
	err = read.forEachOwner(waitCtx, func(ctx context.Context, _ int, owner *dedicatedRelationOwner) error {
		proof, err := s.multiIndexer.BeginRelationRead(ctx, owner.index, watcher)
		owner.proof = proof
		return err
	})
	if waitCtx.Err() != nil {
		if ctx.Err() != nil {
			return nil, freshnessExactRefusal(freshReasonInterrupted, time.Since(started))
		}
		return nil, freshnessDeadlineRefusal(deadline, time.Since(started))
	}
	if err != nil {
		return nil, graphview.WrapViewError(graphview.CodeViewBuilding, "dedicated relation refresh failed; no fallback was served", err)
	}
	// The old edges cannot tell us which files add a second-hop caller.
	label := s.awaitScopedFreshness(withRequestView(waitCtx, view), "relations", nil, nil, deadline)
	if ctx.Err() != nil {
		return nil, freshnessExactRefusal(freshReasonInterrupted, time.Since(started))
	}
	if label.state == "failed" {
		return nil, freshnessExactRefusal(freshReasonPublicationFailed, time.Since(started))
	}
	if label.state != "" || !time.Now().Before(deadline) {
		return nil, freshnessDeadlineRefusal(deadline, time.Since(started))
	}
	if view == nil {
		rider := graphview.NewViewRider(selector)
		rider.MarkExact(string(graphview.SelectorBase))
		view = &requestView{kind: requestViewKindBase, rider: rider, declared: baseCorpusCompleteness()}
	}
	view.dedicatedRead = read
	return annotateRequestFreshness(view, &requestFreshnessOutcome{deadline: deadline}, started), nil
}

// Bind the attempt-owned leaf inside the replacement guard, after any facade
// lowering and file expansion. The handler and its freshness decorators must
// read the same identities we proved, including for shorthand selectors.
func (s *Server) bindDedicatedRelations(ctx context.Context, read *dedicatedRelationRead, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if OverlayViewFromContext(ctx) != nil || len(requestProjectionLayers(ctx)) != 0 {
		return mcp.NewToolResultError("capability_unavailable: dedicated relations cannot certify unpublished overlays"), nil
	}
	field := facadeTargetField(req.Params.Name, "symbol")
	args := req.GetArguments()
	var ids []string
	if req.Params.Name == "explain_change_impact" {
		field = "ids"
		ids = splitSymbolIDField(args["ids"])
		if batch := impactFilesFromContext(ctx); batch != nil {
			read.files = batch.paths
		}
	} else {
		var id string
		switch field {
		case "id":
			id = req.GetString("id", "")
		case "symbol_id":
			id = req.GetString("symbol_id", "")
		case "name":
			id = req.GetString("name", "")
		}
		if id != "" {
			ids = []string{id}
		}
	}
	if len(ids) == 0 && len(read.files) == 0 {
		return mcp.NewToolResultError("require_fresh: dedicated relations require an indexed symbol"), nil
	}
	reader := s.readerFor(ctx)
	for i, id := range ids {
		resolved, ambiguous := s.resolveSymbolTarget(ctx, id)
		if len(ambiguous) != 0 {
			read.guidance = true
			// symbolDisambiguationResult reads the facade spec from ctx
			// (attached by the facade call site) and answers publicly.
			return s.symbolDisambiguationResult(ctx, *req, req.Params.Name, id, ambiguous)
		}
		if node := reader.GetNode(resolved); node == nil || !s.nodeInSessionScope(ctx, node) {
			read.guidance = true
			if spec, ok := facadeSpecFromContext(ctx); ok {
				return facadeSymbolNotFoundGuidance(id, spec), nil
			}
			return symbolNotFoundGuidance(id), nil
		}
		ids[i] = resolved
	}
	read.ids = ids
	if field == "ids" {
		args[field] = encodeSymbolIDField(ids)
	} else {
		args[field] = ids[0]
	}
	req.Params.RawArguments = nil
	return nil, nil
}

func (s *Server) validateDedicatedRelations(ctx context.Context, view *requestView, req mcp.CallToolRequest) error {
	read := view.dedicatedRead
	if len(read.ids) == 0 && len(read.files) == 0 && !read.guidance || !view.rider.Exact || read.watcher != s.currentWatcher() {
		return exactnessWithdrawnRefusal(baseChangedFallbackReason)
	}
	witness, _ := ctx.Value(explicitFreshnessPinKey{}).(*explicitFreshnessWitness)
	if witness == nil || len(witness.owners) != len(read.owners) {
		return exactnessWithdrawnRefusal(baseChangedFallbackReason)
	}
	proofCtx, cancel := context.WithDeadline(ctx, view.freshnessOutcome().deadline)
	defer cancel()
	err := read.forEachOwner(proofCtx, func(ctx context.Context, i int, owner *dedicatedRelationOwner) error {
		if owner.index != witness.owners[i] || !s.dedicatedOwnerCurrent(ctx, owner) {
			return exactnessWithdrawnRefusal(baseChangedFallbackReason)
		}
		if err := owner.proof.Validate(ctx, witness.pins[i]); err != nil {
			return graphview.WrapViewError(graphview.CodeViewBuilding, "dedicated sources not current; no fallback was served", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	snapshot, _ := ctx.Value(toolFreshnessSnapshotKey{}).(toolFreshnessSnapshot)
	label := s.freshnessFor(ctx, "relations", nil, nil, snapshot.receipts)
	label = s.explicitFreshness(ctx, req, label, read.ids, read.files)
	if label.state != "fresh" {
		return graphview.NewViewError(graphview.CodeViewBuilding, fmt.Sprintf("require_fresh: relations: %s; no fallback was served", label.state))
	}
	if err := proofCtx.Err(); err != nil {
		return err
	}
	if read.guidance {
		return nil // a coherent miss is still not a fresh relation answer
	}
	outcome := *view.freshnessOutcome()
	outcome.fresh = true
	view.mu.Lock()
	view.freshness = &outcome
	view.mu.Unlock()
	return nil
}
