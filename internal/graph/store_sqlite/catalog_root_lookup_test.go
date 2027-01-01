package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"modernc.org/sqlite"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

// The order of checkouts_by_root_folded in released databases, written out here
// so that a change of the product's rule cannot change it too.
const releasedFoldedOrder = "gortex_test_released_folded"

func init() {
	key := func(p string) string { return strings.ToLower(pathkey.Normalize(filepath.Clean(p))) }
	sqlite.MustRegisterCollationUtf8(releasedFoldedOrder, func(a, b string) int {
		return strings.Compare(key(a), key(b))
	})
}

func seedRootLookupCheckout(t *testing.T, store *Store, family, id, root string) {
	t.Helper()
	seedFamilyAndCheckout(t, store.Catalog(), family, id, "inc-"+id)
	row, found, err := store.Catalog().GetCheckout(t.Context(), id)
	if err != nil || !found {
		t.Fatalf("get seeded checkout: found=%v error=%v", found, err)
	}
	row.RootPath, row.GitDir = root, filepath.Join(root, ".git")
	if err := store.Catalog().UpsertCheckout(t.Context(), row); err != nil {
		t.Fatal(err)
	}
}

func TestCheckoutRootLookupNeverFetchesUnrelatedFamilies(t *testing.T) {
	s := openCatalogStore(t)
	root := filepath.Join(t.TempDir(), "repo")
	seedRootLookupCheckout(t, s, "focus-family", "focus", root)
	for pass := range 2 {
		got, err := s.Catalog().CheckoutsByRootPaths(t.Context(), []string{filepath.Join(root, "pkg"), root})
		if err != nil || len(got) != 1 || got[0].CheckoutID != "focus" {
			t.Fatalf("pass %d: rows=%v error=%v", pass, got, err)
		}
		if pass == 0 {
			for i := range 32 {
				id := fmt.Sprintf("unrelated-%02d", i)
				seedRootLookupCheckout(t, s, "family-"+id, id, filepath.Join(t.TempDir(), id))
			}
		}
	}
}

func TestCheckoutRootLookupFixedCollationsAndConnections(t *testing.T) {
	s := openCatalogStore(t)
	root := filepath.Join(t.TempDir(), "Caf\u00e9")
	seedRootLookupCheckout(t, s, "unicode-family", "unicode", root)
	before := pathkey.CaseInsensitivePaths
	t.Cleanup(func() { pathkey.CaseInsensitivePaths = before })
	for _, folded := range []bool{false, true, false} {
		pathkey.CaseInsensitivePaths = folded
		// NFC equivalence applies in both modes; case equivalence only in
		// the fixed folded index, even after changing the host policy.
		for _, spelling := range []string{strings.ReplaceAll(root, "\u00e9", "e\u0301"), strings.ToLower(root)} {
			got, err := s.Catalog().CheckoutsByRootPaths(t.Context(), []string{spelling})
			want := 1
			if spelling == strings.ToLower(root) && !folded {
				want = 0
			}
			if err != nil || len(got) != want {
				t.Fatalf("folded=%v spelling=%q: rows=%d want=%d error=%v", folded, spelling, len(got), want, err)
			}
		}
	}
	// Hold one physical connection so the second assertion opens another.
	s.db.SetMaxOpenConns(2)
	first, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for _, conn := range []*sql.Conn{first, second} {
		var equal bool
		if err := conn.QueryRowContext(t.Context(), "SELECT ? COLLATE gortex_path_folded = ?", root, strings.ToLower(root)).Scan(&equal); err != nil || !equal {
			t.Fatalf("physical connection collation: equal=%v error=%v", equal, err)
		}
	}
}

func TestCheckoutRootLookupIndexPlanAndCancellation(t *testing.T) {
	s := openCatalogStore(t)
	for _, folded := range []bool{false, true} {
		rows, err := s.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+checkoutRootsQuery(2, folded), "/a", "/a/b")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(plan, "\n")
		if !strings.Contains(joined, "SEARCH checkouts USING INDEX checkouts_by_root_") || strings.Contains(joined, "SCAN checkouts") {
			t.Fatalf("root lookup is not an indexed seek: %s", joined)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Catalog().CheckoutsByRootPaths(ctx, []string{"/a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled lookup error=%v", err)
	}
}

func TestCheckoutRootLookupMigrationPreservesAnalysisAndReopens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "root-lookup.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddBatchChecked([]*graph.Node{{ID: "keep-node", Kind: graph.KindFunction}}, nil); err != nil {
		t.Fatal(err)
	}
	active := buildMinimalAnalysisGeneration(t, s, "keep", 0, true)
	seedRootLookupCheckout(t, s, "kept-family", "kept", "/kept")
	if _, err := s.writerDB.Exec("DROP INDEX checkouts_by_root_exact; DROP INDEX checkouts_by_root_folded; PRAGMA user_version=43"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var got int64
		if err := s.db.QueryRow("SELECT generation_id FROM analysis_active_generation WHERE view_gen=0 AND slot=1").Scan(&got); err != nil || got != active {
			t.Fatalf("active analysis changed: got=%d want=%d error=%v", got, active, err)
		}
		rows, err := s.Catalog().CheckoutsByRootPaths(t.Context(), []string{"/kept"})
		if err != nil || len(rows) != 1 || rows[0].CheckoutID != "kept" {
			t.Fatalf("reopened lookup=%v error=%v", rows, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A database from a release holds the folded index in its order. Accented
// directories sort differently under wider folding, and SQLite then misses
// rows and reports the index as corrupt.
func TestCheckoutRootLookupReadsIndexOfReleasedDatabase(t *testing.T) {
	before := pathkey.CaseInsensitivePaths
	pathkey.CaseInsensitivePaths = true
	t.Cleanup(func() { pathkey.CaseInsensitivePaths = before })

	path := filepath.Join(t.TempDir(), "released.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Each root with its other accent spelling and another case.
	roots := [][2]string{
		{"/u/me/D\u00e9veloppement/a", "/u/me/de\u0301veloppement/A"},
		{"/u/me/De\u0301pot/b", "/u/me/d\u00e9pot/B"},
		{"/u/me/Desktop/c", "/u/me/desktop/C"},
		{"/u/me/Documents/d", "/u/me/documents/D"},
		{"/u/me/dev/e", "/u/me/Dev/E"},
		{"/u/me/Downloads/f", "/u/me/downloads/F"},
	}
	for i, root := range roots {
		seedRootLookupCheckout(t, s, fmt.Sprintf("family-%d", i), fmt.Sprintf("checkout-%d", i), root[0])
	}
	if _, err := s.writerDB.Exec(`
DROP INDEX checkouts_by_root_folded;
CREATE INDEX checkouts_by_root_folded ON checkouts(root_path COLLATE ` + releasedFoldedOrder + `);
PRAGMA writable_schema = ON;
UPDATE sqlite_master SET sql = replace(sql, '` + releasedFoldedOrder + `', 'gortex_path_folded')
 WHERE name = 'checkouts_by_root_folded';
PRAGMA writable_schema = OFF`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var ddl string
	if err := s.db.QueryRow("SELECT sql FROM sqlite_master WHERE name = 'checkouts_by_root_folded'").Scan(&ddl); err != nil || !strings.Contains(ddl, "COLLATE gortex_path_folded") {
		t.Fatalf("reopened index=%q error=%v", ddl, err)
	}
	integrity := func(when string) {
		t.Helper()
		var got string
		if err := s.writerDB.QueryRow("PRAGMA integrity_check").Scan(&got); err != nil || got != "ok" {
			t.Errorf("integrity %s: %q error=%v", when, got, err)
		}
	}
	integrity("after reopening")
	for i, root := range roots {
		for _, spelling := range root {
			got, err := s.Catalog().CheckoutsByRootPaths(t.Context(), []string{spelling})
			if err != nil || len(got) != 1 || got[0].CheckoutID != fmt.Sprintf("checkout-%d", i) {
				t.Errorf("lookup %q: rows=%v error=%v", spelling, got, err)
			}
		}
	}
	for i, root := range roots {
		if err := s.Catalog().DeleteCheckout(t.Context(), fmt.Sprintf("checkout-%d", i)); err != nil {
			t.Errorf("delete %q: %v", root[0], err)
		}
	}
	integrity("after deleting")
}
