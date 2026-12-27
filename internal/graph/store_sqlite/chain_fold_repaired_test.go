package store_sqlite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// A fold drops the incomplete row of a member that complete members above it
// made up for, and keeps every other one. Both folds follow the one rule.
func TestChainFoldDropsOnlyRepairedProducerRows(t *testing.T) {
	const producer, excluded, owed = "graph.semantic", "graph.contracts", "deferred"
	repairable := func(row ProducerCompleteness) bool {
		return row.Producer != excluded && row.State == ProducerStateIncomplete && row.Reason == owed
	}
	type layer struct {
		replaces, deletes, reads []string
		rows                     []ProducerCompleteness
	}
	row := func(state ProducerState, reason string) []ProducerCompleteness {
		return []ProducerCompleteness{{Producer: producer, State: state, Reason: reason}}
	}
	deferred, lasting, complete := row(ProducerStateIncomplete, owed), row(ProducerStateIncomplete, "for good"), row(ProducerStateComplete, "")
	contracts := func(state ProducerState, reason string) []ProducerCompleteness {
		return []ProducerCompleteness{{Producer: excluded, State: state, Reason: reason}}
	}
	for _, tc := range []struct {
		name    string
		layers  []layer // oldest first
		keepAll bool    // fold without a rule
		want    []ProducerCompleteness
	}{
		{name: "one member above covers every file",
			layers: []layer{{replaces: []string{"a", "b"}, rows: deferred}, {replaces: []string{"a", "b"}, rows: complete}}, want: complete},
		{name: "two members above cover them together",
			layers: []layer{{replaces: []string{"a", "b"}, rows: deferred}, {replaces: []string{"b"}, rows: complete}, {replaces: []string{"a"}, rows: complete}}, want: complete},
		{name: "one file is not covered",
			layers: []layer{{replaces: []string{"a", "b"}, rows: deferred}, {replaces: []string{"a"}, rows: complete}}, want: deferred},
		{name: "the file is owed again above",
			layers: []layer{{replaces: []string{"a"}, rows: deferred}, {replaces: []string{"a"}, rows: complete}, {replaces: []string{"a"}, rows: deferred}}, want: deferred},
		{name: "the complete member is below",
			layers: []layer{{replaces: []string{"a"}, rows: complete}, {replaces: []string{"a"}, rows: deferred}}, want: deferred},
		{name: "the member above is not complete",
			layers: []layer{{replaces: []string{"a"}, rows: deferred}, {replaces: []string{"a"}, rows: lasting}}, want: lasting},
		{name: "the member above says nothing",
			layers: []layer{{replaces: []string{"a"}, rows: deferred}, {replaces: []string{"a"}}}, want: deferred},
		{name: "a deleted file owes nothing",
			layers: []layer{{replaces: []string{"a"}, deletes: []string{"b"}, rows: deferred}, {replaces: []string{"a"}, rows: complete}}, want: complete},
		{name: "a file deleted above owes nothing",
			layers: []layer{{replaces: []string{"a", "b"}, rows: deferred}, {replaces: []string{"a"}, rows: complete}, {deletes: []string{"b"}, rows: lasting}}, want: lasting},
		{name: "only a deletion settles it",
			layers: []layer{{replaces: []string{"a"}, rows: deferred}, {deletes: []string{"a"}}}, want: nil},
		{name: "a context file counts as the view counts it",
			layers: []layer{{replaces: []string{"a"}, reads: []string{"c"}, rows: deferred}, {replaces: []string{"a"}, rows: complete}}, want: deferred},
		{name: "a context file is covered by a context file",
			layers: []layer{{replaces: []string{"a"}, reads: []string{"c"}, rows: deferred}, {replaces: []string{"a"}, reads: []string{"c"}, rows: complete}}, want: complete},
		{name: "a lasting reason stays",
			layers: []layer{{replaces: []string{"a"}, rows: lasting}, {replaces: []string{"a"}, rows: complete}}, want: lasting},
		{name: "a lasting reason below a repaired row stays",
			layers: []layer{{replaces: []string{"c"}, rows: lasting}, {replaces: []string{"a"}, rows: deferred}, {replaces: []string{"a"}, rows: complete}}, want: lasting},
		{name: "a producer the rule leaves out",
			layers: []layer{{replaces: []string{"a"}, rows: contracts(ProducerStateIncomplete, owed)}, {replaces: []string{"a"}, rows: contracts(ProducerStateComplete, "")}},
			want:   contracts(ProducerStateIncomplete, owed)},
		{name: "no rule", keepAll: true,
			layers: []layer{{replaces: []string{"a"}, rows: deferred}, {replaces: []string{"a"}, rows: complete}}, want: deferred},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openCatalogStore(t)
			ctx := context.Background()
			var chain []int64
			for _, l := range tc.layers {
				var masks []FileMask
				for mode, paths := range map[OwnershipMode][]string{OwnershipReplace: l.replaces, OwnershipDelete: l.deletes, OwnershipContext: l.reads} {
					for _, p := range paths {
						masks = append(masks, FileMask{RepoPrefix: "repo", FilePath: "repo/" + p + ".go", Mode: mode})
					}
				}
				var nodes []*graph.Node
				for _, p := range l.replaces {
					nodes = append(nodes, flatNode("repo/"+p+".go::F", "repo/"+p+".go"))
				}
				id := flattenMember(t, store, string(rune('a'+len(chain))), nodes, nil, masks, nil, nil)
				require.NoError(t, store.AtGeneration(id).SetProducerStates(l.rows))
				require.NoError(t, store.Catalog().SetViewGenerationState(ctx, id, ViewGenerationReady, ViewGenerationBuilding))
				chain = append(chain, id)
			}
			rule := repairable
			if tc.keepAll {
				rule = nil
			}
			oneShot := reservedGeneration(t, store, "one-shot")
			_, err := store.FlattenGenerationChain(ctx, chain, oneShot, rule)
			require.NoError(t, err)
			stepped := reservedGeneration(t, store, "stepped")
			fold, err := store.BeginChainFold(ctx, ChainFoldRequest{Chain: chain, To: stepped, Owner: "test", Repairable: rule})
			require.NoError(t, err)
			defer func() { _ = fold.Release(ctx) }()
			runFold(t, fold, nil)
			for name, id := range map[string]int64{"one-shot": oneShot, "stepped": stepped} {
				got, err := store.AtGeneration(id).ProducerStates()
				require.NoError(t, err)
				require.ElementsMatch(t, tc.want, got, name)
			}
		})
	}
}
