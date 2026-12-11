package graphview

import (
	"context"
	"errors"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// OpenPersistedContractCohort serves a cohort a previous process (or an actor
// whose in-memory proof is gone) published, using the persisted cohort row as
// discovery. Unlike OpenPreviousContractCohort it recovers ANY number of moved
// physical contributor slots, provided each moved slot's current input state
// names the cohort's witness as its immediate previous publication. A slot
// whose ancestry does not reach the cohort (fold, force-rebuild, multi-step
// move) conservatively refuses. The caller must treat the result as served,
// never fresh: only the coordinator's in-memory proof authorizes freshness.
func (m *Materializer) OpenPersistedContractCohort(ctx context.Context, selected *RepoView, checkout string, repos []string) (views map[string]*ContractAnalysisView, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == nil || m.Store == nil || m.Catalog == nil || m.Leases == nil || len(repos) == 0 || len(repos) > 1024 {
		return nil, graph.ErrContractInputVector
	}
	sorted := slices.Clone(repos)
	slices.Sort(sorted)
	for i := 1; i < len(sorted); i++ {
		if sorted[i] == sorted[i-1] {
			return nil, graph.ErrContractInputVector
		}
	}
	cohort, err := m.Store.LatestContractPublishedCohortContext(ctx, graph.ContractCohortPersistKey(checkout, repos))
	if err != nil {
		return nil, err
	}
	if cohort == nil {
		return nil, graph.ErrContractProjectionIncomplete
	}
	if len(cohort.Targets) != len(repos) {
		return nil, graph.ErrContractInputVector
	}
	actual := make([]string, 0, len(cohort.Targets))
	for _, target := range cohort.Targets {
		if target.Key.CheckoutID != checkout || target.PayloadGeneration <= 0 {
			return nil, graph.ErrContractInputVector
		}
		actual = append(actual, target.Key.RepoPrefix)
	}
	slices.Sort(actual)
	if !slices.Equal(actual, sorted) {
		return nil, graph.ErrContractInputVector
	}
	historical, err := graph.CanonicalContractWitnesses(cohort.Witnesses)
	if err != nil {
		return nil, err
	}
	cohortBySlot := make(map[graph.ContractInputPhysicalSlot]graph.ContractInputWitness, len(historical))
	for _, w := range historical {
		cohortBySlot[graph.ContractWitnessSlot(w)] = w
	}
	// Current source composition comes from the same captures every consumer
	// path uses; logically unaccepted rows still carry their previous identity.
	var captures []*SelectedContractInputs
	for _, repo := range repos {
		var input *SelectedContractInputs
		if selected != nil && selected.ID.RepoPrefix != repo {
			input, err = m.CaptureContractCompanionInputs(ctx, selected, repo, checkout)
		} else {
			input, err = m.CaptureContractInputs(ctx, selected, repo, checkout)
		}
		if err != nil {
			return nil, err
		}
		captures = append(captures, input)
	}
	inputs, err := ComposeSelectedContractInputs(repos[0], checkout, captures...)
	if err != nil {
		return nil, err
	}
	current, err := graph.CanonicalContractWitnesses(inputs.Witnesses)
	if err != nil {
		return nil, err
	}
	if len(current) != len(historical) {
		return nil, graph.ErrContractProjectionStale
	}
	// Canonicalization blanks Previous*, so previous-publication linkage comes
	// from the raw captured rows: every raw row of a slot must agree on it,
	// the same consistency rule ContractWitnessesWithPrevious enforces.
	type slotIdentity struct{ version, fingerprint string }
	rawPrevious := make(map[graph.ContractInputPhysicalSlot]slotIdentity)
	for _, w := range inputs.Witnesses {
		slot := graph.ContractWitnessSlot(w)
		id := slotIdentity{w.State.PreviousInputVersion, w.State.PreviousInputFingerprint}
		if prior, found := rawPrevious[slot]; found && prior != id {
			return nil, graph.ErrContractInputVector
		}
		rawPrevious[slot] = id
	}
	// Every effective physical slot must be the cohort's witness exactly
	// (unchanged — including still-absent companions, which carry
	// Found=false/Accepted=false) or, for a genuinely moved slot, a found
	// witness that names the cohort's identity as its last publication. A
	// fold, a foreign identity, or a newer partial publication of the current
	// identity (the daemon should serve that newer key, not this older
	// cohort) refuses.
	for _, w := range current {
		slot := graph.ContractWitnessSlot(w)
		old, found := cohortBySlot[slot]
		if !found {
			return nil, graph.ErrContractProjectionStale
		}
		if w == old {
			continue
		}
		if !w.Found || !old.State.Accepted {
			return nil, graph.ErrContractProjectionStale
		}
		previous := rawPrevious[slot]
		if previous.version != old.State.InputVersion || previous.fingerprint != old.State.InputFingerprint {
			return nil, graph.ErrContractProjectionStale
		}
		published, readErr := m.Store.ContractInputIdentityPublishedContext(ctx, w)
		if readErr != nil {
			return nil, readErr
		}
		if published {
			return nil, graph.ErrContractProjectionStale
		}
	}
	// prune hands a terminally unusable row (a required attachment or source
	// generation retired) to the store's background writer: it can only ever
	// refuse from now on. A read never takes the write gate itself. The
	// delete is compare-and-delete on the loaded content, so a newer
	// publication that replaced the row since the read survives.
	prune := func() { m.Store.QueueContractPublishedCohortPrune(cohort) }
	historicalCustody := func() error {
		for _, w := range historical {
			if w.GenerationID <= 0 {
				continue
			}
			row, found, readErr := m.Catalog.GetViewGeneration(ctx, w.GenerationID)
			if readErr != nil {
				return readErr
			}
			if !found || row.State == store_sqlite.ViewGenerationRetiring {
				prune()
				return graph.ErrContractPredecessorRetired
			}
			if row.State != store_sqlite.ViewGenerationReady && row.State != store_sqlite.ViewGenerationSuperseded {
				return graph.ErrContractProjectionStale
			}
		}
		return nil
	}
	sources, err := m.AcquireContractServedSources(ctx, inputs)
	if err != nil {
		if custodyErr := historicalCustody(); custodyErr != nil {
			return nil, custodyErr
		}
		return nil, err
	}
	defer sources.Close()
	generations := make([]int64, 0, len(cohort.Targets))
	for _, target := range cohort.Targets {
		generations = append(generations, target.PayloadGeneration)
	}
	payloads := m.Leases.Acquire(generations...)
	defer payloads.Release()
	if err := historicalCustody(); err != nil {
		return nil, err
	}
	views = map[string]*ContractAnalysisView{}
	defer func() {
		if err != nil {
			for _, view := range views {
				view.Close()
			}
			views = nil
		}
	}()
	for _, target := range cohort.Targets {
		header, w, readErr := m.Store.ContractAttachmentProofContext(ctx, target.Key)
		if readErr != nil {
			if errors.Is(readErr, graph.ErrContractPredecessorRetired) {
				prune()
			}
			return views, readErr
		}
		if header == nil {
			prune()
			return views, graph.ErrContractPredecessorRetired
		}
		canonical, normalizeErr := graph.CanonicalContractWitnesses(w)
		if normalizeErr != nil {
			return views, normalizeErr
		}
		// The attachment's own persisted witness vector must be the cohort's:
		// the row was discovery, this is the authority check.
		if header.PayloadGeneration != target.PayloadGeneration || !slices.Equal(canonical, historical) {
			return views, graph.ErrContractProjectionStale
		}
		analysis, openErr := m.OpenServedContractAnalysis(ctx, target.Key, target.PayloadGeneration, historical, sources)
		if openErr != nil {
			header, _, recheckErr := m.Store.ContractAttachmentProofContext(ctx, target.Key)
			if recheckErr != nil {
				if errors.Is(recheckErr, graph.ErrContractPredecessorRetired) {
					prune()
				}
				return views, recheckErr
			}
			if header == nil {
				prune()
				return views, graph.ErrContractPredecessorRetired
			}
			return views, openErr
		}
		views[target.Key.RepoPrefix] = analysis
	}
	if err := inputs.Validate(ctx); err != nil {
		return views, err
	}
	return views, nil
}
