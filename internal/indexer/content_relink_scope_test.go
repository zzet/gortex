package indexer

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type contentQueryCounter struct {
	*store_sqlite.Store
	queries []string
}

func (c *contentQueryCounter) SearchContent(query, repoPrefix string, limit int) ([]graph.ContentHit, error) {
	c.queries = append(c.queries, query)
	return c.Store.SearchContent(query, repoPrefix, limit)
}

// A save links the calls of other files again, but their declarations did not
// change, so the document relink looks up only the names of the saved file.
func TestSaveRelinksOnlyDocumentMentionsOfSavedDeclarations(t *testing.T) {
	dir := t.TempDir()
	server := filepath.Join(dir, "server.erl")
	spec := filepath.Join(dir, "spec.txt")
	writeFile(t, server, "-module(server).\n-export([serve_request/0]).\nserve_request() -> marker_before().\nmarker_before() -> ok.\n")
	writeFile(t, filepath.Join(dir, "first.erl"), "-module(first).\nfirst_caller() -> server:serve_request().\n")
	writeFile(t, filepath.Join(dir, "second.erl"), "-module(second).\nsecond_caller() -> server:serve_request().\n")
	writeFile(t, spec, "serve_request, marker_after and first_caller are described here.")

	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.linkContentToCode()
	links := func() []string {
		var to []string
		for _, e := range store.AllEdges() {
			if e.Kind == graph.EdgeMotivates {
				to = append(to, e.To)
			}
		}
		slices.Sort(to)
		return to
	}
	require.Equal(t, []string{"first.erl::first_caller", "server.erl::serve_request"}, links())

	counter := &contentQueryCounter{Store: store}
	idx.contentSink = counter
	writeFile(t, server, "-module(server).\n-export([serve_request/0]).\nserve_request() -> marker_after().\nmarker_after() -> ok.\n")
	_, err = idx.IncrementalReindexPaths(dir, []string{server})
	require.NoError(t, err)
	require.Equal(t, []string{"marker_after", "serve_request"}, counter.queries)
	require.Equal(t, []string{"first.erl::first_caller", "server.erl::marker_after", "server.erl::serve_request"}, links())

	// A saved document declares no symbol and is still read again.
	writeFile(t, spec, "Only second_caller is described here.")
	_, err = idx.IncrementalReindexPaths(dir, []string{spec})
	require.NoError(t, err)
	require.Equal(t, []string{"second.erl::second_caller"}, links())
}
