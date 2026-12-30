package store_sqlite

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestInitialCopyDenseSymbolWindowsSurviveForeignInsertions(t *testing.T) {
	ctx := t.Context()
	s := openCatalogStore(t)
	const repo = "app"
	seed := func(prefix string, ids ...string) {
		t.Helper()
		var nodes []*graph.Node
		var docs []graph.SymbolFTSItem
		for _, id := range ids {
			nodes = append(nodes, &graph.Node{ID: id, Name: id, RepoPrefix: prefix, Kind: graph.KindFunction})
			docs = append(docs, graph.SymbolFTSItem{NodeID: id, Tokens: "common"})
		}
		if err := s.AddBatchChecked(nodes, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.BatchUpsertSymbolFTS(docs); err != nil {
			t.Fatal(err)
		}
	}
	wanted := []string{"a0", "a1", "a2", "a3", "z0", "z1", "z2", "z3", "z4"}
	reversed := slices.Clone(wanted)
	slices.Reverse(reversed)
	seed(repo, reversed...)
	to := reservedGeneration(t, s, "owner-stream")
	w := captureInitialWitness(t, s, repo)
	c := initialSidecarCursor{table: len(initialSidecarTables)}
	for i := 0; c.operation() == "symbol_fts"; i++ {
		if i > 16 {
			t.Fatal("symbol windows did not advance")
		}
		if c.needsSymbolWindow() {
			if err := c.loadSymbolWindow(ctx, s.db, repo, 4); err != nil {
				t.Fatal(err)
			}
		}
		if i == 0 { // Two entire foreign windows between the original owners.
			seed("foreign", "b0", "b1", "b2", "b3", "b4", "b5", "b6", "b7")
		}
		tx, err := s.writerDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.validateInitialCopyTx(ctx, tx); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		next, _, _, err := c.step(ctx, tx, to, repo, 2)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if i == 0 {
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		c = next
	}
	docs, _, err := s.SymbolFTSGenerationRows(ctx, to, "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, doc := range docs {
		ids = append(ids, doc.NodeID)
	}
	if !slices.Equal(ids, wanted) {
		t.Fatalf("copied document owners: %v, want %v", ids, wanted)
	}
	hits, err := s.AtGeneration(to).SearchSymbolsRepoScopedContext(ctx, "common", []string{repo}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 {
		t.Fatalf("search returned %d results", len(hits))
	}
	for i, h := range hits {
		if h.NodeID != wanted[i] {
			t.Fatalf("tie %d: %s, want %s", i, h.NodeID, wanted[i])
		}
	}
}

func TestInitialSidecarPagesMatchOneShot(t *testing.T) {
	ctx := t.Context()
	s := openCatalogStore(t)
	const repo = copyFixtureRepo
	seedGenerationZero(t, s, repo, 16, 32)
	seedGenerationZero(t, s, "foreign", 16, 32)
	// Exercise ties across page boundaries in secondary indexes, a composite
	// primary key and the content map. Keep an entire page of orphan symbol
	// docids: an empty projection must not truncate the source map walk.
	for _, stmt := range []string{
		`INSERT INTO constant_values(node_id, repo_prefix, file_path, value)
		 SELECT file_path, repo_prefix, 'shared.go', content_hash FROM files`,
		`INSERT INTO churn_enrichment(node_id, repo_prefix, commit_count)
		 SELECT file_path, repo_prefix, node_count FROM files`,
		`INSERT INTO clone_shingles(node_id, repo_prefix, shingles)
		 SELECT file_path, repo_prefix, x'00ff' FROM files`,
		`INSERT INTO semantic_binding_types(repo_prefix, file_path, line, name, type_name)
		 SELECT repo_prefix, 'shared.go', node_count % 3, file_path, 'int' FROM files`,
		`INSERT INTO generation_contract_boundary_keys(view_gen, key_kind, lookup_key, repo_prefix, checkout_id, file_path)
		 SELECT 0, 'type', file_path, repo_prefix, 'checkout', 'shared.go' FROM files`,
		`INSERT INTO generation_contract_work(view_gen, token, origin_generation, checkout_id, repo_prefix,
		 file_path, input_version, input_fingerprint, state, scope)
		 SELECT 0, file_path, 0, 'checkout', repo_prefix, file_path, 'v1', content_hash, 'pending', '{}' FROM files`,
	} {
		if _, err := s.writerDB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WriteDerivationStamps(ctx, map[string]int{"a": 1, "b": 2, "c": 3}); err != nil {
		t.Fatal(err)
	}
	const limit = 2
	if _, err := s.writerDB.ExecContext(ctx, `DELETE FROM symbol_fts WHERE rowid IN
		(SELECT fts_rowid FROM symbol_fts_rowid WHERE view_gen = 0 AND repo_prefix = ? ORDER BY fts_rowid LIMIT ?)`, repo, limit); err != nil {
		t.Fatal(err)
	}
	content := make([]graph.ContentFTSItem, 5)
	for i := range content {
		content[i] = graph.ContentFTSItem{NodeID: repo + "/a.go", FilePath: repo + "/a.go", Ordinal: i, Body: fmt.Sprintf("body %d", i)}
	}
	if err := s.AppendContent(repo, content); err != nil {
		t.Fatal(err)
	}

	whole := reservedGeneration(t, s, "one-shot")
	counts, err := s.CopyPayloadGeneration(ctx, 0, whole, repo)
	if err != nil {
		t.Fatal(err)
	}
	to := reservedGeneration(t, s, "paged")
	destination, err := s.AtManagedGeneration(to)
	if err != nil {
		t.Fatal(err)
	}
	step := func(c initialSidecarCursor, commit bool) (initialSidecarCursor, int64, bool) {
		t.Helper()
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		tx, err := destination.beginWriteContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		next, moved, done, err := c.step(ctx, tx, to, repo, limit)
		if err != nil {
			t.Fatalf("%s: %v", c.operation(), err)
		}
		if moved.Nodes != 0 || moved.Edges != 0 || moved.Rows > limit {
			t.Fatalf("%s page exceeded sidecar budget: %+v", c.operation(), moved)
		}
		if commit {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return next, moved.Rows, done
	}
	var cursor initialSidecarCursor
	var rows int64
	for n := 0; ; n++ {
		if n > int(counts.Rows)+len(payloadSweepTables()) {
			t.Fatalf("copy did not finish at %s", cursor.operation())
		}
		if cursor.needsSymbolWindow() {
			// Split an owner-ordered window across multiple transactions.
			// f10 sorts before f9, so the last visited owner isn't the
			// high docid that starts the next window.
			if err := cursor.loadSymbolWindow(ctx, s.db, repo, 12); err != nil {
				t.Fatal(err)
			}
		}
		if cursor.after != nil || len(cursor.docids) > 0 {
			step(cursor, false) // retry this page with the original committed key
		}
		next, moved, done := step(cursor, true)
		rows += moved
		cursor = next
		if done {
			break
		}
	}
	var wantRows int64
	for _, table := range payloadSweepTables() {
		if table == "repo_index_state" {
			if n := rawGenerationRowCount(t, s, table, to); n != 0 {
				t.Fatalf("index state copied before publication: %d rows", n)
			}
			continue
		}
		want := generationRows(t, s, table, whole, repo)
		got := generationRows(t, s, table, to, repo)
		if !slices.Equal(got, want) || rawGenerationRowCount(t, s, table, to) != int64(len(want)) {
			t.Fatalf("%s: paged rows %v, want only %v", table, got, want)
		}
		wantRows += int64(len(want))
	}
	if rows != wantRows {
		t.Fatalf("incremental sidecar count %d, want %d", rows, wantRows)
	}
	for _, m := range generationFTSDocidMaps {
		got, want := ftsDocuments(t, s, m, to, repo), ftsDocuments(t, s, m, whole, repo)
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Fatalf("%s: paged documents %v, want %v", m.fts, got, want)
		}
	}
}

// A dangling high map entry must neither get reused as the destination
// nor acquire a document when the copy fills gaps earlier in the range.
func TestGenerationCopyFTSLeavesOrphansAndBindsEachOwner(t *testing.T) {
	s := openCatalogStore(t)
	seedGenerationZero(t, s, copyFixtureRepo, 2*generationCopyFTSChunk+3, 10)
	_, err := s.writerDB.Exec(`DELETE FROM symbol_fts WHERE rowid IN (SELECT fts_rowid FROM symbol_fts_rowid
 WHERE fts_rowid%11=0 OR fts_rowid=(SELECT max(fts_rowid) FROM symbol_fts_rowid))`)
	if err != nil {
		t.Fatal(err)
	}
	m := ftsDocidMap{fts: "symbol_fts", ids: "symbol_fts_rowid"}
	want := ftsDocuments(t, s, m, 0, copyFixtureRepo)
	if len(want) <= generationCopyFTSChunk {
		t.Fatal("need multiple batches of live documents")
	}
	to := reservedGeneration(t, s, "copy-orphans")
	if _, err := s.CopyPayloadGeneration(t.Context(), 0, to, copyFixtureRepo); err != nil {
		t.Fatal(err)
	}
	for _, gen := range []int64{0, to} {
		if got := ftsDocuments(t, s, m, gen, copyFixtureRepo); !slices.Equal(got, want) {
			t.Fatalf("generation %d: document contents differ from the live source", gen)
		}
	}
	var total, bound int
	if err := s.db.QueryRow(`SELECT count(*), count(f.rowid) FROM symbol_fts_rowid m
 LEFT JOIN symbol_fts f ON f.rowid=m.fts_rowid AND f.node_id=m.node_id AND f.repo_prefix=m.repo_prefix
 WHERE m.view_gen=?`, to).Scan(&total, &bound); err != nil {
		t.Fatal(err)
	}
	if total != len(want) || bound != total {
		t.Fatalf("copied %d owners with %d matching documents, want %d", total, bound, len(want))
	}
}

func TestInitialSidecarPagesSeekWithinRepository(t *testing.T) {
	s := openCatalogStore(t)
	for _, table := range []string{"constant_values", "churn_enrichment", "generation_contract_work", "generation_contract_boundary_keys", "semantic_binding_types"} {
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		p, err := describeInitialSidecar(t.Context(), tx, table)
		_ = tx.Rollback()
		if err != nil {
			t.Fatal(err)
		}
		args := []any{1, copyFixtureRepo}
		for range p.keyCount {
			args = append(args, "key")
		}
		for _, plan := range []string{
			sqliteExplainPlan(t, s.db, p.resume, append(args, 2)...),
			sqliteExplainPlan(t, s.db, p.last, 1, copyFixtureRepo),
		} {
			if !strings.Contains(plan, "view_gen=? AND repo_prefix=?") || strings.Contains(plan, "TEMP B-TREE") {
				t.Fatalf("%s must seek the repository in page order:\n%s", table, plan)
			}
		}
	}
}
