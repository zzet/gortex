package store_sqlite

import (
	"context"
	"fmt"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.NamesExcludingKindsFinder = (*Store)(nil)

// FindNodesByNamesExcludingKinds is FindNodesByNames without the rows of the
// excluded kinds, in the same per-name order.
//
// nodes is WITHOUT ROWID, so a single filtered SELECT seeks the table row of
// every index entry before it tests the kind: the excluded rows cost as much
// as the kept ones. The kind is a column of nodes_by_name, so the names are
// first matched on that index alone, and only the surviving ids read their
// rows.
func (s *Store) FindNodesByNamesExcludingKinds(names []string, exclude []graph.NodeKind) map[string][]*graph.Node {
	if len(exclude) == 0 {
		return s.FindNodesByNames(names)
	}
	out, err := s.findNodesByNamesExcludingKinds(context.Background(), names, exclude)
	if err == nil {
		return out
	}
	// The single read, filtered here, keeps FindNodesByNames' failure
	// behaviour rather than turning an error into negatives.
	out = make(map[string][]*graph.Node)
	for name, nodes := range s.FindNodesByNames(names) {
		for _, n := range nodes {
			if n != nil && !slices.Contains(exclude, n.Kind) {
				out[name] = append(out[name], n)
			}
		}
	}
	return out
}

func (s *Store) findNodesByNamesExcludingKinds(ctx context.Context, names []string, exclude []graph.NodeKind) (map[string][]*graph.Node, error) {
	uniq := dedupeNonEmpty(names)
	if len(uniq) == 0 {
		return nil, nil
	}
	type hit struct{ name, id string }
	var hits []hit
	ids := make([]string, 0, len(uniq))
	for i := 0; i < len(uniq); i += lookupChunkSize {
		chunk := uniq[i:minInt(i+lookupChunkSize, len(uniq))]
		args := make([]any, 0, len(chunk)+1+len(exclude))
		args = append(args, toAnyArgs(chunk)...)
		args = append(args, s.viewGen)
		for _, kind := range exclude {
			args = append(args, string(kind))
		}
		rows, err := s.db.QueryContext(ctx, namesExcludingKindsIDQuery(len(chunk), len(exclude)), args...)
		if err != nil {
			return nil, fmt.Errorf("find nodes by names excluding kinds: %w", err)
		}
		for rows.Next() {
			var h hit
			if err := rows.Scan(&h.name, &h.id); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan node name: %w", err)
			}
			hits = append(hits, h)
			ids = append(ids, h.id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("find nodes by names excluding kinds: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	out := make(map[string][]*graph.Node, len(uniq))
	if len(ids) == 0 {
		return out, nil
	}
	byID, err := s.getNodesByIDsContext(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, h := range hits {
		// A row deleted between the two reads is skipped, as a later
		// single read would not have seen it.
		if n := byID[h.id]; n != nil {
			out[h.name] = append(out[h.name], n)
		}
	}
	return out, nil
}

// namesExcludingKindsIDQuery matches names, the view generation and the kind
// filter on nodes_by_name alone; its plan must stay a covering-index search.
func namesExcludingKindsIDQuery(names, kinds int) string {
	return `SELECT name, id FROM nodes INDEXED BY nodes_by_name WHERE name IN (` + inPlaceholders(names) +
		`) AND view_gen = ? AND kind NOT IN (` + inPlaceholders(kinds) + `)`
}

var _ graph.RepoLanguageNamesExcludingKindsFinder = (*Store)(nil)

// FindNodesByNamesInRepoLanguagesExcludingKinds is FindNodesByNamesInRepoLanguages
// without the rows of the excluded kinds. As in FindNodesByNamesExcludingKinds,
// names, generation, repository and kind are matched on nodes_by_name alone,
// so an excluded row's table row is never read; the language is a column of
// the row, tested once the surviving rows are read.
func (s *Store) FindNodesByNamesInRepoLanguagesExcludingKinds(names []string, repoPrefix string, languages []string, exclude []graph.NodeKind) map[string][]*graph.Node {
	if len(exclude) == 0 {
		return s.FindNodesByNamesInRepoLanguages(names, repoPrefix, languages)
	}
	out, err := s.findNodesByNamesInRepoLanguagesExcludingKinds(context.Background(), names, repoPrefix, languages, exclude)
	if err == nil {
		return out
	}
	// The scoped read, filtered here, keeps its failure behaviour.
	out = make(map[string][]*graph.Node)
	for name, nodes := range s.FindNodesByNamesInRepoLanguages(names, repoPrefix, languages) {
		for _, n := range nodes {
			if n != nil && !slices.Contains(exclude, n.Kind) {
				out[name] = append(out[name], n)
			}
		}
	}
	return out
}

func (s *Store) findNodesByNamesInRepoLanguagesExcludingKinds(ctx context.Context, names []string, repoPrefix string, languages []string, exclude []graph.NodeKind) (map[string][]*graph.Node, error) {
	if w := s.effectiveWithdrawn(); w != nil && w.has(repoPrefix) {
		return nil, nil
	}
	uniq := dedupeNonEmpty(names)
	if len(uniq) == 0 {
		return nil, nil
	}
	type hit struct{ name, id string }
	var hits []hit
	ids := make([]string, 0, len(uniq))
	for i := 0; i < len(uniq); i += lookupChunkSize {
		chunk := uniq[i:minInt(i+lookupChunkSize, len(uniq))]
		args := make([]any, 0, len(chunk)+2+len(exclude))
		args = append(args, toAnyArgs(chunk)...)
		args = append(args, s.viewGen, repoPrefix)
		for _, kind := range exclude {
			args = append(args, string(kind))
		}
		rows, err := s.db.QueryContext(ctx, repoNamesExcludingKindsIDQuery(len(chunk), len(exclude)), args...)
		if err != nil {
			return nil, fmt.Errorf("find repo nodes by names excluding kinds: %w", err)
		}
		for rows.Next() {
			var h hit
			if err := rows.Scan(&h.name, &h.id); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan node name: %w", err)
			}
			hits = append(hits, h)
			ids = append(ids, h.id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("find repo nodes by names excluding kinds: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	out := make(map[string][]*graph.Node, len(uniq))
	if len(ids) == 0 {
		return out, nil
	}
	byID, err := s.getNodesByIDsContext(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, h := range hits {
		// A row deleted between the two reads is skipped, as a later
		// single read would not have seen it.
		n := byID[h.id]
		if n == nil || (len(languages) > 0 && !slices.Contains(languages, n.Language)) {
			continue
		}
		out[h.name] = append(out[h.name], n)
	}
	return out, nil
}

// repoNamesExcludingKindsIDQuery matches names, the view generation, the
// repository and the kind filter on nodes_by_name alone; its plan must stay a
// covering-index search.
func repoNamesExcludingKindsIDQuery(names, kinds int) string {
	return `SELECT name, id FROM nodes INDEXED BY nodes_by_name WHERE name IN (` + inPlaceholders(names) +
		`) AND view_gen = ? AND repo_prefix = ? AND kind NOT IN (` + inPlaceholders(kinds) + `)`
}
