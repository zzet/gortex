package store_sqlite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestCloneCorpusInitializationPersistsEmptyReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.sqlite")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}

	initialized, err := store.CloneCorpusInitialized("repo")
	if err != nil {
		t.Fatal(err)
	}
	if initialized {
		t.Fatal("fresh repository unexpectedly initialized")
	}
	if err := store.ReplaceCloneCorpus("repo", nil); err != nil {
		t.Fatal(err)
	}
	initialized, err = store.CloneCorpusInitialized("repo")
	if err != nil {
		t.Fatal(err)
	}
	if !initialized {
		t.Fatal("empty replacement did not mark clone corpus initialized")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	initialized, err = store.CloneCorpusInitialized("repo")
	if err != nil {
		t.Fatal(err)
	}
	if !initialized {
		t.Fatal("clone corpus initialization marker did not survive reopen")
	}
	page, err := store.CloneCorpusPage("repo", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 0 {
		t.Fatalf("empty replacement page has %d rows, want 0", len(page))
	}
}

// ResetCloneCorpus clears one repository's rows, node signatures and
// initialization marker in one transaction: a failure part-way leaves all of
// them in place, and other repositories are never touched.
func TestResetCloneCorpusIsAtomic(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "marker_delete_failure"
		}
		t.Run(name, func(t *testing.T) {
			store, err := Open(filepath.Join(t.TempDir(), "clone.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			for _, prefix := range []string{"repo", "other"} {
				id := prefix + "/main.go::F"
				store.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, RepoPrefix: prefix})
				require.NoError(t, store.ReplaceCloneCorpus(prefix, []graph.CloneCorpusRow{{
					NodeID: id, Shingles: []uint64{1, 2}, Signature: "sig", Finalized: true,
				}}))
			}
			if fail {
				_, err := store.writerDB.Exec(`CREATE TRIGGER fail_clone_marker_delete
BEFORE DELETE ON clone_corpus_state BEGIN SELECT RAISE(ABORT, 'injected marker delete failure'); END`)
				require.NoError(t, err)
			}

			err = store.ResetCloneCorpus("repo")
			if fail {
				require.ErrorContains(t, err, "injected marker delete failure")
			} else {
				require.NoError(t, err)
			}
			for _, prefix := range []string{"repo", "other"} {
				wantPreserved := fail || prefix == "other"
				initialized, err := store.CloneCorpusInitialized(prefix)
				require.NoError(t, err)
				require.Equal(t, wantPreserved, initialized, prefix)
				rows, err := store.CloneCorpusPage(prefix, "", 10)
				require.NoError(t, err)
				node := store.GetNode(prefix + "/main.go::F")
				require.NotNil(t, node)
				if wantPreserved {
					require.Len(t, rows, 1)
					require.Equal(t, []uint64{1, 2}, rows[0].Shingles)
					require.Equal(t, "sig", node.Meta["clone_sig"])
				} else {
					require.Empty(t, rows)
					require.Empty(t, node.Meta["clone_sig"])
				}
			}
		})
	}
}
