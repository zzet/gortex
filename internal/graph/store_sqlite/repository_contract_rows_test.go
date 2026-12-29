package store_sqlite

import (
	"context"
	"fmt"
	"strings"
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
	for _, tc := range []struct {
		gone string
		kept []string
	}{
		{gone: "gone", kept: []string{"kept"}},
		{gone: "a", kept: []string{"ab", "a@team"}},
		{gone: "ab", kept: []string{"a", "a@team"}},
		{gone: "a@team", kept: []string{"a", "ab"}},
	} {
		t.Run(tc.gone, func(t *testing.T) {
			s := openPurgeStore(t)
			dependents := map[string]int{tc.gone: 3}
			for _, generation := range []int64{0, 4, 9} {
				seedRepoContractRows(t, s.AtGeneration(generation), tc.gone, 3, 2)
				for _, prefix := range tc.kept {
					seedRepoContractRows(t, s.AtGeneration(generation), prefix, 2, 2)
					dependents[prefix] = 2
				}
			}
			require.Equal(t, dependents, contractDependents(t, s))
			kept := make(map[string]map[string]int)
			for _, prefix := range tc.kept {
				kept[prefix] = repoContractRowCounts(t, s, prefix)
			}

			require.NoError(t, s.PurgeRepo(tc.gone))

			requireNoRepoContractRows(t, s, tc.gone)
			for _, prefix := range tc.kept {
				require.Equal(t, kept[prefix], repoContractRowCounts(t, s, prefix))
			}
			delete(dependents, tc.gone)
			require.Equal(t, dependents, contractDependents(t, s),
				"a removed repository's files must not be dependents of a route it shared")
		})
	}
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

// The repository has more contract rows than one step takes, in two
// generations. A write in another repository gets in between steps.
func TestDrainRemovesContractRowsInStepsBetweenOtherWrites(t *testing.T) {
	s := openPurgeStore(t)
	layer := s.AtGeneration(4)
	seedRepoContractRows(t, s, "gone", contractReceiptDrainChunkSize+20, 20)
	seedRepoContractRows(t, layer, "gone", 2, 2)
	seedRepoContractRows(t, s, "kept", 2, 2)
	seedRepoContractRows(t, layer, "kept", 2, 2)
	kept := repoContractRowCounts(t, s, "kept")
	total := 0
	for _, rows := range repoContractRowCounts(t, s, "gone") {
		total += rows
	}
	before, _ := s.ContractReceiptWriteSample("gone")
	_, receiptsChanged := s.ContractReceiptEvents()

	var steps, removed int
	t.Cleanup(SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		steps++
		removed += count
		require.Equal(t, "gone", prefix)
		require.Equal(t, "contract_rows", phase)
		require.LessOrEqual(t, count, basePurgeNodeChunkSize)
		if steps == 1 {
			// Whatever is left when a removal is given up, no baseline vouches for it.
			for _, handle := range []*Store{s, layer} {
				baseline, err := handle.ContractBoundaryReceiptBaselineContext(t.Context(), "gone", "")
				require.NoError(t, err)
				require.Equal(t, handle != s, baseline != nil)
			}
			require.Equal(t, contractReceiptDrainChunkSize+22, countByPrefix(t, s.db, contractReceiptTable, "gone"))
		}
		begun, done := s.ContractReceiptWriteSample("gone")
		require.Greater(t, begun, done, "a scan may not reuse receipts that are being removed")
		written := make(chan error, 1)
		go func() {
			written <- s.AddBatchChecked([]*graph.Node{{
				ID: fmt.Sprintf("kept/app.go::Saved%d", steps), Name: "Saved", RepoPrefix: "kept",
				FilePath: "kept/app.go", Kind: graph.KindFunction,
			}}, nil)
		}()
		select {
		case err := <-written:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("a save in another repository waited for the whole removal")
		}
	}))
	require.NoError(t, s.DrainRepoContractRowsContext(t.Context(), "gone"))

	require.Equal(t, total, removed)
	require.Greater(t, steps, 2*len(repoContractTables))
	requireNoRepoContractRows(t, s, "gone")
	require.Equal(t, kept, repoContractRowCounts(t, s, "kept"))
	require.Equal(t, map[string]int{"kept": 2}, contractDependents(t, s))
	begun, done := s.ContractReceiptWriteSample("gone")
	require.Greater(t, begun, before)
	require.Equal(t, begun, done)
	select {
	case <-receiptsChanged:
	default:
		t.Error("a contract job waiting on the receipts was not woken")
	}
}

// A few large receipts fill a step before the row limit does. One that is
// larger than the whole byte limit is still removed.
func TestDrainStopsAReceiptStepAtItsByteLimit(t *testing.T) {
	s := openPurgeStore(t)
	seedRepoContractRows(t, s, "gone", 7, 1)
	for path, size := range map[string]int{
		"gone/file_0000.go": contractReceiptDrainBytes / 2,
		"gone/file_0001.go": contractReceiptDrainBytes / 2,
		"gone/file_0002.go": contractReceiptDrainBytes / 2,
		"gone/file_0003.go": 3 * contractReceiptDrainBytes,
		"gone/file_0004.go": 3 * contractReceiptDrainBytes,
		"gone/file_0005.go": 1,
		"gone/file_0006.go": 1,
	} {
		_, err := s.writerDB.Exec(`UPDATE `+contractReceiptTable+` SET receipt = zeroblob(?) WHERE file_path = ?`, size, path)
		require.NoError(t, err)
	}
	var receipts []int
	left := 7
	t.Cleanup(SetBaseDrainChunkHookForTest(func(_, _ string, count int) {
		if now := countByPrefix(t, s.db, contractReceiptTable, "gone"); now < left {
			require.Equal(t, count, left-now)
			receipts = append(receipts, count)
			left = now
		}
	}))
	require.NoError(t, s.DrainRepoContractRowsContext(t.Context(), "gone"))
	require.Equal(t, []int{2, 2, 1, 2}, receipts)
	requireNoRepoContractRows(t, s, "gone")
}

// A repository without contract rows is drained without a write.
func TestDrainWithoutContractRowsLeavesTheWriterAlone(t *testing.T) {
	s := openPurgeStore(t)
	seedRepoContractRows(t, s, "kept", 2, 2)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, s.DrainRepoContractRowsContext(ctx, "gone"))
}

// The deletes hold the writer every save waits for, and the drain looks for
// rows before every step, so none may read the contract rows of the
// repositories that stay.
func TestContractRowDeletesSeekByRepository(t *testing.T) {
	s := openPurgeStore(t)
	for _, table := range repoContractTables {
		keys, err := s.primaryKeyColumns(table)
		require.NoError(t, err)
		for _, query := range []string{
			purgeRepoContractRowsSQL(table), nextRepoContractGenerationSQL(table), drainRepoContractRowsSQL(table, keys),
		} {
			plan := planOfUnbound(t, s, query)
			require.Contains(t, plan, "(view_gen=? AND repo_prefix=?", query)
			require.NotContains(t, plan, "SCAN "+table, query)
		}
		// The startup scan seeks from one prefix to the next.
		plan := planOfUnbound(t, s, contractRepoPrefixesSQL(table))
		require.Equal(t, 2, strings.Count(plan, "(view_gen=? AND repo_prefix>?)"), plan)
		require.NotContains(t, plan, "SCAN "+table, plan)
	}
	// Walking the receipts by primary key reads every receipt in full, so a step
	// picks them from the narrow index. Only their sizes need the table, one row
	// at a time.
	keys, err := s.primaryKeyColumns(contractReceiptTable)
	require.NoError(t, err)
	for _, query := range []string{nextRepoContractGenerationSQL(contractReceiptTable), drainRepoContractRowsSQL(contractReceiptTable, keys)} {
		require.Contains(t, planOfUnbound(t, s, query), "COVERING INDEX contract_boundary_receipt_stamps (view_gen=? AND repo_prefix=?", query)
	}
	require.NotContains(t, planOfUnbound(t, s, contractReceiptSizesSQL), "TEMP B-TREE")
}
