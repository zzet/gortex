package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// contractGenerationTables hold what contract analysis recorded about a
// repository, in the order they are deleted. The baseline goes first: it says
// that the receipts cover the whole repository, and without it the next
// contract request rebuilds them, so a removal given up halfway loses nothing.
// The receipts come next: once they are gone, no lookup returns the
// repository's files as dependents.
//
// Every key of these tables starts with view_gen, so a filter on repo_prefix
// alone reads the rows of all other repositories too. The statements below
// name the generations instead and seek in each.
var contractGenerationTables = []string{
	"generation_contract_boundary_baseline",
	contractReceiptTable,
	"generation_contract_boundary_keys",
	"generation_contract_input_state",
	"generation_contract_work",
}

const contractReceiptTable = "generation_contract_boundary_receipt"

// contractRowsByRepo names table for a seek on (view_gen, repo_prefix).
func contractRowsByRepo(table string) string {
	if table == "generation_contract_work" {
		// Its primary key has no repo_prefix, and without planner statistics
		// SQLite picks it anyway and reads every repository's work.
		return table + ` INDEXED BY generation_contract_work_scope`
	}
	return table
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
		SELECT g, (SELECT MIN(repo_prefix) FROM ` + contractRowsByRepo(table) + ` WHERE view_gen = g AND repo_prefix > '')
		FROM (` + contractGenerationsSQL(table) + `)
		UNION ALL
		SELECT g, (SELECT MIN(repo_prefix) FROM ` + contractRowsByRepo(table) + ` WHERE view_gen = g AND repo_prefix > p)
		FROM owners WHERE p IS NOT NULL
	) SELECT DISTINCT p FROM owners WHERE p IS NOT NULL`
}

// purgeRepoContractRowsSQL deletes one repository's rows of every generation.
func purgeRepoContractRowsSQL(table string) string {
	return `DELETE FROM ` + contractRowsByRepo(table) + ` WHERE view_gen IN (` + contractGenerationsSQL(table) + `) AND repo_prefix = ?`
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

// contractReceiptDrainChunkSize and contractReceiptDrainBytes bound a step over
// the receipts. One receipt can hold megabytes, and deleting it visits all its
// pages, where a row of the other tables holds a few keys.
const (
	contractReceiptDrainChunkSize = 100
	contractReceiptDrainBytes     = 1 << 20
)

// contractReceiptSizesSQL reads the sizes of the receipts that the next step
// would delete, in the same order.
const contractReceiptSizesSQL = `SELECT length(receipt) FROM ` + contractReceiptTable + `
	WHERE view_gen = ? AND repo_prefix = ? ORDER BY checkout_id, file_path LIMIT ?`

// nextRepoContractGenerationSQL finds a generation that holds rows of a
// repository.
func nextRepoContractGenerationSQL(table string) string {
	return `SELECT g FROM (` + contractGenerationsSQL(table) + `)
		WHERE EXISTS (SELECT 1 FROM ` + contractRowsByRepo(table) + ` WHERE view_gen = g AND repo_prefix = ?) LIMIT 1`
}

// drainRepoContractRowsSQL deletes one bounded step of a repository's rows of
// one generation. Its arguments are the generation, the prefix and the most
// rows.
func drainRepoContractRowsSQL(table string, keys []string) string {
	key, order := strings.Join(keys, ", "), ""
	if table == contractReceiptTable {
		order = ` ORDER BY checkout_id, file_path`
	}
	return `DELETE FROM ` + table + ` WHERE view_gen = ?1 AND (` + key + `) IN (
		SELECT ` + key + ` FROM ` + contractRowsByRepo(table) + ` WHERE view_gen = ?1 AND repo_prefix = ?2` + order + ` LIMIT ?3)`
}

// DrainRepoContractRowsContext deletes a departing repository's contract rows
// of every generation in bounded, yielding transactions, ahead of the purge that
// removes the rest of the repository. No restub plan reads them, and they are no
// payload input, so other repositories' builds stay valid.
func (s *Store) DrainRepoContractRowsContext(ctx context.Context, prefix string) error {
	if s.viewGen != baseViewGeneration {
		return s.atBase().DrainRepoContractRowsContext(ctx, prefix)
	}
	if prefix == "" || s.bulkWindowOpen.Load() {
		return nil
	}
	defer s.beginContractReceiptRemoval(prefix)()
	var walEpisode retirementWALEpisode
	for _, table := range contractGenerationTables {
		if err := s.drainRepoContractTable(ctx, table, prefix, &walEpisode); err != nil {
			return fmt.Errorf("store_sqlite: drain %s: %w", table, err)
		}
	}
	return nil
}

func (s *Store) drainRepoContractTable(ctx context.Context, table, prefix string, walEpisode *retirementWALEpisode) error {
	keys, err := s.primaryKeyColumns(table)
	if err != nil {
		return err
	}
	next, query := nextRepoContractGenerationSQL(table), drainRepoContractRowsSQL(table, keys)
	for {
		// A read, so the writer is only taken when there is a row to delete.
		var generation int64
		err := s.db.QueryRowContext(ctx, next, prefix).Scan(&generation)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.yieldToEditWriters(ctx); err != nil {
			return err
		}
		if err := s.awaitWALUnderCeiling(ctx, baseViewGeneration, walEpisode); err != nil {
			return err
		}
		limit := basePurgeNodeChunkSize
		if table == contractReceiptTable {
			if limit, err = s.contractReceiptStepRows(ctx, generation, prefix); err != nil {
				return err
			}
		}
		deleted, err := s.drainRepoContractRowsStep(ctx, prefix, query, generation, limit)
		if err != nil {
			return err
		}
		if deleted == 0 {
			return nil // a bulk window opened or the rows are gone: the purge takes the rest
		}
		notifyBaseDrainChunk(prefix, "contract_rows", deleted)
	}
}

// contractReceiptStepRows counts the receipts of the next step. The one that
// reaches the byte limit still belongs to it, so every step deletes at least
// one. Every row it reads costs the whole receipt, even for the size alone,
// because the table is WITHOUT ROWID. That is why it stops at the limit, and
// why it runs before the writer is taken.
func (s *Store) contractReceiptStepRows(ctx context.Context, generation int64, prefix string) (count int, err error) {
	rows, err := s.db.QueryContext(ctx, contractReceiptSizesSQL, generation, prefix, contractReceiptDrainChunkSize)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for total := int64(0); total < contractReceiptDrainBytes && rows.Next(); count++ {
		var size int64
		if err := rows.Scan(&size); err != nil {
			return 0, err
		}
		total += size
	}
	return count, rows.Err()
}

func (s *Store) drainRepoContractRowsStep(ctx context.Context, prefix, query string, generation int64, limit int) (deleted int, err error) {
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
	res, err := owner.tx.ExecContext(ctx, query, generation, prefix, limit)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	return int(n), owner.commit(ctx)
}
