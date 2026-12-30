package store_sqlite

import (
	"database/sql/driver"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func captureInitialWitness(t *testing.T, s *Store, repo string) *PayloadInputWitness {
	t.Helper()
	w, err := s.CaptureInitialCopyWitness(t.Context(), repo)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.ReleaseInitialCopyWitness(s)) })
	return w
}

func checkInitialWitnessStep(t *testing.T, s *Store, w *PayloadInputWitness) error {
	t.Helper()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.beginWriteContext(t.Context())
	require.NoError(t, err)
	defer tx.Rollback()
	return w.validateInitialCopyTx(t.Context(), tx)
}

func TestInitialCopyWitnessRollbackRevertAndOverlappingCaptures(t *testing.T) {
	s := openPayloadStore(t)
	const repo = "tools'_%/db"
	require.NoError(t, s.SetFileMtime(repo, "a", 1))
	first := captureInitialWitness(t, s, repo)
	second := captureInitialWitness(t, s, repo)
	other := captureInitialWitness(t, s, "other")
	tx, err := s.writerDB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.Exec(`DELETE FROM file_mtimes WHERE repo_prefix=?`, repo)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	require.NoError(t, checkInitialWitnessStep(t, s, first))
	require.NoError(t, s.SetFileMtime(repo, "a", 2))
	require.NoError(t, s.SetFileMtime(repo, "a", 1))
	fresh := captureInitialWitness(t, s, repo)
	require.ErrorIs(t, checkInitialWitnessStep(t, s, first), ErrPayloadInputChanged)
	require.NoError(t, first.ReleaseInitialCopyWitness(s))
	require.NoError(t, first.ReleaseInitialCopyWitness(s))
	require.ErrorIs(t, checkInitialWitnessStep(t, s, second), ErrPayloadInputChanged)
	require.NoError(t, checkInitialWitnessStep(t, s, fresh))
	require.NoError(t, checkInitialWitnessStep(t, s, other))
	require.NoError(t, fresh.ReleaseInitialCopyWitness(s))
	require.ErrorIs(t, checkInitialWitnessStep(t, s, fresh), ErrPayloadInputChanged)
	require.NoError(t, second.ReleaseInitialCopyWitness(s))
	require.NoError(t, other.ReleaseInitialCopyWitness(s))
	var left int
	require.NoError(t, s.writerDB.QueryRow(`SELECT count(*) FROM temp.sqlite_schema WHERE name GLOB 'gortex_initial_copy_*'`).Scan(&left))
	require.Zero(t, left, "the last release must remove writer overhead")
}

func TestInitialCopyWitnessContentBodyChange(t *testing.T) {
	s := openPayloadStore(t)
	const repo = "repo"
	item := graph.ContentFTSItem{NodeID: "repo/doc.md::section", FilePath: "repo/doc.md", Ordinal: 1, Body: "before"}
	files := func(item graph.ContentFTSItem) []graph.ContentFTSFileReplacement {
		return []graph.ContentFTSFileReplacement{{FilePath: item.FilePath, Items: []graph.ContentFTSItem{item}}}
	}
	require.NoError(t, s.ReconcileContentFTSFiles(repo, files(item)))
	doc := func() (int64, string) {
		var id int64
		var body string
		require.NoError(t, s.db.QueryRow(`SELECT m.fts_rowid,f.body FROM content_fts_rowid m
 JOIN content_fts f ON f.rowid=m.fts_rowid WHERE m.view_gen=0 AND m.repo_prefix=?`, repo).Scan(&id, &body))
		return id, body
	}
	id, body := doc()
	require.Equal(t, "before", body)
	w := captureInitialWitness(t, s, repo)
	foreign := captureInitialWitness(t, s, "other")
	require.NoError(t, s.ReconcileContentFTSFiles(repo, files(item)))
	require.NoError(t, checkInitialWitnessStep(t, s, w), "identical body")
	item.Body = "after"
	func() {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		tx, err := s.beginWrite()
		require.NoError(t, err)
		defer tx.Rollback()
		added, err := s.reconcileContentFileGroupTx(tx, repo, `["repo/doc.md"]`, []graph.ContentFTSItem{item})
		require.NoError(t, err)
		require.Empty(t, added)
		require.ErrorIs(t, w.validateInitialCopyTx(t.Context(), tx), ErrPayloadInputChanged)
		require.NoError(t, tx.Rollback())
	}()
	require.NoError(t, checkInitialWitnessStep(t, s, w), "rolled back body")
	require.NoError(t, s.ReconcileContentFTSFiles(repo, files(item)))
	after, body := doc()
	require.Equal(t, id, after)
	require.Equal(t, "after", body)
	require.ErrorIs(t, checkInitialWitnessStep(t, s, w), ErrPayloadInputChanged)
	require.NoError(t, checkInitialWitnessStep(t, s, foreign))
}

func TestInitialCopyWitnessGraphScope(t *testing.T) {
	s := openPayloadStore(t)
	seedPayloadBase(t, s)
	require.NoError(t, s.AddBatchChecked([]*graph.Node{
		{ID: "owned-file", Kind: graph.KindFile, Name: "file", FilePath: "owned-file", RepoPrefix: payloadRepo},
		{ID: "other-file", Kind: graph.KindFile, Name: "file", FilePath: "other-file", RepoPrefix: "other"},
		{ID: "dep::lib::Fn", Kind: graph.KindFunction, Name: "Fn", FilePath: "lib.go"},
	}, []*graph.Edge{
		{From: "other-file", To: payloadKept, Kind: graph.EdgeCalls, FilePath: "owned-file", Line: 11},
		{From: "repo/unresolved::missing", To: payloadKept, Kind: graph.EdgeCalls, FilePath: "other-file", Line: 12},
		{From: "repo/extends", To: payloadKept, Kind: graph.EdgeCalls, FilePath: "owned-file", Line: 13},
		{From: "repo/absent", To: payloadKept, Kind: graph.EdgeCalls, FilePath: "other-file", Line: 14},
		{From: "dep::lib::Fn", To: payloadKept, Kind: graph.EdgeCalls, FilePath: "owned-file", Line: 15},
		{From: "dep::lib::Fn", To: payloadKept, Kind: graph.EdgeCalls, FilePath: "other-file", Line: 16},
		{From: "dep::lib::Fn", To: payloadKept, Kind: graph.EdgeCalls, FilePath: "lib.go", Line: 17},
	}))
	for _, tc := range []struct {
		name    string
		line    int
		changed bool
	}{
		{"owned source", 7, true}, {"foreign source in owned file", 11, false},
		{"unresolved", 12, true}, {"sourceless in owned file", 13, true}, {"sourceless elsewhere", 14, false},
		{"shared in owned file", 15, true}, {"shared elsewhere", 16, false}, {"shared dependency", 17, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := captureInitialWitness(t, s, payloadRepo)
			r, err := s.writerDB.Exec(`UPDATE edges SET confidence=0.25 WHERE view_gen=0 AND line=?`, tc.line)
			require.NoError(t, err)
			n, err := r.RowsAffected()
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
			err = checkInitialWitnessStep(t, s, w)
			if tc.changed {
				require.ErrorIs(t, err, ErrPayloadInputChanged)
			} else {
				require.NoError(t, err)
			}
		})
	}
	w := captureInitialWitness(t, s, payloadRepo)
	_, err := s.writerDB.Exec(`INSERT INTO nodes (id, kind, name, file_path, repo_prefix) VALUES ('repo/extends','type','T','other-file','other')`)
	require.NoError(t, err)
	require.ErrorIs(t, checkInitialWitnessStep(t, s, w), ErrPayloadInputChanged, "a foreign node suppressed a copied sourceless link")
}

func TestInitialCopyWitnessSharedReachability(t *testing.T) {
	s := openPayloadStore(t)
	seedPayloadBase(t, s)
	nodes := []*graph.Node{
		{ID: "dep", Name: "dep", Kind: graph.KindFunction},
		{ID: "module", Name: "module", Kind: graph.KindModule},
		{ID: "other", Name: "other", Kind: graph.KindFunction, RepoPrefix: "foreign"},
		{ID: "unrelated", Name: "unrelated", Kind: graph.KindFunction},
	}
	links := []*graph.Edge{
		{From: payloadKept, To: "dep", Kind: graph.EdgeCalls, FilePath: payloadKeptFile},
		{From: "dep", To: "module", Kind: graph.EdgeMemberOf},
		{From: "module", To: "dep", Kind: graph.EdgeReferences},
		{From: "module", To: "late", Kind: graph.EdgeReferences},
		{From: "other", To: "unrelated", Kind: graph.EdgeCalls},
		{From: "unrelated", To: "unrelated", Kind: graph.EdgeReferences},
	}
	require.NoError(t, s.AddBatchChecked(nodes, links))
	w := captureInitialWitness(t, s, payloadRepo)
	foreign := captureInitialWitness(t, s, "foreign")
	require.NoError(t, s.AddBatchChecked(nodes, links))
	require.NoError(t, checkInitialWitnessStep(t, s, w), "unchanged upserts and ignored edges")
	require.NoError(t, checkInitialWitnessStep(t, s, foreign))
	_, err := s.writerDB.Exec(`UPDATE nodes SET name='changed' WHERE id='unrelated'`)
	require.NoError(t, err)
	require.NoError(t, checkInitialWitnessStep(t, s, w), "a foreign cycle has no path from this repository")
	require.ErrorIs(t, checkInitialWitnessStep(t, s, foreign), ErrPayloadInputChanged)

	// No destination page exists yet. The incoming path is already part
	// of the watched graph, even if its final target is missing.
	for _, tc := range []struct{ name, mutation string }{
		{"late target", `INSERT INTO nodes (id,kind,name,file_path) VALUES ('late','function','Late','')`},
		{"transitive revert", `UPDATE nodes SET name='changed' WHERE id='module'; UPDATE nodes SET name='module' WHERE id='module'`},
		{"transitive link", `DELETE FROM edges WHERE to_key=(SELECT key FROM symbol_ids WHERE text='late')`},
		{"displaced shared owner", `INSERT OR REPLACE INTO nodes (id,kind,name,file_path,repo_prefix) VALUES ('module','module','module','','foreign')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := captureInitialWitness(t, s, payloadRepo)
			_, err := s.writerDB.Exec(tc.mutation)
			require.NoError(t, err)
			require.ErrorIs(t, checkInitialWitnessStep(t, s, before), ErrPayloadInputChanged)
		})
	}
}

func TestInitialCopyWitnessOwnershipMoves(t *testing.T) {
	s := openPayloadStore(t)
	seedPayloadBase(t, s)
	require.NoError(t, s.AddBatchChecked([]*graph.Node{{ID: "alien", Name: "alien", Kind: graph.KindFunction, RepoPrefix: "other"}},
		[]*graph.Edge{{From: "alien", To: payloadKept, Kind: graph.EdgeCalls, Line: 10}}))
	for _, tc := range []struct{ name, mutation string }{
		{"edge", `UPDATE edges SET from_key=(SELECT key FROM symbol_ids WHERE text='alien') WHERE line=7`},
		{"replaced FTS owner", `INSERT OR REPLACE INTO symbol_fts_rowid (view_gen, node_id, repo_prefix, fts_rowid)
			SELECT view_gen, node_id, 'other', fts_rowid FROM symbol_fts_rowid WHERE repo_prefix='repo'`},
		{"node", `UPDATE nodes SET repo_prefix='other' WHERE repo_prefix='repo'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := captureInitialWitness(t, s, payloadRepo)
			after := captureInitialWitness(t, s, "other")
			_, err := s.writerDB.Exec(tc.mutation)
			require.NoError(t, err)
			require.ErrorIs(t, checkInitialWitnessStep(t, s, before), ErrPayloadInputChanged)
			require.ErrorIs(t, checkInitialWitnessStep(t, s, after), ErrPayloadInputChanged)
		})
	}
}

func TestInitialCopyWitnessDisplacedOwner(t *testing.T) {
	for _, mutation := range []string{
		`INSERT OR REPLACE INTO nodes (id,kind,name,file_path,repo_prefix)
		 SELECT id,kind,name,file_path,'other' FROM nodes WHERE repo_prefix='repo'`,
		`INSERT OR REPLACE INTO edges (id,from_key,to_key,kind,file_key,line)
		 SELECT id,(SELECT key FROM symbol_ids WHERE text='foreign'),to_key,kind,file_key,line FROM edges WHERE line=7`,
	} {
		s := openPayloadStore(t)
		seedPayloadBase(t, s)
		require.NoError(t, s.AddBatchChecked([]*graph.Node{{ID: "foreign", Name: "foreign", Kind: graph.KindFunction, RepoPrefix: "other"}},
			[]*graph.Edge{{From: "foreign", To: payloadKept, Kind: graph.EdgeCalls, Line: 10}}))
		w := captureInitialWitness(t, s, payloadRepo)
		_, err := s.writerDB.Exec(mutation)
		require.NoError(t, err)
		require.ErrorIs(t, checkInitialWitnessStep(t, s, w), ErrPayloadInputChanged)
	}
}

func TestInitialCopyWitnessPinnedWriterAndPositiveGenerations(t *testing.T) {
	s, handle, id := reparseWindowFixture(t)
	opened, err := s.BeginGenerationBulkLoad(id)
	require.NoError(t, err)
	require.True(t, opened)
	t.Cleanup(func() { require.NoError(t, handle.EndGenerationBulkLoadFor(id)) })
	w := captureInitialWitness(t, s, payloadRepo)
	content := []graph.ContentFTSItem{{NodeID: "section", FilePath: "a.md", Body: "text"}}
	require.NoError(t, handle.AppendContent(payloadRepo, content))
	require.NoError(t, s.AtGeneration(id+1).SetFileMtime(payloadRepo, "a", 1))
	require.NoError(t, s.AppendContent("other", content))
	require.NoError(t, checkInitialWitnessStep(t, s, w))
	require.NoError(t, s.AppendContent(payloadRepo, content))
	require.ErrorIs(t, checkInitialWitnessStep(t, s, w), ErrPayloadInputChanged)
}

func TestInitialCopyWitnessLostOrDifferentWriter(t *testing.T) {
	s := openPayloadStore(t)
	other := openPayloadStore(t)
	w := captureInitialWitness(t, s, payloadRepo)
	foreign := captureInitialWitness(t, other, payloadRepo)
	require.ErrorIs(t, checkInitialWitnessStep(t, other, w), ErrPayloadInputChanged)
	require.ErrorIs(t, w.ReleaseInitialCopyWitness(other), ErrPayloadInputChanged)
	require.NoError(t, checkInitialWitnessStep(t, other, foreign))
	conn, err := s.writerDB.Conn(t.Context())
	require.NoError(t, err)
	require.ErrorIs(t, conn.Raw(func(any) error { return driver.ErrBadConn }), driver.ErrBadConn)
	require.ErrorIs(t, checkInitialWitnessStep(t, s, w), ErrPayloadInputChanged)
	fresh := captureInitialWitness(t, s, payloadRepo)
	require.ErrorIs(t, checkInitialWitnessStep(t, s, w), ErrPayloadInputChanged)
	require.NoError(t, w.ReleaseInitialCopyWitness(s))
	require.NoError(t, checkInitialWitnessStep(t, s, fresh))
	alternate, err := openSQLiteStoreDB(sqliteWriterDSN(s.dbPath))
	require.NoError(t, err)
	defer alternate.Close()
	_, err = alternate.Exec(`INSERT INTO file_mtimes (view_gen, repo_prefix, file_path, mtime_ns) VALUES (0,'repo','a',1)`)
	require.NoError(t, err)
	require.ErrorIs(t, checkInitialWitnessStep(t, s, fresh), ErrPayloadInputChanged)
}
