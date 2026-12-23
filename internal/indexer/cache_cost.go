package indexer

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

var (
	ErrRetainedAncestryCyclic     = errors.New("indexer: retained generation ancestry cycle")
	ErrRetainedAncestryTooDeep    = errors.New("indexer: retained generation ancestry exceeds depth bound")
	ErrRetainedAncestryIncomplete = errors.New("indexer: retained generation ancestry incomplete")
)

// RetainedCostScope bounds the generations charged to one cache. A dedicated
// base or a different owner or graph ends the walk without incurring a charge.
type RetainedCostScope struct {
	OwnerKind string
	GraphID   string // one graph for ref views; empty for the global checkout budget
	MaxDepth  int    // in-scope layers only; nonpositive uses the scope's default
}

func (s RetainedCostScope) includes(row store_sqlite.ViewGeneration) bool {
	if row.GenerationID <= 0 || row.GenerationKind == DedicatedBaseGenerationKind ||
		(s.OwnerKind != "" && row.OwnerKind != s.OwnerKind) || (s.GraphID != "" && row.GraphID != s.GraphID) {
		return false
	}
	return s.OwnerKind != checkoutLayerOwnerKind || row.GenerationKind == CommitLayerGenerationKind || row.GenerationKind == DirtyLayerGenerationKind
}

func (s RetainedCostScope) maxDepth() int {
	if s.MaxDepth > 0 {
		return s.MaxDepth
	}
	if s.OwnerKind == checkoutLayerOwnerKind {
		return maxChainWalkDepth + graphview.MaxGenerationAncestryDepth
	}
	return graphview.MaxGenerationAncestryDepth
}

// RetainedCostSummary counts physical generations once. IndexedBytesEstimate
// is a lower bound, not a complete price, unless Accounting is known.
type RetainedCostSummary struct {
	Generations          int
	KnownGenerations     int
	UnknownGenerations   int
	IndexedBytesEstimate int64
	SourceBytes          int64
	Accounting           store_sqlite.PayloadCostState
}

func addSaturatingInt64(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

func (s *RetainedCostSummary) add(source, indexed int64, known bool) {
	s.Generations++
	s.SourceBytes = addSaturatingInt64(s.SourceBytes, source)
	if known {
		s.KnownGenerations++
		s.IndexedBytesEstimate = addSaturatingInt64(s.IndexedBytesEstimate, indexed)
	} else {
		s.UnknownGenerations++
	}
	switch {
	case s.UnknownGenerations == 0:
		s.Accounting = store_sqlite.PayloadCostKnown
	case s.KnownGenerations == 0:
		s.Accounting = store_sqlite.PayloadCostUnknown
	default:
		s.Accounting = store_sqlite.PayloadCostPartial
	}
}

func summarizeRetainedCosts(ids map[int64]struct{}, costs map[int64]store_sqlite.GenerationPayloadCost) RetainedCostSummary {
	s := RetainedCostSummary{Accounting: store_sqlite.PayloadCostKnown}
	for id := range ids {
		c := costs[id]
		s.add(c.SourceBytes, c.IndexedBytesEstimate, c.Accounting == store_sqlite.PayloadCostKnown)
	}
	return s
}

func retainedCostCatalog(store *store_sqlite.Store, fallback *store_sqlite.Catalog, ctx context.Context) *store_sqlite.Catalog {
	if store == nil {
		return fallback
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return store.WithReadContext(graph.WithBackgroundReadPool(ctx)).Catalog()
}

// The two segments of a checkout chain have independent physical limits.
type ancestryDepthTracker struct{ depth, dirty int }

func (d *ancestryDepthTracker) add(scope RetainedCostScope, kind string) error {
	d.depth++
	if kind == DirtyLayerGenerationKind {
		d.dirty++
	}
	if d.depth > scope.maxDepth() || (scope.OwnerKind == checkoutLayerOwnerKind &&
		(d.dirty > maxChainWalkDepth || d.depth-d.dirty > graphview.MaxGenerationAncestryDepth)) {
		return ErrRetainedAncestryTooDeep
	}
	return nil
}

type generationRowEntry struct {
	row   store_sqlite.ViewGeneration
	found bool
}

// One pass shares point reads, including misses and out-of-scope bases.
type generationRowCache struct {
	cat  *store_sqlite.Catalog
	rows map[int64]generationRowEntry
	// Checkout sweeps already have links and prices for their snapshots.
	layers map[int64]store_sqlite.RetainedLayerShape
}

func newGenerationRowCache(cat *store_sqlite.Catalog) *generationRowCache {
	return &generationRowCache{cat: cat}
}

func (c *generationRowCache) get(ctx context.Context, id int64) (store_sqlite.ViewGeneration, bool, error) {
	if s, ok := c.layers[id]; ok {
		// A dedicated parent is outside every overlay budget and cannot
		// continue a dirty or commit chain. No catalog point read is needed.
		base := s.BaseGenerationID
		if s.BaseGenerationKind == DedicatedBaseGenerationKind {
			base = 0
		}
		return store_sqlite.ViewGeneration{GenerationID: id, OwnerKind: s.OwnerKind, GenerationKind: s.GenerationKind,
			BaseGenerationID: base, CheckoutID: s.CheckoutID, LayerID: s.LayerID}, true, nil
	}
	if e, ok := c.rows[id]; ok {
		return e.row, e.found, nil
	}
	row, found, err := c.cat.GetViewGeneration(ctx, id)
	if err == nil {
		if c.rows == nil {
			c.rows = make(map[int64]generationRowEntry)
		}
		c.rows[id] = generationRowEntry{row, found}
	}
	return row, found, err
}

// An absent row can be a retired layer during eviction, but cannot prove a
// safe projection. A visitor may stop before reading an already routed parent.
func (c *generationRowCache) walk(ctx context.Context, scope RetainedCostScope, root int64, strict bool, visit func(store_sqlite.ViewGeneration) bool) error {
	var depth ancestryDepthTracker
	seen := make(map[int64]bool)
	for id := root; id != 0; {
		if seen[id] {
			return ErrRetainedAncestryCyclic
		}
		row, found, err := c.get(ctx, id)
		if err != nil {
			return err
		}
		if !found && strict {
			return ErrRetainedAncestryIncomplete
		}
		if !found || !scope.includes(row) {
			break
		}
		if err := depth.add(scope, row.GenerationKind); err != nil {
			return err
		}
		seen[id] = true
		if !visit(row) {
			break
		}
		id = row.BaseGenerationID
	}
	return nil
}

// RetainedCostProjectionRequest compares pinning new roots and releasing
// current roots independently. Set HasSurvivingRoots even for a final release.
type RetainedCostProjectionRequest struct {
	Scope             RetainedCostScope
	CurrentRoots      []int64
	PinRoots          []int64
	HasSurvivingRoots bool
	SurvivingRoots    []int64
}

// RetainedCostProjection describes membership changes, not reclaimable disk
// space. Released excludes every ancestor still held by a surviving consumer.
type RetainedCostProjection struct {
	Current, Projected, Marginal, Released RetainedCostSummary
	NewlyPinnedIDs, ReleasedIDs            []int64 // ascending physical IDs
}

// FitsProjectedBudget never authorizes reuse on incomplete accounting.
func (p RetainedCostProjection) FitsProjectedBudget(maxBytes int64) bool {
	return p.Projected.Accounting == store_sqlite.PayloadCostKnown && (maxBytes <= 0 || p.Projected.IndexedBytesEstimate <= maxBytes)
}

// ProjectRetainedCost prices the union of current and proposed ancestry once.
// A missing generation, cycle or oversized chain invalidates the projection.
func ProjectRetainedCost(ctx context.Context, cat *store_sqlite.Catalog, req RetainedCostProjectionRequest) (RetainedCostProjection, error) {
	var p RetainedCostProjection
	if cat == nil {
		return p, errNoCatalog
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cache := newGenerationRowCache(cat)
	walk := func(roots []int64, visit func(int64)) error {
		for _, root := range roots {
			if root <= 0 {
				return store_sqlite.ErrCatalogInvalidValue
			}
			if err := cache.walk(ctx, req.Scope, root, true, func(row store_sqlite.ViewGeneration) bool {
				visit(row.GenerationID)
				return true
			}); err != nil {
				return err
			}
		}
		return nil
	}
	current := make(map[int64]struct{}, len(req.CurrentRoots))
	if err := walk(req.CurrentRoots, func(id int64) { current[id] = struct{}{} }); err != nil {
		return p, err
	}
	marginal := make(map[int64]struct{}, len(req.PinRoots))
	if err := walk(req.PinRoots, func(id int64) {
		if _, held := current[id]; !held {
			marginal[id] = struct{}{}
		}
	}); err != nil {
		return p, err
	}
	var released map[int64]struct{}
	if req.HasSurvivingRoots {
		released = maps.Clone(current)
		if err := walk(req.SurvivingRoots, func(id int64) { delete(released, id) }); err != nil {
			return p, err
		}
	}
	var costs map[int64]store_sqlite.GenerationPayloadCost
	if len(current)+len(marginal) > 0 {
		ids := make([]int64, 0, len(current)+len(marginal))
		ids = slices.AppendSeq(ids, maps.Keys(current))
		batch, err := cat.GenerationPayloadCosts(ctx, slices.AppendSeq(ids, maps.Keys(marginal)))
		if err != nil {
			return p, err
		}
		if batch.Missing > 0 {
			return p, ErrRetainedAncestryIncomplete
		}
		costs = batch.Costs
	}
	p.Current = summarizeRetainedCosts(current, costs)
	p.Marginal = summarizeRetainedCosts(marginal, costs)
	p.Released = summarizeRetainedCosts(released, costs)
	p.Projected = p.Current
	if len(marginal) > 0 {
		maps.Copy(current, marginal)
		p.Projected = summarizeRetainedCosts(current, costs)
	}
	p.NewlyPinnedIDs = slices.Sorted(maps.Keys(marginal))
	p.ReleasedIDs = slices.Sorted(maps.Keys(released))
	return p, nil
}
