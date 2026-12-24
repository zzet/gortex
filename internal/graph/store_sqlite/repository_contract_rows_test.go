package store_sqlite

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const sharedContractRoute = "project::http::GET::/shared"

// repoContractTables are the tables contract analysis fills for a repository.
var repoContractTables = []string{
	"generation_contract_boundary_receipt",
	"generation_contract_boundary_keys",
	"generation_contract_boundary_baseline",
	"generation_contract_input_state",
	"generation_contract_work",
}

// seedRepoContractRows gives prefix rows in all five tables of s's generation:
// one receipt per file, keysPerFile keys per receipt, and pending work.
func seedRepoContractRows(t *testing.T, s *Store, prefix string, files, keysPerFile int) {
	t.Helper()
	receipts := make([]graph.ContractBoundaryReceipt, 0, files)
	work := make([]graph.ContractWork, 0, files)
	for i := range files {
		receipt := boundaryStorageReceipt(fmt.Sprintf("file_%04d.go", i), "first")
		receipt.RepoPrefix = prefix
		receipt.FilePath = fmt.Sprintf("%s/file_%04d.go", prefix, i)
		receipt.LookupKeys = []string{sharedContractRoute}
		for k := range keysPerFile - 1 {
			receipt.LookupKeys = append(receipt.LookupKeys, fmt.Sprintf("%s::symbol::%d::%d", prefix, i, k))
		}
		receipt.ProducedKeys = nil
		receipts = append(receipts, receipt)
		row := contractWorkFixture(fmt.Sprintf("%s-%d-%d", prefix, s.viewGen, i))
		row.RepoPrefix, row.CheckoutID, row.FilePath, row.OriginGeneration = prefix, "", receipt.FilePath, s.viewGen
		work = append(work, row)
	}
	require.NoError(t, s.SetContractBoundaryReceiptsContext(t.Context(), receipts))
	require.NoError(t, s.SetContractBoundaryReceiptBaselineContext(t.Context(), graph.ContractBoundaryReceiptBaseline{
		RepoPrefix: prefix, Version: "contract-boundary-v1", Fingerprint: "baseline",
	}))
	require.NoError(t, s.SetContractWork(t.Context(), work))
	_, err := s.writerDB.Exec(`INSERT INTO generation_contract_input_state
		(view_gen, repo_prefix, checkout_id, input_version, input_fingerprint, previous_input_version, previous_input_fingerprint, accepted)
		VALUES (?, ?, '', 'v1', 'input', '', '', 1)`, s.viewGen, prefix)
	require.NoError(t, err)
}

func repoContractRowCounts(t *testing.T, s *Store, prefix string) map[string]int {
	t.Helper()
	counts := make(map[string]int, len(repoContractTables))
	for _, table := range repoContractTables {
		counts[table] = countByPrefix(t, s.db, table, prefix)
	}
	return counts
}

func requireNoRepoContractRows(t *testing.T, s *Store, prefix string) {
	t.Helper()
	for table, rows := range repoContractRowCounts(t, s, prefix) {
		require.Zero(t, rows, "%s still holds rows of %s", table, prefix)
	}
}

// contractDependents lists which repositories' files the shared route reaches.
func contractDependents(t *testing.T, s *Store) map[string]int {
	t.Helper()
	receipts, err := s.ContractBoundaryReceiptsForLookupKeysContext(t.Context(), []string{sharedContractRoute}, 100)
	require.NoError(t, err)
	repos := make(map[string]int)
	for _, receipt := range receipts {
		repos[receipt.RepoPrefix]++
	}
	return repos
}

func TestPurgeRepoClearsItsContractRowsInEveryGeneration(t *testing.T) {
	s := openPurgeStore(t)
	for _, generation := range []int64{0, 4, 9} {
		seedRepoContractRows(t, s.AtGeneration(generation), "gone", 3, 2)
		seedRepoContractRows(t, s.AtGeneration(generation), "kept", 2, 2)
	}
	require.Equal(t, map[string]int{"gone": 3, "kept": 2}, contractDependents(t, s))
	kept := repoContractRowCounts(t, s, "kept")

	require.NoError(t, s.PurgeRepo("gone"))

	requireNoRepoContractRows(t, s, "gone")
	require.Equal(t, kept, repoContractRowCounts(t, s, "kept"))
	require.Equal(t, map[string]int{"kept": 2}, contractDependents(t, s),
		"a removed repository's files must not be dependents of a route it shared")
}

// A store written before the purge covered these tables keeps the rows of
// repositories removed long ago, and nothing else of them.
func TestOrphanRepoPrefixesFindsLeftoverContractRows(t *testing.T) {
	for _, leftover := range repoContractTables {
		t.Run(leftover, func(t *testing.T) {
			s := openPurgeStore(t)
			for _, prefix := range []string{"alpha", "gone", "zeta"} {
				seedRepoContractRows(t, s, prefix, 2, 2)
			}
			seedRepoContractRows(t, s.AtGeneration(6), "later", 1, 2)
			for _, table := range repoContractTables {
				if table == leftover {
					continue
				}
				_, err := s.writerDB.Exec(`DELETE FROM ` + table + ` WHERE repo_prefix IN ('gone', 'later')`)
				require.NoError(t, err)
			}

			orphans := s.OrphanRepoPrefixes([]string{"alpha", "ZETA"})
			require.ElementsMatch(t, []string{"gone", "later"}, orphans)
			for _, prefix := range orphans {
				require.NoError(t, s.PurgeRepo(prefix))
				requireNoRepoContractRows(t, s, prefix)
			}
			require.Empty(t, s.OrphanRepoPrefixes([]string{"alpha", "zeta"}))
		})
	}
}

// The repository has too few nodes for the node drain, but more contract rows
// than one step takes. A write in another repository gets in between steps.
func TestDrainRemovesContractRowsInStepsBetweenOtherWrites(t *testing.T) {
	s, plan := untrackContextFixture(t)
	seedRepoContractRows(t, s, "provider", contractReceiptDrainChunkSize+20, 20)
	seedRepoContractRows(t, s, "consumer", 2, 2)
	consumer := repoContractRowCounts(t, s, "consumer")
	total := 0
	for _, rows := range repoContractRowCounts(t, s, "provider") {
		total += rows
	}
	before, _ := s.ContractReceiptWriteSample("provider")
	_, receiptsChanged := s.ContractReceiptEvents()

	var steps, removed int
	t.Cleanup(SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		if phase != "contract_rows" {
			return
		}
		steps++
		removed += count
		require.Equal(t, "provider", prefix)
		require.LessOrEqual(t, count, basePurgeNodeChunkSize)
		if steps == 1 {
			require.Equal(t, 20, countByPrefix(t, s.db, "generation_contract_boundary_receipt", "provider"))
		}
		begun, done := s.ContractReceiptWriteSample("provider")
		require.Greater(t, begun, done, "a scan may not reuse receipts that are being removed")
		written := make(chan error, 1)
		go func() {
			written <- s.AddBatchChecked([]*graph.Node{{
				ID: fmt.Sprintf("consumer/app.go::Saved%d", steps), Name: "Saved", RepoPrefix: "consumer",
				FilePath: "consumer/app.go", Kind: graph.KindFunction,
			}}, nil)
		}()
		select {
		case err := <-written:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("a save in another repository waited for the whole removal")
		}
	}))
	require.NoError(t, s.DrainUnreferencedBaseRepoRowsContext(t.Context(), "provider"))

	require.Equal(t, total, removed)
	require.Greater(t, steps, len(repoContractTables))
	requireNoRepoContractRows(t, s, "provider")
	require.Equal(t, consumer, repoContractRowCounts(t, s, "consumer"))
	require.Equal(t, map[string]int{"consumer": 2}, contractDependents(t, s))
	begun, done := s.ContractReceiptWriteSample("provider")
	require.Greater(t, begun, before)
	require.Equal(t, begun, done)
	select {
	case <-receiptsChanged:
	default:
		t.Error("a contract job waiting on the receipts was not woken")
	}

	revision, err := s.PayloadInputRevisionContext(t.Context())
	require.NoError(t, err)
	committed, err := s.PurgeRepoWithRestubsContext(t.Context(), "provider", revision, plan)
	require.NoError(t, err)
	require.True(t, committed)
	require.Empty(t, s.GetRepoNodes("provider"))
}

// Both deletes hold the writer every save waits for, so they may not read the
// contract rows of the repositories that stay.
func TestContractRowDeletesSeekByRepository(t *testing.T) {
	s := openPurgeStore(t)
	for _, table := range repoContractTables {
		keys, err := s.primaryKeyColumns(table)
		require.NoError(t, err)
		for _, query := range []string{purgeRepoContractRowsSQL(table), drainRepoContractRowsSQL(table, keys)} {
			plan := planOfUnbound(t, s, query)
			require.Contains(t, plan, "(view_gen=? AND repo_prefix=?", query)
			require.NotContains(t, plan, "SCAN "+table, query)
		}
	}
}
