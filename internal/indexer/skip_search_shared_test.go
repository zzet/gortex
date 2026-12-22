package indexer

// searchIDs runs a query through the indexer's search backend and returns the
// hit IDs.
func searchIDs(idx *Indexer, query string, limit int) []string {
	hits := idx.Search().Search(query, limit)
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	return ids
}
