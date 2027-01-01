package store_sqlite

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

const boundaryKeysVersion = "contract-boundary-v1"

// boundaryKeysReceipt is a receipt of one fixed file with the given keys. The
// source gives it a fingerprint and a payload of its own, as every save does.
func boundaryKeysReceipt(source, version string, lookup, produced []string) graph.ContractBoundaryReceipt {
	row := boundaryStorageReceipt("saved.go", source)
	row.Version = version
	row.Payload = []byte(`{"records":[],"source":"` + source + `"}`)
	row.LookupKeys, row.ProducedKeys = lookup, produced
	return row
}

func boundaryKeysTexts(t *testing.T, s *Store, query string) []string {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), query)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var texts []string
	for rows.Next() {
		var text string
		require.NoError(t, rows.Scan(&text))
		texts = append(texts, text)
	}
	require.NoError(t, rows.Err())
	return texts
}

const (
	savedBoundaryKeys = `SELECT key_kind||' '||lookup_key FROM generation_contract_boundary_keys WHERE view_gen=0 AND repo_prefix='repo' AND checkout_id='' AND file_path='repo/saved.go'`
	otherBoundaryKeys = `SELECT view_gen||' '||key_kind||' '||lookup_key||' '||repo_prefix||' '||checkout_id||' '||file_path FROM generation_contract_boundary_keys WHERE NOT (view_gen=0 AND repo_prefix='repo' AND checkout_id='' AND file_path='repo/saved.go')`
)

// Between staging a file's receipt and accepting it, a save touches only the
// key rows that differ. The triggers log every row that is deleted (-) or
// written (+), so a set that is deleted and written back unchanged shows up.
func TestContractBoundaryReceiptAcceptanceWritesOnlyChangedKeys(t *testing.T) {
	for _, test := range []struct {
		name                     string
		oldVersion               string
		lookup, produced         []string
		nextLookup, nextProduced []string
		staged, accepted         []string
	}{
		{
			name:   "only the body changed",
			lookup: []string{"a", "b"}, produced: []string{"p"},
			nextLookup: []string{"a", "b"}, nextProduced: []string{"p"},
		},
		{
			name:   "one key added",
			lookup: []string{"a", "b"}, produced: []string{"p"},
			nextLookup: []string{"a", "b", "c"}, nextProduced: []string{"p"},
			staged: []string{"+lookup c"},
		},
		{
			name:   "one key removed",
			lookup: []string{"a", "b"}, produced: []string{"p"},
			nextLookup: []string{"a"}, nextProduced: []string{"p"},
			accepted: []string{"-lookup b"},
		},
		{
			name:   "one key changed",
			lookup: []string{"a", "b"}, produced: []string{"p"},
			nextLookup: []string{"a", "c"}, nextProduced: []string{"p"},
			staged: []string{"+lookup c"}, accepted: []string{"-lookup b"},
		},
		{
			name:   "the same text under the other kind",
			lookup: []string{"a", "b"}, produced: []string{"p"},
			nextLookup: []string{"a"}, nextProduced: []string{"b", "p"},
			staged: []string{"+produced b"}, accepted: []string{"-lookup b"},
		},
		{
			name: "no keys before and after",
		},
		{
			name:       "the first keys",
			nextLookup: []string{"a"}, nextProduced: []string{"p"},
			staged: []string{"+lookup a", "+produced p"},
		},
		{
			name:   "the last keys go",
			lookup: []string{"a", "b"}, produced: []string{"p"},
			accepted: []string{"-lookup a", "-lookup b", "-produced p"},
		},
		{
			name:       "the stored receipt has another version",
			oldVersion: "contract-boundary-v0",
			lookup:     []string{"a", "b"}, produced: []string{"p"},
			nextLookup: []string{"a", "b"}, nextProduced: []string{"p"},
			accepted: []string{"-lookup a", "-lookup b", "-produced p", "+lookup a", "+lookup b", "+produced p"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := openCatalogStore(t)
			ctx := t.Context()
			oldVersion := test.oldVersion
			if oldVersion == "" {
				oldVersion = boundaryKeysVersion
			}
			before := []graph.ContractBoundaryReceipt{boundaryKeysReceipt("before", oldVersion, test.lookup, test.produced)}
			require.NoError(t, s.SetContractBoundaryReceiptsContext(ctx, before))
			require.NoError(t, s.AcceptContractBoundaryReceiptsContext(ctx, before))
			for _, statement := range []string{
				// The same keys of another file, checkout and generation.
				`INSERT INTO generation_contract_boundary_keys(view_gen,key_kind,lookup_key,repo_prefix,checkout_id,file_path) VALUES
				 (0,'lookup','b','repo','','repo/other.go'),(0,'lookup','b','repo','linked','repo/saved.go'),(7,'lookup','b','repo','','repo/saved.go'),
				 (0,'produced','p','repo','','repo/other.go'),(0,'produced','p','repo','linked','repo/saved.go'),(7,'produced','p','repo','','repo/saved.go')`,
				`CREATE TABLE boundary_key_log(entry TEXT NOT NULL)`,
				`CREATE TRIGGER boundary_key_written AFTER INSERT ON generation_contract_boundary_keys BEGIN INSERT INTO boundary_key_log VALUES('+'||NEW.key_kind||' '||NEW.lookup_key); END`,
				`CREATE TRIGGER boundary_key_deleted AFTER DELETE ON generation_contract_boundary_keys BEGIN INSERT INTO boundary_key_log VALUES('-'||OLD.key_kind||' '||OLD.lookup_key); END`,
			} {
				_, err := s.writerDB.ExecContext(ctx, statement)
				require.NoError(t, err)
			}
			others := boundaryKeysTexts(t, s, otherBoundaryKeys)
			require.Len(t, others, 6)

			next := []graph.ContractBoundaryReceipt{boundaryKeysReceipt("after", boundaryKeysVersion, test.nextLookup, test.nextProduced)}
			require.NoError(t, s.SetContractBoundaryReceiptsContext(ctx, next))
			require.ElementsMatch(t, test.staged, boundaryKeysTexts(t, s, `SELECT entry FROM boundary_key_log`), "rows touched by staging")
			_, err := s.writerDB.ExecContext(ctx, `DELETE FROM boundary_key_log`)
			require.NoError(t, err)
			require.NoError(t, s.AcceptContractBoundaryReceiptsContext(ctx, next))
			require.ElementsMatch(t, test.accepted, boundaryKeysTexts(t, s, `SELECT entry FROM boundary_key_log`), "rows touched by acceptance")

			var want []string
			for _, key := range test.nextLookup {
				want = append(want, "lookup "+key)
			}
			for _, key := range test.nextProduced {
				want = append(want, "produced "+key)
			}
			require.ElementsMatch(t, want, boundaryKeysTexts(t, s, savedBoundaryKeys))
			require.ElementsMatch(t, others, boundaryKeysTexts(t, s, otherBoundaryKeys))
			row, known, err := s.ContractBoundaryReceiptContext(ctx, "repo", "", "repo/saved.go")
			require.NoError(t, err)
			require.True(t, known)
			require.True(t, row.Accepted)
			require.Nil(t, row.Previous)
			require.Equal(t, next[0].Fingerprint, row.Fingerprint)
			require.Equal(t, next[0].Payload, row.Payload)
		})
	}
}

// An acceptance that never commits leaves the pending receipt with the keys of
// both states, and the next try ends with exactly the new ones.
func TestContractBoundaryReceiptAcceptanceIsOneTransaction(t *testing.T) {
	s := openCatalogStore(t)
	ctx := t.Context()
	before := []graph.ContractBoundaryReceipt{boundaryKeysReceipt("before", boundaryKeysVersion, []string{"a", "b"}, []string{"p"})}
	require.NoError(t, s.SetContractBoundaryReceiptsContext(ctx, before))
	require.NoError(t, s.AcceptContractBoundaryReceiptsContext(ctx, before))
	next := []graph.ContractBoundaryReceipt{boundaryKeysReceipt("after", boundaryKeysVersion, []string{"a", "c"}, []string{"p"})}
	require.NoError(t, s.SetContractBoundaryReceiptsContext(ctx, next))

	pending := []string{"lookup a", "lookup b", "lookup c", "produced p"}
	require.ElementsMatch(t, pending, boundaryKeysTexts(t, s, savedBoundaryKeys))
	errStopped := errors.New("stopped before the commit")
	err := s.contractBoundaryTx(ctx, func(tx *sql.Tx) error {
		if err := s.acceptContractBoundaryReceiptsTx(ctx, tx, next); err != nil {
			return err
		}
		var left int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (`+savedBoundaryKeys+`)`).Scan(&left); err != nil {
			return err
		}
		require.Equal(t, 3, left, "the removed key goes in the same transaction")
		return errStopped
	})
	require.ErrorIs(t, err, errStopped)
	require.ElementsMatch(t, pending, boundaryKeysTexts(t, s, savedBoundaryKeys))
	row, _, err := s.ContractBoundaryReceiptContext(ctx, "repo", "", "repo/saved.go")
	require.NoError(t, err)
	require.False(t, row.Accepted)
	require.NotNil(t, row.Previous)
	require.Equal(t, before[0].Fingerprint, row.Previous.Fingerprint)

	require.NoError(t, s.AcceptContractBoundaryReceiptsContext(ctx, next))
	require.ElementsMatch(t, []string{"lookup a", "lookup c", "produced p"}, boundaryKeysTexts(t, s, savedBoundaryKeys))
}
