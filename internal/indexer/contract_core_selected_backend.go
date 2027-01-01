package indexer

import (
	"context"
	"fmt"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// This is the actual selected predecessor descriptor used by core builders.
// It never substitutes an actor's latest head or folds mutable0 into the
// cumulative positive identity.
func newSelectedContractCoreStorageBackend(ctx context.Context, target *store_sqlite.Store, base graph.Reader, repo, checkout string) (*contractCoreStorageBackend, error) {
	return selectedContractCoreStorageBackend(ctx, target, base, repo, checkout, false)
}

func selectedContractCoreStorageBackend(ctx context.Context, target *store_sqlite.Store, base graph.Reader, repo, checkout string, fullRoot bool) (*contractCoreStorageBackend, error) {
	if target == nil || target.ViewGeneration() <= 0 {
		return nil, fmt.Errorf("contract core: positive target required")
	}
	var resumed *graph.ContractInputState
	if fullRoot {
		row, found, err := target.Catalog().GetViewGeneration(ctx, target.ViewGeneration())
		if err != nil {
			return nil, err
		}
		if base != nil || !found || row.State != store_sqlite.ViewGenerationBuilding ||
			row.OwnerKind != "dedicated_graph" || row.GenerationKind != "dedicated" ||
			row.CheckoutID != checkout || row.BaseGenerationID != 0 || row.LayerID != "" || row.LowerViewFingerprint != "" {
			return nil, store_sqlite.ErrCatalogStaleGuard
		}
		// Only this owned physical root can contain an interrupted census. Do
		// not substitute a selected ancestor or another actor's latest header.
		state, found, err := target.ContractInputStateContext(ctx, repo, checkout)
		if err != nil {
			return nil, err
		}
		if found {
			if !state.Accepted || state.InputVersion != contractCoreInputVersion {
				return nil, store_sqlite.ErrCatalogStaleGuard
			}
			resumed = &state
		}
	}
	var sources []graphview.GenerationSource
	switch selected := base.(type) {
	case commitLayerBase:
		if selected.cloneCorpusBase != nil {
			sources = append(sources, graphview.GenerationSource{Handle: selected.cloneCorpusBase})
		}
		sources = append(sources, selected.cloneSources...)
		if len(sources) == 0 && selected.corpus != nil {
			sources = append(sources, graphview.GenerationSource{Handle: selected.corpus, Generation: selected.corpus.ViewGeneration()})
		}
	case *store_sqlite.Store:
		sources = append(sources, graphview.GenerationSource{Handle: selected, Generation: selected.ViewGeneration()})
	case nil:
		// A full cold root has no predecessor. All accepted sources are parsed by
		// that root and contract work remains pending, never a certified empty tier.
	default:
		return nil, fmt.Errorf("contract core: selected physical ancestry unavailable")
	}
	actors := make(map[int64]string)
	// Carry the topmost selected input, but guard the nearest input for the
	// target checkout. They can differ when a dedicated delta covers a copied root.
	var cumulative, checkoutInput *graph.ContractInputState
	var checkoutGeneration int64
	for _, source := range sources {
		if source.Handle == nil {
			return nil, graph.ErrContractInputVector
		}
		generation := source.Handle.ViewGeneration()
		if generation == 0 {
			actors[0] = ""
			continue
		}
		states, e := source.Handle.ContractInputStatesForRepoContext(ctx, repo)
		if e != nil {
			return nil, e
		}
		if len(states) > 1 {
			return nil, graph.ErrContractInputVector
		}
		if len(states) == 1 {
			cumulative = &states[0]
			actors[generation] = cumulative.CheckoutID
			if cumulative.CheckoutID == checkout {
				checkoutInput, checkoutGeneration = cumulative, generation
			}
		} else {
			actors[generation] = source.CheckoutID
		}
	}
	if cumulative == nil {
		cumulative = &graph.ContractInputState{RepoPrefix: repo, CheckoutID: checkout, InputVersion: contractCoreInputVersion,
			InputFingerprint: contractInputHash([]byte(contractCoreInputVersion + ":empty-positive:" + repo)), Accepted: true}
	}
	if resumed != nil {
		cumulative = resumed
	}
	capture := contractCoreStorageCapture{
		Prior: func(ctx context.Context, path string) (*graph.ContractBoundaryReceipt, *graph.ContractBoundaryReceiptSource, bool, error) {
			for i := len(sources) - 1; i >= 0; i-- {
				physical := sources[i]
				generation := physical.Handle.ViewGeneration()
				actor := actors[generation]
				row, known, e := physical.Handle.ContractBoundaryReceiptForVersionContext(ctx, repo, actor, path, contractBoundaryReceiptVersion)
				if e != nil {
					return nil, nil, false, e
				}
				if row != nil {
					if !row.Accepted {
						return nil, nil, false, graph.ErrContractProjectionStale
					}
					source := graph.ContractBoundaryReceiptSource{GenerationID: generation, Receipt: *row, TargetCheckoutID: checkout}
					return row, &source, true, nil
				}
				if physical.Layer != nil && physical.Layer.HasFile(path) {
					return nil, nil, false, nil
				}
				if generation == 0 {
					return nil, nil, known, nil
				}
			}
			return nil, nil, base == nil, nil
		},
		Dependents: func(ctx context.Context, keys []string) ([]contractCoreDependent, error) {
			var out []contractCoreDependent
			for i, source := range sources {
				rows, e := source.Handle.ContractBoundaryReceiptsForLookupKeysContext(ctx, keys, 4096)
				if e != nil {
					return nil, e
				}
				for _, row := range rows {
					hidden := false
					for _, above := range sources[i+1:] {
						if above.Layer != nil && above.Layer.HasFile(row.FilePath) {
							hidden = true
							break
						}
					}
					if hidden {
						continue
					}
					// Sealed unrelated actors in this physical payload are not selected.
					if source.Handle.ViewGeneration() > 0 && row.CheckoutID != actors[source.Handle.ViewGeneration()] {
						continue
					}
					out = append(out, contractCoreDependent{RepoPrefix: row.RepoPrefix, CheckoutID: row.CheckoutID, FilePath: row.FilePath,
						ReceiptVersion: row.Version, ReceiptFingerprint: row.Fingerprint, SourceFingerprint: row.SourceFingerprint, Accepted: row.Accepted, Scope: row.Scope})
				}
			}
			return out, nil
		},
	}
	backend, e := newContractCoreStorageBackend(target, repo, checkout, target.ViewGeneration(), cumulative, nil, capture)
	if e != nil {
		return nil, e
	}
	if resumed != nil {
		// beginFullCoreNamespace will CAS this exact input and restart its
		// receipts atomically before any reset, parse, or graph write.
		backend.expected = resumed
		backend.stateInstalled = true
		backend.resumeFullRoot = true
		return backend, nil
	}
	carried := *cumulative
	carried.CheckoutID = checkout
	carried.Accepted = true
	var inherited *graph.ContractInputState
	if checkoutGeneration > 0 {
		generation := target.ViewGeneration()
		for steps := 0; generation > checkoutGeneration && steps < maxDedicatedBaseActiveAncestryWalk; steps++ {
			row, found, err := target.Catalog().GetViewGeneration(ctx, generation)
			if err != nil {
				return nil, err
			}
			if !found || row.BaseGenerationID < checkoutGeneration || row.BaseGenerationID >= generation {
				break
			}
			if row.BaseGenerationID == checkoutGeneration {
				// The storage CAS follows explicit ancestry past other checkouts
				// and missing headers. Only expect a selected ancestor on this chain.
				inherited = checkoutInput
				break
			}
			generation = row.BaseGenerationID
		}
	}
	if e := target.SetContractInputStateWithWorkReceiptsAndSourcesContext(ctx, inherited, carried, nil, nil, nil); e != nil {
		return nil, e
	}
	backend.state = &carried
	backend.expected = &carried
	backend.stateInstalled = true
	return backend, nil
}
func (b *SparseGenerationBuilder) installSelectedContractCoreInputs(ctx context.Context, idx *Indexer, handle *store_sqlite.Store, req BuildRequest) error {
	hooks := b.contractCoreRuntime
	if hooks == nil {
		return nil
	}
	var base graph.Reader = req.Base
	if req.contractFullCensus {
		base = nil // The claimed source census is a new complete positive root.
	}
	backend, e := selectedContractCoreStorageBackend(ctx, handle, base, req.RepoPrefix, req.Identity.CheckoutID, req.contractFullCensus)
	if e != nil {
		return e
	}
	backend.fullNamespace = req.contractFullCensus
	idx.contractCoreInputs, e = newContractCoreInputJournal(ctx, backend)
	if e != nil {
		return e
	}
	idx.contractCoreInputs.logger = idx.logger
	idx.contractCoreInputs.sources = b.contractSources
	idx.contractCoreRuntime.Store(hooks)
	idx.contractProjectionNeedsWitness = false
	idx.contractInputWitness = nil
	return nil
}

// prepareEmptyContractCoreInputs records deletion masks without running the
// full indexing pass (which would erase payload retained by copy/resume paths).
func (b *SparseGenerationBuilder) prepareEmptyContractCoreInputs(ctx context.Context, handle *store_sqlite.Store, req BuildRequest, plan buildPlan) (*contractCoreInputJournal, error) {
	backend, err := newSelectedContractCoreStorageBackend(ctx, handle, req.Base, req.RepoPrefix, req.Identity.CheckoutID)
	if err != nil {
		return nil, err
	}
	journal, err := newContractCoreInputJournal(ctx, backend)
	if err != nil {
		return nil, err
	}
	journal.logger = b.Logger
	paths := make([]string, 0, len(plan.deleted))
	for _, relative := range plan.deleted {
		path := builderGraphPath(req.RepoPrefix, relative)
		if err := journal.prepare(ctx, nil, path, "", nil, nil, true); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	if err := journal.begin(paths); err != nil {
		return nil, err
	}
	return journal, nil
}
