package indexer

import "github.com/zzet/gortex/internal/graph"

// Verbatim affe production lookup, benchmark reference only. It includes checked
// core visit/import and always performs the same live scratch query.
func legacyContractCompletedNameReference(e *contractFollowupEvidence, names []string) map[string][]*graph.Node {
	count := 0
	err := graph.VisitNodesByNamesContext(e.ctx, e.core, names, func(node *graph.Node) bool {
		count++
		if count > graph.ContractProjectionRowLimit {
			e.fail(graph.ErrContractProjectionLimit)
			return false
		}
		if node == nil {
			return true
		}
		if node.Kind == graph.KindContract || node.Kind == graph.KindContractBridge {
			return true
		}
		copyNode := e.detach(node)
		if copyNode == nil {
			return false
		}
		prior, readErr := e.scratch.GetNodesByIDsContext(e.ctx, []string{copyNode.ID})
		if readErr != nil {
			e.fail(readErr)
			return false
		}
		if prior[copyNode.ID] == nil {
			e.AddNode(copyNode)
		}
		return true
	})
	if err != nil {
		e.fail(err)
	}
	if e.err != nil {
		return nil
	}
	out := make(map[string][]*graph.Node)
	err = graph.VisitNodesByNamesContext(e.ctx, e.scratch, names, func(node *graph.Node) bool { out[node.Name] = append(out[node.Name], node); return true })
	if err != nil {
		e.fail(err)
		return nil
	}
	return out
}
