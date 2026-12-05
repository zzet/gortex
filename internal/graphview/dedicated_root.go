package graphview

import (
	"context"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// validateDedicatedFullRoot validates the oldest dedicated full root, whether
// it is directly requested or inherited through one or more positive deltas.
// That root must not inherit the mutable generation-zero corpus.
// Generation liveness is also checked by openGeneration before this helper.
// The binding comes from a keyed lookup; this helper does not discover roots,
// pin leases, inspect filesystem state, or change graph ownership.
func validateDedicatedFullRoot(row store_sqlite.ViewGeneration, binding store_sqlite.DedicatedGraph, graphID, repoPrefix string) error {
	if row.BaseGenerationID != 0 || !matchesDedicatedBinding(row, binding, graphID, repoPrefix) {
		return NewViewError(CodeViewBuilding, "dedicated root generation does not match its graph owner, kind, or full-root identity")
	}
	return nil
}

func matchesDedicatedBinding(row store_sqlite.ViewGeneration, binding store_sqlite.DedicatedGraph, graphID, repoPrefix string) bool {
	return row.GenerationID > 0 && row.TreeOID != "" &&
		row.OwnerKind == "dedicated_graph" && row.GenerationKind == "dedicated" &&
		(row.State == store_sqlite.ViewGenerationReady || row.State == store_sqlite.ViewGenerationSuperseded) &&
		row.GraphID == graphID && binding.GraphID == graphID &&
		row.CheckoutID != "" && binding.OwnerCheckoutID == row.CheckoutID &&
		binding.RepoPrefix == repoPrefix
}

// DedicatedBaseCanAnchorCommit checks whether an existing checkout commit can
// keep its dedicated base. The routed commit's catalog reference guards the
// ancestry against retirement while the caller checks metadata. The owner and
// root rules are the same as when opening a view, with one generation reserved
// within the ancestry limit for the dependent commit.
func DedicatedBaseCanAnchorCommit(
	ctx context.Context, catalog *store_sqlite.Catalog, binding store_sqlite.DedicatedGraph,
	repoPrefix string, row store_sqlite.ViewGeneration,
) (bool, error) {
	for depth := 0; depth < MaxDedicatedBaseChainDepth; depth++ {
		if row.BaseGenerationID == 0 {
			return validateDedicatedFullRoot(row, binding, binding.GraphID, repoPrefix) == nil, nil
		}
		if row.BaseGenerationID < 0 || depth+1 == MaxDedicatedBaseChainDepth ||
			!matchesDedicatedBinding(row, binding, binding.GraphID, repoPrefix) {
			return false, nil
		}
		parent, found, err := catalog.GetViewGeneration(ctx, row.BaseGenerationID)
		if err != nil || !found {
			return false, err
		}
		row = parent
	}
	return false, nil
}
