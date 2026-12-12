package store_sqlite

import (
	"fmt"
	"os"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// RepoIndexStateBaseViewGen is the view generation ReadRepoIndexStates reads,
// and the only one it will ever read: the base corpus a plain index writes.
//
// It is exported so the callers that PRESENT these rows — `gortex repos` is the
// one in tree — can declare the scope of what they show from the same constant
// the query is built with, instead of restating "base only" in prose that can
// drift away from the predicate. A daemon serving routed worktree views holds
// derived generations beside these rows; nothing here reads them, so nothing
// that renders them may imply it did.
const RepoIndexStateBaseViewGen = 0

// ReadRepoIndexStates opens the SQLite store at path read-only and returns
// every repo_index_state freshness row keyed by repo_prefix.
//
// The rows are BASE-ONLY by construction — see RepoIndexStateBaseViewGen and
// the query below.
//
// It is a deliberately lightweight side door for read-only callers (notably
// `gortex repos`) that must inspect index freshness WITHOUT going through
// Open — which runs schema migrations, alters columns, starts a checkpoint
// goroutine, and (on a version mismatch) can refuse to open or rebuild the
// file. None of that is appropriate for a status command that may run while
// a daemon holds the same store open.
//
// The connection is query-only and inherits the database's existing journal
// mode, so it reads safely alongside a running daemon (WAL permits concurrent
// readers).
//
// Exactly two conditions mean "nothing recorded yet" and yield an empty map
// with a nil error: no store file at all, and a store that predates the
// repo_index_state table. Every other failure — a corrupt or truncated
// database, a permission error, a schema the query cannot run against — is
// returned. Collapsing those into an empty map made a broken store
// indistinguishable from an unindexed one, so `gortex repos` reported success
// and told the user their repos had never been indexed.
func ReadRepoIndexStates(path string) (map[string]graph.RepoIndexState, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return map[string]graph.RepoIndexState{}, nil
		}
		return nil, fmt.Errorf("stat sqlite store %q: %w", path, err)
	}

	// query_only blocks accidental writes; busy_timeout keeps a brief read
	// from erroring out if the daemon happens to hold the write lock for a
	// moment. We deliberately do NOT set journal_mode — forcing it could try
	// to switch the live database's mode; inheriting the on-disk WAL mode is
	// exactly what a concurrent reader wants.
	dsn := path + "?_pragma=busy_timeout(2000)&_pragma=query_only(1)"
	db, err := openSQLiteStoreDB(dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite store %q: %w", path, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	// The base generation is spelled out rather than inherited from a Store
	// handle: this door never opens one, and every caller of it wants the base
	// corpus a plain index writes, not whatever derived view a daemon happens
	// to be serving. It is bound from RepoIndexStateBaseViewGen so a caller
	// that declares the scope of these rows and this predicate cannot drift
	// apart. A store that predates the column holds only base rows, so the
	// fallback below reads exactly the same set.
	rows, err := db.Query(`
SELECT repo_prefix, indexed_sha, dirty, indexed_at, workspace_fp, node_count, edge_count, extractor_versions
  FROM repo_index_state WHERE view_gen = ?`, RepoIndexStateBaseViewGen)
	if err != nil && isMissingColumnErr(err, "view_gen") {
		rows, err = db.Query(`
SELECT repo_prefix, indexed_sha, dirty, indexed_at, workspace_fp, node_count, edge_count, extractor_versions
  FROM repo_index_state`)
	}
	if err != nil {
		// A store written before the repo_index_state table existed has
		// nothing recorded yet. Anything else — most importantly a file that
		// is not a database — is a real failure the caller must see.
		if isMissingTableErr(err) {
			return map[string]graph.RepoIndexState{}, nil
		}
		return nil, fmt.Errorf("read repo_index_state from %q: %w", path, err)
	}
	defer rows.Close()

	out := map[string]graph.RepoIndexState{}
	for rows.Next() {
		var st graph.RepoIndexState
		var dirty int
		if err := rows.Scan(&st.RepoPrefix, &st.IndexedSHA, &dirty, &st.IndexedAt,
			&st.WorkspaceFP, &st.NodeCount, &st.EdgeCount, &st.ExtractorVersions); err != nil {
			return nil, fmt.Errorf("scan repo_index_state: %w", err)
		}
		st.Dirty = dirty != 0
		out[st.RepoPrefix] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repo_index_state: %w", err)
	}
	return out, nil
}

// isMissingTableErr reports whether err is SQLite refusing a query because the
// table does not exist. String-matched because the driver reports it as a
// generic "SQL logic error" with the detail only in the message; the query
// above names exactly one table, so this cannot mistake some other absence for
// it. A corrupt file reports "file is not a database" and is deliberately not
// covered here.
func isMissingTableErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}

// isMissingColumnErr reports whether err is SQLite refusing a query because
// the named column does not exist. It exists so this door still reads a store
// stamped before the view generation column shipped: such a store carries only
// base-generation rows, so dropping the predicate reads the same set rather
// than reporting the repos as never indexed. String-matched for the same
// reason as isMissingTableErr.
func isMissingColumnErr(err error, column string) bool {
	return err != nil && strings.Contains(err.Error(), "no such column: "+column)
}

// ReadRepoWorkOutstanding opens the store at path read-only, the same way
// ReadRepoIndexStates does, and returns generation zero's work-outstanding
// records keyed by repo_prefix (the workspace record under the empty key). A
// read-only status command needs them beside the freshness rows: a repository
// whose re-track never published, or whose deferred passes never ran, still
// has a freshness row and would otherwise read as indexed.
//
// No store file and a store that predates the table both mean "nothing
// outstanding" and yield an empty map with a nil error; every other failure is
// returned.
func ReadRepoWorkOutstanding(path string) (map[string][]graph.RepoWork, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return map[string][]graph.RepoWork{}, nil
		}
		return nil, fmt.Errorf("stat sqlite store %q: %w", path, err)
	}
	dsn := path + "?_pragma=busy_timeout(2000)&_pragma=query_only(1)"
	db, err := openSQLiteStoreDB(dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite store %q: %w", path, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	rows, err := db.Query(`
SELECT repo_prefix, kind, phase, passes, started_at, attempts
  FROM repo_work_outstanding WHERE view_gen = ?`, RepoIndexStateBaseViewGen)
	if err != nil {
		if isMissingTableErr(err) {
			return map[string][]graph.RepoWork{}, nil
		}
		return nil, fmt.Errorf("read repo_work_outstanding from %q: %w", path, err)
	}
	defer rows.Close()

	out := map[string][]graph.RepoWork{}
	for rows.Next() {
		var (
			w      graph.RepoWork
			kind   string
			passes string
		)
		if err := rows.Scan(&w.RepoPrefix, &kind, &w.Phase, &passes, &w.StartedAt, &w.Attempts); err != nil {
			return nil, fmt.Errorf("scan repo_work_outstanding: %w", err)
		}
		w.Kind = graph.RepoWorkKind(kind)
		w.Passes = decodeRepoWorkPasses(passes)
		out[w.RepoPrefix] = append(out[w.RepoPrefix], w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repo_work_outstanding: %w", err)
	}
	for prefix := range out {
		sortRepoWork(out[prefix])
	}
	return out, nil
}
