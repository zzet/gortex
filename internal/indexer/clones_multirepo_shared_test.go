package indexer

import "github.com/zzet/gortex/internal/graph"

// repoA within-repo Type-2 clone pair: sumActiveItems / sumEnabledRecords.
const mrRepoAClone1 = `package main

func sumActiveItems(items []Item) int {
	total := 0
	for i := 0; i < len(items); i++ {
		if items[i].Active {
			total += items[i].Weight * factor
		} else {
			total -= items[i].Penalty
		}
	}
	if total < 0 {
		total = 0
	}
	return total
}
`

const mrRepoAClone2 = `package main

func sumEnabledRecords(records []Record) int {
	sum := 0
	for idx := 0; idx < len(records); idx++ {
		if records[idx].Enabled {
			sum += records[idx].Score * multiplier
		} else {
			sum -= records[idx].Fine
		}
	}
	if sum < 0 {
		sum = 0
	}
	return sum
}
`

// repoB within-repo Type-2 clone pair: scanOpenRows / scanLiveRows. A
// distinct shape from repoA's pair so each repo's within-repo clone is
// independent of the other's.
const mrRepoBClone1 = `package main

func scanOpenRows(conn *Conn, statement string) error {
	rows, err := conn.Query(statement)
	if err != nil {
		return wrap(err, "query failed")
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr != nil {
			return scanErr
		}
	}
	return rows.Err()
}
`

// repoSimilarEdgeSet returns the EdgeSimilarTo directed-edge set whose
// endpoints both live in repoPrefix.
func repoSimilarEdgeSet(g graph.Store, repoPrefix string) map[[2]string]struct{} {
	set := make(map[[2]string]struct{})
	for _, e := range g.AllEdges() {
		if e.Kind != graph.EdgeSimilarTo {
			continue
		}
		from := g.GetNode(e.From)
		to := g.GetNode(e.To)
		if from == nil || to == nil {
			continue
		}
		if from.RepoPrefix != repoPrefix || to.RepoPrefix != repoPrefix {
			continue
		}
		set[[2]string{e.From, e.To}] = struct{}{}
	}
	return set
}
