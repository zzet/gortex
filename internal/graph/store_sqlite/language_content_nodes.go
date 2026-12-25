package store_sqlite

import "github.com/zzet/gortex/internal/graph"

var _ graph.ContentNodeReader = (*Store)(nil)

// GetNodesByLanguage pushes the global language predicate into SQLite and
// returns full rows only for the semantic provider that requested them.
func (s *Store) GetNodesByLanguage(language string) []*graph.Node {
	if language == "" {
		return nil
	}
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		args := append([]any{language, s.viewGen}, wArgs...)
		return s.queryNodesSQL(
			`SELECT `+lookupNodeCols+` FROM nodes WHERE language = ? AND view_gen = ? AND `+notIn+` ORDER BY id`,
			args...,
		)
	}
	return s.queryNodesSQL(
		`SELECT `+lookupNodeCols+` FROM nodes WHERE language = ? AND view_gen = ? ORDER BY id`,
		language, s.viewGen,
	)
}

// GetRepoContentNodes selects CONTENT sections for one exact repository. The
// promoted data_class column avoids decoding non-content Meta blobs.
func (s *Store) GetRepoContentNodes(repoPrefix string) []*graph.Node {
	if w := s.effectiveWithdrawn(); w != nil && w.has(repoPrefix) {
		return nil
	}
	return s.queryNodesSQL(
		`SELECT `+lookupNodeCols+` FROM nodes WHERE repo_prefix = ? AND kind = ? AND data_class = 'content' AND view_gen = ? ORDER BY id`,
		repoPrefix, graph.KindDoc, s.viewGen,
	)
}
