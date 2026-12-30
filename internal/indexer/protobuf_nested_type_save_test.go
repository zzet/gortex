//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func protobufGraphRows(g graph.Store) []string {
	var rows []string
	for _, n := range g.AllNodes() {
		rows = append(rows, fmt.Sprintf("node %s %s %s %d-%d %v", n.ID, n.Kind, n.Name, n.StartLine, n.EndLine, n.Meta["type_flavor"]))
	}
	for _, e := range g.AllEdges() {
		rows = append(rows, fmt.Sprintf("edge %s %s %s %s:%d", e.From, e.Kind, e.To, e.FilePath, e.Line))
	}
	sort.Strings(rows)
	return rows
}

func protobufFreshRows(t *testing.T, content string) []string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "api.proto"), content)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return protobufGraphRows(store)
}

func TestIncrementalSaveKeepsRepeatedProtobufNestedTypes(t *testing.T) {
	const header = "syntax = \"proto3\";\n\n"
	const nested = "  message Inner {\n    enum Kind {\n      NONE = 0;\n    }\n    string id = 1;\n  }\n"
	const once = header + "message First {\n" + nested + "}\n\nmessage Second {\n}\n"
	const twice = header + "message First {\n" + nested + "}\n\nmessage Second {\n" + nested + "}\n"
	const second = header + "message First {\n}\n\nmessage Second {\n" + nested + "}\n"

	dir := t.TempDir()
	path := filepath.Join(dir, "api.proto")
	writeFile(t, path, once)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	nestedTypes := func() []string {
		var ids []string
		for _, n := range store.AllNodes() {
			if n.Kind == graph.KindType && strings.HasSuffix(n.Name, ".Inner") {
				ids = append(ids, n.ID)
			}
		}
		sort.Strings(ids)
		return ids
	}
	require.Equal(t, []string{"api.proto::First.Inner"}, nestedTypes())
	require.Equal(t, protobufFreshRows(t, once), protobufGraphRows(store))

	for _, step := range []struct {
		name, content string
		types         []string
	}{
		{"second type added", twice, []string{"api.proto::First.Inner", "api.proto::Second.Inner"}},
		{"first type removed", second, []string{"api.proto::Second.Inner"}},
	} {
		writeFile(t, path, step.content)
		_, err = idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		require.Equal(t, step.types, nestedTypes(), step.name)
		require.Equal(t, protobufFreshRows(t, step.content), protobufGraphRows(store), step.name)
	}
}

func TestProtobufUpgradeReadsUnchangedProtoFilesAgain(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
	for _, name := range []string{"api.proto", "sub/types.proto"} {
		writeFile(t, filepath.Join(dir, name), "syntax = \"proto3\";\n\nmessage Outer {\n  message Inner {}\n}\n")
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	state, found, err := store.GetRepoIndexState("")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, nil, "protobuf")
	require.NoError(t, store.SetRepoIndexState(state))

	res, err := idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Equal(t, 2, res.StaleFileCount)

	res, err = idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Zero(t, res.StaleFileCount)
}

func TestNestedProtobufTypesLeaveTopLevelNamesAlone(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.proto"), `syntax = "proto3";

message GetReq { string id = 1; }
message Status { string text = 1; }

message Foo {
  message GetReq { int32 page = 1; }
  enum Status { OFF = 0; }
  message Reply { string body = 1; }
}

service Svc {
  rpc Get(GetReq) returns (Status);
  rpc List(GetReq) returns (Foo.Reply);
}
`)
	idx, _ := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	types := map[string][]any{}
	for _, c := range idx.ContractRegistry().All() {
		types[c.ID] = []any{c.Meta["request_type"], c.Meta["response_type"]}
	}
	require.Equal(t, map[string][]any{
		"grpc::Svc::Get":  {"a.proto::GetReq", "a.proto::Status"},
		"grpc::Svc::List": {"a.proto::GetReq", "a.proto::Foo.Reply"},
	}, types)
}
