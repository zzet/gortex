package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// contractGenerationTables hold what contract analysis recorded about a
// repository. The receipts come first: once they are gone, no lookup returns
// the repository's files as dependents.
//
// Every key of these tables starts with view_gen, so a filter on repo_prefix
// alone reads the rows of all other repositories too. The statements below
// name the generations instead and seek in each.
var contractGenerationTables = []string{
	"generation_contract_boundary_receipt",
	"generation_contract_boundary_keys",
	"generation_contract_boundary_baseline",
	"generation_contract_input_state",
	"generation_contract_work",
}

// contractGenerationsSQL lists the generations present in table, one seek each.
func contractGenerationsSQL(table string) string {
	return `WITH RECURSIVE gens(g) AS (
		SELECT MIN(view_gen) FROM ` + table + `
		UNION ALL
		SELECT (SELECT MIN(view_gen) FROM ` + table + ` WHERE view_gen > g) FROM gens WHERE g IS NOT NULL
	) SELECT g FROM gens WHERE g IS NOT NULL`
}

// contractRepoPrefixesSQL lists the nonempty repo prefixes present in table,
// one seek per generation and prefix.
func contractRepoPrefixesSQL(table string) string {
	return `WITH RECURSIVE owners(g, p) AS (
		SELECT g, (SELECT MIN(repo_prefix) FROM ` + table + ` WHERE view_gen = g AND repo_prefix > '')
		FROM (` + contractGenerationsSQL(table) + `)
		UNION ALL
		SELECT g, (SELECT MIN(repo_prefix) FROM ` + table + ` WHERE view_gen = g AND repo_prefix > p)
		FROM owners WHERE p IS NOT NULL
	) SELECT DISTINCT p FROM owners WHERE p IS NOT NULL`
}

// purgeRepoContractRowsSQL deletes one repository's rows of every generation.
func purgeRepoContractRowsSQL(table string) string {
	target := table
	if table == "generation_contract_work" {
		// Its primary key has no repo_prefix, and without planner statistics
		// SQLite picks it anyway and reads every repository's work.
		target += ` INDEXED BY generation_contract_work_scope`
	}
	return `DELETE FROM ` + target + ` WHERE view_gen IN (` + contractGenerationsSQL(table) + `) AND repo_prefix = ?`
}

func purgeRepoContractRowsTx(ctx context.Context, tx *sql.Tx, prefix string) (changed bool, err error) {
	for _, table := range contractGenerationTables {
		res, err := tx.ExecContext(ctx, purgeRepoContractRowsSQL(table), prefix)
		if err != nil {
			return false, fmt.Errorf("%s: %w", table, err)
		}
		if n, rowsErr := res.RowsAffected(); rowsErr == nil && n > 0 {
			changed = true
		}
	}
	return changed, nil
}

// drainRepoContractRowsSQL deletes one bounded step of a repository's base rows.
func drainRepoContractRowsSQL(table string, keys []string) string {
	key := strings.Join(keys, ", ")
	return `DELETE FROM ` + table + ` WHERE view_gen = 0 AND (` + key + `) IN (
		SELECT ` + key + ` FROM ` + table + ` WHERE view_gen = 0 AND repo_prefix = ? LIMIT ?)`
}

// contractReceiptDrainChunkSize bounds a step over the receipts. Their rows
// can hold megabytes, where a row of the other tables holds a few keys.
const contractReceiptDrainChunkSize = 100

// drainBaseRepoContractRows deletes a departing repository's base contract
// rows in bounded, yielding transactions. No restub plan reads them, and they
// are no payload input, so other repositories' builds stay valid.
func (s *Store) drainBaseRepoContractRows(ctx context.Context, prefix string, walEpisode *retirementWALEpisode) error {
	defer s.beginContractReceiptRemoval(prefix)()
	for _, table := range contractGenerationTables {
		keys, err := s.primaryKeyColumns(table)
		if err != nil {
			return fmt.Errorf("store_sqlite: read primary key of %s: %w", table, err)
		}
		query, limit := drainRepoContractRowsSQL(table, keys), basePurgeNodeChunkSize
		if table == "generation_contract_boundary_receipt" {
			limit = contractReceiptDrainChunkSize
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.yieldToEditWriters(ctx); err != nil {
				return err
			}
			if err := s.awaitWALUnderCeiling(ctx, baseViewGeneration, walEpisode); err != nil {
				return err
			}
			deleted, err := s.drainBaseRepoContractRowsStep(ctx, prefix, query, limit)
			if err != nil {
				return fmt.Errorf("store_sqlite: drain %s: %w", table, err)
			}
			if deleted > 0 {
				notifyBaseDrainChunk(prefix, "contract_rows", deleted)
			}
			if deleted < limit {
				break
			}
		}
	}
	return nil
}

func (s *Store) drainBaseRepoContractRowsStep(ctx context.Context, prefix, query string, limit int) (deleted int, err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return 0, err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return 0, nil
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return 0, err
	}
	defer owner.finish(&err)

	if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, prefix); err != nil {
		return 0, err
	}
	res, err := owner.tx.ExecContext(ctx, query, prefix, limit)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	return int(n), owner.commit(ctx)
}
