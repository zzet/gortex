package graph

import (
	"context"
	"fmt"
	"reflect"
)

// ContractRepoProjectionReader reads an exact namespace, including the empty
// standalone namespace. The result includes checked same-ID ownership evidence.
// Callers must validate their selected-view witness before accepting the result.
type ContractRepoProjectionReader interface {
	LoadContractRepoProjectionContext(context.Context, string) (ContractFileProjection, error)
}

// OverlayLayerContractRepoProjectionReader reads physical repo owner/scalar seeds.
// It does not certify composed selected-view liveness on its own.
type OverlayLayerContractRepoProjectionReader interface {
	LayerContractRepoProjectionContext(context.Context, string) (ContractFileProjection, error)
}

// OverlayLayerContractRepoOwnerProjectionReader may read scalar completion
// identities without opaque metadata. The source must be the exact nonnil pointer receiver: a wrapper that
// promotes these methods must still run its own checked full projection.
type OverlayLayerContractRepoOwnerProjectionReader interface {
	ContractRepoOwnerProjectionSource() any
	LayerContractRepoOwnerProjectionContext(context.Context, string) (ContractFileProjection, error)
}

func contractRepoOwnerLayer(ctx context.Context, layer any, repo string) (ContractFileProjection, error) {
	if owner, ok := layer.(OverlayLayerContractRepoOwnerProjectionReader); ok {
		source := reflect.ValueOf(owner.ContractRepoOwnerProjectionSource())
		if source.IsValid() && source.Kind() == reflect.Pointer && !source.IsNil() && source.Interface() == layer {
			return owner.LayerContractRepoOwnerProjectionContext(ctx, repo)
		}
	}
	checked, ok := layer.(OverlayLayerContractRepoProjectionReader)
	if !ok {
		return ContractFileProjection{}, ErrContractProjectionUnsupported
	}
	p, err := checked.LayerContractRepoProjectionContext(ctx, repo)
	return p, err
}

func rawContractRepoOwnerProjection(ctx context.Context, r Reader, repo string) (ContractFileProjection, error) {
	switch v := r.(type) {
	case *OverlaidView:
		return v.contractRepoProjectionMode(ctx, repo, true)
	case *DeltaWriter:
		return v.view.contractRepoProjectionMode(ctx, repo, true)
	}
	if _, checked := r.(OverlayLayerContractRepoProjectionReader); checked {
		return contractRepoOwnerLayer(ctx, r, repo)
	}
	// Preserve existing checked-wrapper/unwrapper behavior; do not discover an
	// accelerator through a wrapper whose own authority is unknown.
	p, err := rawContractRepoProjection(ctx, r, repo)
	return p, err
}

func (v *OverlaidView) contractRepoProjection(ctx context.Context, repo string) (ContractFileProjection, error) {
	return v.contractRepoProjectionMode(ctx, repo, false)
}

func (v *OverlaidView) contractRepoProjectionMode(ctx context.Context, repo string, ownersOnly bool) (ContractFileProjection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ContractFileProjection{}, err
	}
	var base, own ContractFileProjection
	var err error
	if v.base != nil {
		if ownersOnly {
			base, err = rawContractRepoOwnerProjection(ctx, v.base, repo)
		} else {
			base, err = rawContractRepoProjection(ctx, v.base, repo)
		}
		if err != nil {
			return ContractFileProjection{}, err
		}
	}
	if v.layer != nil {
		reader, ok := v.layer.(OverlayLayerContractRepoProjectionReader)
		if !ok {
			return ContractFileProjection{}, ErrContractProjectionUnsupported
		}
		if ownersOnly {
			own, err = contractRepoOwnerLayer(ctx, v.layer, repo)
		} else {
			own, err = reader.LayerContractRepoProjectionContext(ctx, repo)
		}
		if err != nil {
			return ContractFileProjection{}, err
		}
	}
	// Ownership probes use mask/identity claims; endpoint presence must come
	// from checked layer rows, never its errorless NodeByID reader.
	checked := own.SourceNodes
	var endpointIDs []string
	for _, rows := range [][]RepoEdgeRow{base.OwnerRows, base.OffFileOwnerRows, base.OutgoingOwnerRows} {
		for _, row := range rows {
			if row.Edge == nil {
				return ContractFileProjection{}, fmt.Errorf("%w: an ownership row of repository %q has no edge", ErrContractProjectionIncomplete, repo)
			}
			for _, id := range []string{row.Edge.From, row.Edge.To} {
				if v.overlayOwnsIdentity(id) {
					endpointIDs = append(endpointIDs, id)
				}
			}
		}
	}
	if len(endpointIDs) > 0 {
		reader, ok := v.layer.(OverlayLayerContractProjectionReader)
		if !ok {
			return ContractFileProjection{}, ErrContractProjectionUnsupported
		}
		evidence, e := reader.LayerContractIDProjectionContext(ctx, endpointIDs)
		if e != nil {
			return ContractFileProjection{}, e
		}
		checked = evidence.SourceNodes
	}
	edgeVisible := func(e *Edge) bool {
		if e == nil || v.overlayOwnsBaseEdge(e.From, e.FilePath) || v.overlayClaimsBaseEdge(e) {
			return false
		}
		for _, id := range []string{e.From, e.To} {
			if v.overlayOwnsIdentity(id) && checked[id] == nil {
				return false
			}
		}
		return true
	}
	base = FilterContractFileProjection(base, v.baseNodeVisible, edgeVisible)
	out := mergeContractProjection(base, own)
	if !contractProjectionWithinLimit(out) {
		return ContractFileProjection{}, ErrContractProjectionLimit
	}
	if err := ctx.Err(); err != nil {
		return ContractFileProjection{}, err
	}
	return out, nil
}

func rawContractRepoProjection(ctx context.Context, r Reader, repo string) (ContractFileProjection, error) {
	switch v := r.(type) {
	case *OverlaidView:
		return v.contractRepoProjection(ctx, repo)
	case *DeltaWriter:
		return v.view.contractRepoProjection(ctx, repo)
	}
	// Checked capability comes before unwrapping: a selected materialized layer
	// may own mask/revision validation that its physical backing reader lacks.
	if reader, ok := r.(OverlayLayerContractRepoProjectionReader); ok {
		return reader.LayerContractRepoProjectionContext(ctx, repo)
	}
	if wrapper, ok := r.(Unwrapper); ok {
		if next := wrapper.Unwrap(); next != nil {
			return rawContractRepoProjection(ctx, next, repo)
		}
	}
	return ContractFileProjection{}, ErrContractProjectionUnsupported
}

// CompleteContractRepoProjection uses indexed repo seeds, then completes only
// their canonical groups; it never enumerates other repositories' node sets.
func CompleteContractRepoProjection(ctx context.Context, r Reader, repo string) (ContractFileProjection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ContractFileProjection{}, err
	}
	local, err := rawContractRepoProjection(ctx, r, repo)
	if err != nil {
		return ContractFileProjection{}, err
	}
	groups, err := CompleteContractIDProjection(ctx, r, contractProjectionIDs(local))
	if err != nil {
		return ContractFileProjection{}, err
	}
	local.OwnerRows, local.Targets, local.SourceNodes = groups.OwnerRows, groups.Targets, groups.SourceNodes
	if !contractProjectionWithinLimit(local) {
		return ContractFileProjection{}, ErrContractProjectionLimit
	}
	if err := ctx.Err(); err != nil {
		return ContractFileProjection{}, err
	}
	return local, nil
}
func (v *OverlaidView) LoadContractRepoProjectionContext(ctx context.Context, repo string) (ContractFileProjection, error) {
	return CompleteContractRepoProjection(ctx, v, repo)
}
func (dw *DeltaWriter) LoadContractRepoProjectionContext(ctx context.Context, repo string) (ContractFileProjection, error) {
	return dw.view.LoadContractRepoProjectionContext(ctx, repo)
}
func (l *deltaLayer) LayerContractRepoProjectionContext(ctx context.Context, repo string) (ContractFileProjection, error) {
	return l.work.LayerContractRepoProjectionContext(ctx, repo)
}

// CompleteContractDISeedProjection keeps the existing selected ownership/mask
// and same-ID completion rules, avoiding initial scalar metadata hydration.
// Unknown checked layers retain their full projection, scalar completion keys,
// and all of its errors: their scalar keys may reveal otherwise unseen owners.
func CompleteContractDISeedProjection(ctx context.Context, r Reader, repo string) (ContractFileProjection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ContractFileProjection{}, err
	}
	local, err := rawContractRepoOwnerProjection(ctx, r, repo)
	if err != nil {
		return ContractFileProjection{}, err
	}
	for _, row := range local.OwnerRows {
		if row.Edge == nil {
			return ContractFileProjection{}, fmt.Errorf("%w: an ownership row of repository %q has no edge", ErrContractProjectionIncomplete, repo)
		}
	}
	// Keep the original canonical key set, including cross-kind owner targets.
	// A route-owned ID may also carry DI rows from another selected owner.
	groups, err := CompleteContractIDProjection(ctx, r, contractProjectionIDs(local))
	if err != nil {
		return ContractFileProjection{}, err
	}
	if !contractProjectionWithinLimit(groups) {
		return ContractFileProjection{}, ErrContractProjectionLimit
	}
	if err := ctx.Err(); err != nil {
		return ContractFileProjection{}, err
	}
	return groups, nil
}
