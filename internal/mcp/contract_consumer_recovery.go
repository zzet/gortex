package mcp

import (
	"context"
	"errors"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// openServedPredecessorBinding opens the predecessor binding for a consumer
// that serves it in place of the current inputs' analysis. It loads the
// registry now; the request reuses that load. An owner the earlier payload
// names whose source the current inputs no longer have (it moved since) is
// staleness of the predecessor, not an integrity failure: the binding is
// refused with ErrContractProjectionStale, so the consumer answers as when no
// predecessor exists. Every other checked failure stays sticky on the
// binding. A cohort that reached the request's arrival (arrivalSeq > 0 and
// proof.Seq >= arrivalSeq) is the current analysis, not a predecessor: there
// a missing owner source also stays sticky and refuses. Callers without an
// arrival pass 0.
func (s *Server) openServedPredecessorBinding(ctx context.Context, selected *graphview.RepoView, checkout string, repos []string, actor indexer.ContractActor, arrivalSeq uint64) (*contractAnalysisContext, *indexer.ContractPublishedCohort, error) {
	binding, proof, err := s.openContractPredecessorBinding(ctx, selected, checkout, repos, actor)
	if err != nil {
		return binding, proof, err
	}
	if arrivalSeq > 0 && proof != nil && proof.Seq >= arrivalSeq {
		return binding, proof, nil
	}
	if _, loadErr := binding.loadRegistry(ctx); errors.Is(loadErr, graph.ErrContractOwnerSourceMissing) {
		binding.close()
		return nil, nil, graph.ErrContractProjectionStale
	}
	return binding, proof, nil
}

// openContractPredecessorBinding first honors owned coordinator metadata. Only
// its explicit absence permits one-moved physical provenance recovery; a known
// invalid/retired predecessor cannot silently select a different historical key.
func (s *Server) openContractPredecessorBinding(ctx context.Context, selected *graphview.RepoView, checkout string, repos []string, actor indexer.ContractActor) (*contractAnalysisContext, *indexer.ContractPublishedCohort, error) {
	binding, proof, err := s.openPublishedContractConsumerBinding(ctx, selected, checkout, repos, actor)
	if errors.Is(err, indexer.ErrContractPublishedCohortAbsent) {
		// No in-memory proof (typically a restart): the persisted cohort a
		// previous process published recovers any number of moved slots whose
		// current states still name it. The legacy one-moved physical recovery
		// stays as the final fallback; its error preserves prior diagnostics.
		views, openErr := s.materializer.OpenPersistedContractCohort(ctx, selected, checkout, repos)
		err = openErr
		if err == nil {
			binding = &contractAnalysisContext{views: views, served: true, recovered: true, registries: &s.contractRegistries}
			if err = binding.validate(ctx); err != nil {
				binding.close()
				binding = nil
			}
			proof = nil
		}
		// A proven retirement is final. The one-move fallback cannot
		// recover it and would mask the retirement diagnostic.
		if binding == nil && !errors.Is(err, graph.ErrContractPredecessorRetired) {
			views, openErr := s.materializer.OpenPreviousContractCohort(ctx, selected, checkout, repos)
			err = openErr
			if err == nil {
				binding = &contractAnalysisContext{views: views, served: true, recovered: true, registries: &s.contractRegistries}
				if err = binding.validate(ctx); err != nil {
					binding.close()
					binding = nil
				}
			}
			// Recovery has neither publication Seq nor receipt history. In particular
			// it can never satisfy an arrival-sequence fresh-success comparison.
			proof = nil
		}
	}
	if errors.Is(err, graph.ErrContractPredecessorRetired) {
		viewmetrics.Count(viewmetrics.ContractAnalysisPredecessorRetiredTotal)
	}
	return binding, proof, err
}
