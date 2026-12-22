//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// unmatchedDeclarations are valid Go files with a handler whose declaration
// the body-facts pass cannot match to the extractor's node.
var unmatchedDeclarations = map[string]string{
	"comment before type parameters": `package fixture
type Box[P any] struct{}
func (b Box /* note */ [P]) Serve(w Writer) { WriteJSON(w, 200, Reply{}) }
func registerBox(router *Router) { router.GET("/box", Serve) }
`,
	"same name twice on one line": `package fixture
func init() { setUp() }; func init() { setUpMore() }
func registerBox(router *Router) { router.GET("/box", init) }
`,
}

// repairPasses runs four passes of the stuck-contract repair, each of which
// finds its waits over.
func repairPasses(t *testing.T, options ContractFollowupCaptureOptions, state *contractRepoRepair) {
	t.Helper()
	r := &ContractStuckRepair{options: ContractStuckRepairOptions{Store: options.Store, MultiIndexer: options.MultiIndexer, Baseline: options, Logger: options.Logger}, ctx: t.Context(), period: time.Hour}
	for range 4 {
		release, ok := options.MultiIndexer.TryRepositoryMutationLanesFor(OutputEntryContractRepair, []string{"fixture"})
		require.True(t, ok)
		r.runAdmittedPass(state, release)
		state.pendingSince, state.headerRetryAt = time.Now().Add(-2*r.period), time.Time{}
	}
}

func repairAttempts(logs *observer.ObservedLogs) int {
	return logs.FilterMessage("contract stuck repair").Len()
}

// One declaration the body-facts pass cannot match must not fail the contract
// baseline of its repository: that baseline would be rebuilt again and again
// without any chance to succeed. The repair completes in one attempt, keeps the
// file's contracts, names the declaration in the log, and leaves nothing for
// a later pass or a restarted process to retry.
func TestContractRepairSettlesAnUnmatchedDeclarationInOneAttempt(t *testing.T) {
	for name, source := range unmatchedDeclarations {
		t.Run(name, func(t *testing.T) {
			options, spy, _, _ := currentReceiptBaselineFixtureWith(t, nil, map[string]string{"box.go": source})
			core, logs := observer.New(zap.InfoLevel)
			options.Logger = zap.New(core)
			// An extraction policy change makes the baseline read each file's
			// accepted source again instead of reusing its receipt.
			options.Config.HTTPClientAliases = []string{"apiGet"}
			state := &contractRepoRepair{repo: "fixture", rebuildBaseline: true}
			repairPasses(t, options, state)
			require.Equal(t, 1, repairAttempts(logs), "the repair must not retry what cannot succeed")
			require.False(t, state.retry)
			header, found, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found && header.Accepted, "the baseline completes")

			row, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/box.go")
			require.NoError(t, err)
			require.True(t, row.Accepted)
			require.False(t, contractReceiptIsFailureEnvelope(row), "the file's contracts are not dropped")
			var receipt contractBoundaryReceipt
			require.NoError(t, json.Unmarshal(row.Payload, &receipt))
			require.NotEmpty(t, receipt.Groups, "the file's route is still a contract")

			warned := logs.FilterMessage("contract facts: declarations not matched, compared by source text").All()
			require.Len(t, warned, 1)
			require.Equal(t, "fixture/box.go", warned[0].ContextMap()["path"])

			// A restarted process starts with a fresh repair state and scans.
			spy.reads.Store(0)
			repairPasses(t, options, &contractRepoRepair{repo: "fixture", scan: true})
			require.Equal(t, 1, repairAttempts(logs), "a restart must not repair the namespace again")
			require.Zero(t, spy.reads.Load(), "a restart must not parse the file again")
		})
	}
}

// Methods with a parenthesized receiver are matched, so their file completes the
// baseline with a full receipt and without a warning.
func TestContractBaselineMatchesParenthesizedReceivers(t *testing.T) {
	options, _, _, _ := currentReceiptBaselineFixtureWith(t, nil, map[string]string{"paren.go": `package fixture
type T struct{}
func (t *(T)) M(w Writer) { WriteJSON(w, 200, Reply{}) }
func (t (T)) N() {}
func registerParen(router *Router) { router.GET("/paren", M) }
`})
	core, logs := observer.New(zap.WarnLevel)
	options.Logger = zap.New(core)
	options.Config.HTTPClientAliases = []string{"apiGet"}
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	header, _, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.True(t, header.Accepted)
	row, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/paren.go")
	require.NoError(t, err)
	require.True(t, row.Accepted)
	require.False(t, row.Scope.Unknown, "scope %+v", row.Scope)
	require.Zero(t, logs.Len(), "%v", logs.All())
}

// Whatever else keeps a file's receipt from being collected fails the same way
// on every attempt, so it must not hold the repository's baseline either. The
// file is accepted with an opaque receipt, which keeps its contracts and makes
// any change reach it, and is not parsed again until it changes.
func TestContractRepairSettlesAFileWithoutReceiptFactsInOneAttempt(t *testing.T) {
	options, _, _, original := currentReceiptBaselineFixtureWith(t, nil, nil)
	core, logs := observer.New(zap.InfoLevel)
	options.Logger = zap.New(core)
	options.Config.HTTPClientAliases = []string{"apiGet"}
	// An extraction without its tree has functions but no way to read them.
	options.Registry.Register(coreOnlyGoExtractor{Extractor: languages.NewGoExtractor()})
	state := &contractRepoRepair{repo: "fixture", rebuildBaseline: true}
	repairPasses(t, options, state)
	require.Equal(t, 1, repairAttempts(logs), "the repair must not retry what cannot succeed")
	require.False(t, state.retry)
	header, _, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.True(t, header.Accepted)
	row, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", original.FilePath)
	require.NoError(t, err)
	require.True(t, row.Accepted)
	_, opaque := contractReceiptOverflowPolicy(row)
	require.True(t, opaque, "scope %+v", row.Scope)
	warned := logs.FilterMessage("contract baseline: file accepted without dependency facts").All()
	require.Len(t, warned, 1)
	require.Equal(t, original.FilePath, warned[0].ContextMap()["path"])

	// Even a later rebuild of the namespace keeps the standing receipt.
	repairPasses(t, options, &contractRepoRepair{repo: "fixture", rebuildBaseline: true})
	require.Len(t, logs.FilterMessage("contract baseline: file accepted without dependency facts").All(), 1)
}

// The first index of a file with an unmatched declaration, and each save of it, stores a complete
// receipt too. A receipt marked incomplete refuses every contract answer of
// the repository until the file changes.
func TestContractJournalCompletesAnUnmatchedDeclaration(t *testing.T) {
	for name, source := range unmatchedDeclarations {
		t.Run(name, func(t *testing.T) {
			options, _, _, _ := currentReceiptBaselineFixtureWith(t, nil, map[string]string{"box.go": source})
			row, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/box.go")
			require.NoError(t, err)
			require.True(t, row.Accepted)
			_, known, err := contractCorePriorReceipt(row, true)
			require.NoError(t, err)
			require.True(t, known, "scope %+v", row.Scope)
		})
	}
}

// An unmatched declaration has no facts to compare, so its source text stands
// for them: any change to it changes the handler's input, and every name in it
// is a lookup, so a change to a type it answers with still reaches it.
func TestContractReceiptComparesAnUnmatchedDeclarationByItsText(t *testing.T) {
	collect := func(source string) contractBoundaryReceipt {
		t.Helper()
		idx := newTestIndexer(graph.New())
		idx.SetRepoPrefix("fixture")
		t.Cleanup(idx.Close)
		parsed, err := languages.NewGoExtractor().Extract("fixture/box.go", []byte(source))
		require.NoError(t, err)
		defer parsed.ReleaseTree()
		receipt, err := idx.collectContractBoundaryReceipt(t.Context(), "fixture/box.go", "go", []byte(source), parsed)
		require.NoError(t, err)
		return receipt
	}
	source := unmatchedDeclarations["comment before type parameters"]
	before, after := collect(source), collect(strings.Replace(source, "200", "201", 1))
	require.Len(t, before.HandlerInputs, 1)
	require.NotEqual(t, before.HandlerInputs, after.HandlerInputs)
	require.Contains(t, before.LookupKeys, contractBoundaryLookupKey("fixture", "type_name", "Reply"))
}
