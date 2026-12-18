package indexer

import "github.com/zzet/gortex/internal/graph"

// contractInvalidationPlanForRepo snapshots the derived contract frontier
// before the repository registry and graph nodes are removed. Cross-repository
// bridge edges may be owned by a surviving repository, so the removed contract
// IDs alone are not enough; include every bridge that points at them.
func (mi *MultiIndexer) contractInvalidationPlanForRepo(idx *Indexer) DerivedInvalidationPlan {
	// mi.graph is the raw store handle (withdrawal filtering is opt-in on
	// serving handles), so contract teardown sees incoming EdgeBridges even
	// after lifecycle admission has withdrawn the departing repository.
	plan, _ := contractUntrackFrontier(idx, func(ids []string) ([]string, error) {
		incoming := mi.graph.GetInEdgesByNodeIDs(ids)
		var bridges []string
		for _, edges := range incoming {
			for _, edge := range edges {
				if edge != nil && edge.Kind == graph.EdgeBridges && edge.From != "" {
					bridges = append(bridges, edge.From)
				}
			}
		}
		return bridges, nil
	})
	return plan
}

func contractUntrackFrontier(idx *Indexer, readBridges func([]string) ([]string, error)) (DerivedInvalidationPlan, error) {
	var plan DerivedInvalidationPlan
	if idx == nil {
		return plan, nil
	}

	registry := idx.ContractRegistry()
	if registry == nil {
		return plan, nil
	}

	contractIDs := make(map[string]struct{})
	for _, contract := range registry.All() {
		if contract.ID == "" {
			continue
		}
		plan.ContractGroups = append(plan.ContractGroups, ContractGroupFrontier{
			WorkspaceID: contract.EffectiveWorkspace(),
			ProjectID:   contract.EffectiveProject(),
			ContractID:  contract.ID,
		})
		if contract.SymbolID != "" {
			plan.ContractSymbolIDs = append(plan.ContractSymbolIDs, contract.SymbolID)
		}
		contractIDs[contract.ID] = struct{}{}
	}
	if len(contractIDs) == 0 {
		return plan, nil
	}

	bridges, err := readBridges(sortedStringKeys(contractIDs))
	if err != nil {
		return DerivedInvalidationPlan{}, err
	}
	bridgeIDs := make(map[string]struct{})
	for _, bridge := range bridges {
		bridgeIDs[bridge] = struct{}{}
	}
	plan.ContractBridgeNodeIDs = sortedStringKeys(bridgeIDs)
	return plan, nil
}
