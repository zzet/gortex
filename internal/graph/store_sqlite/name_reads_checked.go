package store_sqlite

import (
	"context"
	"errors"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.CheckedNameReader = (*Store)(nil)

// errNameLookupEncode is returned when a name or language list cannot be
// bound as one JSON parameter.
var errNameLookupEncode = errors.New("sqlite name lookup: encode list")

// repoLanguageNamesQuery is the statement and binds of a repository's name
// read: repoLanguageNamesSeekSQL with languages, repoNamesSeekSQL (every
// language) without. names and languages are already unique; ok is false when
// a list cannot be encoded.
func (s *Store) repoLanguageNamesQuery(names []string, repoPrefix string, languages []string) (string, []any, bool) {
	namesJSON, ok := projectionJSON(names)
	if !ok {
		return "", nil, false
	}
	if len(languages) == 0 {
		return repoNamesSeekSQL, []any{namesJSON, s.viewGen, repoPrefix}, true
	}
	languagesJSON, ok := projectionJSON(languages)
	if !ok {
		return "", nil, false
	}
	return repoLanguageNamesSeekSQL, []any{languagesJSON, namesJSON, repoPrefix, s.viewGen}, true
}

// FindNodesByNamesInRepoLanguagesContext is FindNodesByNamesInRepoLanguages
// (FindNodesByNamesInRepoLanguagesExcludingKinds with exclude), returning the read's error instead
// of an empty or partial answer. A caller that keeps a miss as known-absent
// (the resolver's name caches, a delta's per-stack name cache) reads through
// it: the public form turns a failed read into misses.
func (s *Store) FindNodesByNamesInRepoLanguagesContext(ctx context.Context, names []string, repoPrefix string, languages []string, exclude []graph.NodeKind) (map[string][]*graph.Node, error) {
	uniqNames := uniqueNonEmptyStrings(names)
	if len(uniqNames) == 0 {
		return nil, nil
	}
	if len(exclude) > 0 {
		// The kinds are left out on the name index, before any table row is
		// read, as FindNodesByNamesInRepoLanguagesExcludingKinds does.
		hits, err := s.findNodesByNamesInRepoLanguagesExcludingKinds(ctx, uniqNames, repoPrefix, uniqueStrings(languages), exclude)
		if err != nil {
			return nil, fmt.Errorf("sqlite repository name lookup: %w", err)
		}
		return hits, nil
	}
	q, args, ok := s.repoLanguageNamesQuery(uniqNames, repoPrefix, uniqueStrings(languages))
	if !ok {
		return nil, errNameLookupEncode
	}
	if observe := nameLookupSQLObserver; observe != nil {
		observe(q)
	}
	nodes, err := s.queryNodesSQLContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite repository name lookup: %w", err)
	}
	out := make(map[string][]*graph.Node, len(uniqNames))
	for _, node := range nodes {
		if node != nil {
			out[node.Name] = append(out[node.Name], node)
		}
	}
	return out, nil
}
