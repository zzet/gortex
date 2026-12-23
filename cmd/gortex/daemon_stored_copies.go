package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

func storedRowsStatus(cost *store_sqlite.BaseCorpusCost) *daemon.StoredRows {
	if cost == nil {
		return nil
	}
	return &daemon.StoredRows{Nodes: cost.Nodes, Edges: cost.Edges, IndexedBytesEstimate: cost.IndexedBytesEstimate}
}

// storedCopiesStatus translates the stored-copy census onto the wire.
func storedCopiesStatus(repos []indexer.RepositoryStoredCopies) []daemon.RepoStoredCopies {
	var out []daemon.RepoStoredCopies
	for _, repo := range repos {
		wire := daemon.RepoStoredCopies{
			Repo: repo.Repo, GraphID: repo.GraphID, FullCopies: len(repo.Copies),
			LiveCorpus: storedRowsStatus(repo.LiveCorpus), Layers: repo.Layers, LayersUnknown: repo.LayersUnknown,
		}
		if repo.LiveCorpus != nil {
			wire.FullCopies++
		}
		if repo.Layers > repo.LayersUnknown {
			wire.LayerRows = storedRowsStatus(&repo.LayersCost)
		}
		for _, stored := range repo.Copies {
			entry := daemon.StoredCopy{
				GenerationID: stored.GenerationID, State: string(stored.State), Reason: string(stored.Reason),
				RefViews: stored.RefViews, Rows: storedRowsStatus(stored.Cost),
			}
			for _, holder := range stored.Worktrees {
				entry.Worktrees = append(entry.Worktrees, daemon.StoredCopyWorktree(holder))
			}
			wire.Generations = append(wire.Generations, entry)
		}
		out = append(out, wire)
	}
	return out
}

// The text form names this many copies per repository, and holders per copy;
// the JSON form carries all of them.
const (
	storedCopyLines   = 12
	storedCopyHolders = 3
)

// renderStoredCopies writes, per repository, the full copies the store holds
// and why. Repositories with nothing beside their live corpus share one line.
func renderStoredCopies(w io.Writer, s *daemon.StorageStatus) {
	repos := s.StoredCopies
	if len(repos) == 0 {
		return
	}
	fmt.Fprintln(w, "  stored full copies (rows from maintained counters, sizes estimated from them):")
	var plain int
	var plainRows, shares daemon.StoredRows
	for _, repo := range repos {
		addStoredRows(&shares, repo.LiveCorpus)
		if repo.GraphID == "contract_analysis" {
			fmt.Fprintf(w, "    contract analysis results: %d  %s\n", repo.Layers, formatStoredRows(repo.LayerRows))
			continue
		}
		if len(repo.Generations) == 0 && repo.Layers == 0 {
			plain++
			addStoredRows(&plainRows, repo.LiveCorpus)
			continue
		}
		total, unknown := daemon.StoredRows{}, repo.LayersUnknown
		addStoredRows(&total, repo.LiveCorpus)
		addStoredRows(&total, repo.LayerRows)
		for _, stored := range repo.Generations {
			if stored.Rows == nil {
				unknown++
			}
			addStoredRows(&total, stored.Rows)
		}
		name := repo.Repo
		if name == "" {
			name = "(removed repository " + repo.GraphID + ")"
		}
		fmt.Fprintf(w, "    %s: full copies=%d  total %s", name, repo.FullCopies, formatStoredRows(&total))
		if unknown > 0 {
			fmt.Fprintf(w, " (partial, unknown=%d)", unknown)
		}
		fmt.Fprintln(w)
		if live := repo.LiveCorpus; live != nil {
			share := ""
			if sum := total.Nodes + total.Edges; sum > 0 && unknown == 0 {
				share = fmt.Sprintf("  (~%.0f%% of rows)", 100*float64(live.Nodes+live.Edges)/float64(sum))
			}
			fmt.Fprintf(w, "      generation 0: live corpus as last indexed  %s%s\n", formatStoredRows(live), share)
		}
		for i, stored := range repo.Generations {
			if i == storedCopyLines {
				fmt.Fprintf(w, "      ... %d more, see --format json\n", len(repo.Generations)-i)
				break
			}
			fmt.Fprintf(w, "      generation %d: %s  %s\n", stored.GenerationID, storedCopyReason(stored), formatStoredRows(stored.Rows))
		}
		if repo.Layers > 0 {
			fmt.Fprintf(w, "      other generations: %d (changes and analysis, not full copies)  %s\n",
				repo.Layers, formatStoredRows(repo.LayerRows))
		}
	}
	if plain > 0 {
		fmt.Fprintf(w, "    repositories with only a live corpus: %d  %s\n", plain, formatStoredRows(&plainRows))
	}
	if all := s.LiveCorpus; all != nil {
		fmt.Fprintf(w, "    generation 0, all repositories: %s", formatStoredRows(all))
		if later := all.Nodes + all.Edges - shares.Nodes - shares.Edges; later > 0 {
			fmt.Fprintf(w, "  (%d rows added after indexing, in no repository's share)", later)
		}
		fmt.Fprintln(w)
	}
}

func addStoredRows(sum, rows *daemon.StoredRows) {
	if rows != nil {
		sum.Nodes += rows.Nodes
		sum.Edges += rows.Edges
		sum.IndexedBytesEstimate += rows.IndexedBytesEstimate
	}
}

func formatStoredRows(rows *daemon.StoredRows) string {
	if rows == nil {
		return "rows=unknown"
	}
	return fmt.Sprintf("rows=%d  est=%s", rows.Nodes+rows.Edges, formatBytes(nonNegative(rows.IndexedBytesEstimate)))
}

// storedCopyReason is the sentence for a copy's reason, with its holders.
func storedCopyReason(stored daemon.StoredCopy) string {
	var held []string
	for _, worktree := range stored.Worktrees {
		name := worktree.RootPath
		if name == "" {
			name = worktree.CheckoutID
		}
		if worktree.Dormant {
			name += " (dormant)"
		}
		held = append(held, "worktree "+name)
	}
	for _, view := range stored.RefViews {
		held = append(held, "ref view "+view)
	}
	if len(held) > storedCopyHolders {
		held = append(held[:storedCopyHolders:storedCopyHolders], fmt.Sprintf("%d more", len(held)-storedCopyHolders))
	}
	holders := strings.Join(held, ", ")
	switch reason := indexer.StoredCopyReason(stored.Reason); reason {
	case indexer.StoredCopyWorktree, indexer.StoredCopyRefView:
		return "held by " + holders
	case indexer.StoredCopyRetention, indexer.StoredCopyRetired:
		text := "retention window"
		if reason == indexer.StoredCopyRetired {
			text = "retired, waiting for cleanup"
			if stored.State == string(store_sqlite.ViewGenerationRetiring) {
				text = "retired, cleanup under way"
			}
		}
		if holders != "" {
			text += ", also held by " + holders
		}
		return text
	default:
		return stored.Reason
	}
}
