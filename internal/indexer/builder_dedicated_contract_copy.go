package indexer

import (
	"context"
	"errors"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// copyRefusedByPendingInputs is the one refusal of a base copy that passes by
// itself (ClaimedDedicatedBaseRequest.InputsRenewed).
const copyRefusedByPendingInputs = "generation zero has no accepted contract inputs"

// Ordinary repo provenance records extractor versions, not the builder's
// installed-producer marker. A current complete primary census can certify
// that separate policy: the copy carries its actual receipts and actor.
// Existing ready generations still require the exact full policy identity.
// The returned reason is why the copy is refused, empty when it is not.
func (b *SparseGenerationBuilder) claimedContractCopyRefusal(ctx context.Context, state graph.RepoIndexState, desired string) string {
	if b.contractCoreRuntime == nil || desired != b.extractorVersionsFingerprint() || state.ExtractorVersions != extractorVersionsFingerprint() {
		return "generation zero was indexed by different extractor versions"
	}
	err := claimedContractCopyBaseline(ctx, b.Store.AtGeneration(generationZero), state.RepoPrefix)
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errCopiedContractInputPending):
		return copyRefusedByPendingInputs
	case errors.Is(err, errCopiedContractCensusMissing):
		return "generation zero has no certified contract receipts"
	default:
		return "generation zero contract state is unreadable"
	}
}

var (
	errCopiedContractInputPending  = errors.New("indexer: copied primary contract input is not accepted")
	errCopiedContractCensusMissing = errors.New("indexer: copied primary contract census is not certified")
)

func claimedContractCopyBaseline(ctx context.Context, handle *store_sqlite.Store, repo string) error {
	state, found, err := handle.ContractInputStateContext(ctx, repo, "")
	if err != nil {
		return err
	}
	if !found || !state.Accepted || state.InputVersion != contractCoreInputVersion || state.InputFingerprint == "" {
		return errCopiedContractInputPending
	}
	baseline, err := handle.ContractBoundaryReceiptBaselineContext(ctx, repo, "")
	if err != nil {
		return err
	}
	if baseline == nil || baseline.Version != contractBoundaryReceiptVersion || baseline.Fingerprint == "" {
		return errCopiedContractCensusMissing
	}
	return nil
}
