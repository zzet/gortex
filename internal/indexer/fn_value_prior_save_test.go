//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
)

// A function passed straight to a call is referenced by a promoted read, and
// SQLite then drops the registration of the same identity. A save that takes
// the function out of the call must land the registration a fresh index has.
func TestSaveKeepsFnValueRegistrationOncePassedDirectly(t *testing.T) {
	const (
		header   = "package p\n\nimport \"example.com/p/sub\"\n\nfunc Handle() {}\n\nfunc Other() { sub.Shared() }\n\n"
		direct   = header + "func Caller() {\n\tuse(Handle)\n}\n"
		assigned = header + "func Caller() {\n\tfn := Handle\n\tuse(fn)\n}\n"
		renamed  = header + "func Renamed() {\n\tfn := Handle\n\tuse(fn)\n}\n"

		sharedDirect   = header + "func Caller() {\n\tuse(sub.Shared)\n}\n"
		sharedAssigned = header + "func Caller() {\n\tfn := sub.Shared\n\tuse(fn)\n}\n"
	)
	saves := map[string]func(mi *MultiIndexer, path string) error{
		"reindex_repo": func(mi *MultiIndexer, path string) error {
			_, err := mi.IncrementalReindexRepo("repo", []string{path})
			return err
		},
		"reindex_paths": func(mi *MultiIndexer, path string) error {
			_, err := mi.GetIndexer("repo").IncrementalReindexPaths(filepath.Dir(path), []string{path})
			return err
		},
	}
	for _, tc := range []struct {
		name  string
		edits []string
	}{
		{"assigned", []string{direct, assigned, assigned + "\n// comment\n"}},
		{"assigned_in_renamed_function", []string{direct, renamed}},
		{"direct_and_back", []string{assigned, direct, assigned}},
		{"other_package", []string{sharedDirect, sharedAssigned}},
	} {
		for door, save := range saves {
			t.Run(tc.name+"/"+door, func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, "p.go")
				writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
				writeFile(t, filepath.Join(root, "use.go"), "package p\n\nfunc use(any) {}\n")
				writeFileMk(t, filepath.Join(root, "sub", "sub.go"), "package sub\n\nfunc Shared() {}\n")
				writeFile(t, path, tc.edits[0])
				mi, store := fnValueSQLiteMultiIndexer(t, root)
				for _, body := range tc.edits[1:] {
					writeFile(t, path, body)
					require.NoError(t, save(mi, path))
				}
				_, fresh := fnValueSQLiteMultiIndexer(t, root)
				want := fnValueRegistrations(t, fresh)
				require.Len(t, want, 1)
				require.Equal(t, want, fnValueRegistrations(t, store))
			})
		}
	}
}

// While the function is still passed straight to the call, a save has nothing
// to resolve for it.
func TestSaveReusesFnValueStillPassedDirectly(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "p.go")
	body := "package p\n\nfunc use(any) {}\n\nfunc Handle() {}\n\nfunc Caller() {\n\tuse(Handle)\n}\n"
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
	writeFile(t, path, body)
	mi, store := fnValueSQLiteMultiIndexer(t, root)
	usages := func() int {
		n := 0
		for _, edge := range store.GetInEdges("repo/p.go::Handle") {
			if edge.Kind == graph.EdgeReferences {
				n++
			}
		}
		return n
	}
	require.Equal(t, 1, usages())

	writeFile(t, path, "// comment\n"+body)
	reusedBefore, resolvedBefore := resolver.FnValueGateCounts()
	_, err := mi.IncrementalReindexRepo("repo", []string{path})
	require.NoError(t, err)
	reused, resolved := resolver.FnValueGateCounts()
	require.Equal(t, int64(1), reused-reusedBefore)
	require.Zero(t, resolved-resolvedBefore)
	require.Equal(t, 1, usages())
}

func fnValueSQLiteMultiIndexer(t *testing.T, root string) (*MultiIndexer, graph.Store) {
	t.Helper()
	cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: "repo", Path: root}}}
	cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, cfg.Save())
	manager, err := config.NewConfigManager(cfg.ConfigPath())
	require.NoError(t, err)
	_, store := newSQLiteIndexer(t)
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), manager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	results, err := mi.IndexAll()
	require.NoError(t, err)
	require.Empty(t, results["repo"].FailedFiles)
	return mi, store
}

func TestFnValueExternalTestPackageAcrossIndexPaths(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "codec", "config_test.go")
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
	writeFileMk(t, filepath.Join(root, "codec", "config.go"), `package codec

type Config struct { Encode func() }

func EncodeTime() {}
`)
	const body = `package codec_test

import (
	"testing"

	"example.com/p/codec"
)

func TestConfig(t *testing.T) {
	_ = codec.Config{Encode: codec.EncodeTime}
}
`
	writeFile(t, path, body)

	_, tracked := newSQLiteIndexer(t)
	mi := newEmptyMultiIndexer(t, tracked)
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	_, err := mi.TrackRepo(config.RepoEntry{Name: "repo", Path: root})
	require.NoError(t, err)

	const target = "repo/codec/config.go::EncodeTime"
	reference := func(store graph.Store) *graph.Edge {
		t.Helper()
		var refs []*graph.Edge
		for _, edge := range store.GetInEdges(target) {
			if edge.Kind == graph.EdgeReferences {
				refs = append(refs, edge)
			}
		}
		require.Len(t, refs, 1)
		return refs[0]
	}
	want := reference(tracked)
	require.Equal(t, "repo/codec/config_test.go::TestConfig", want.From)
	require.Equal(t, graph.OriginASTInferred, want.Origin)
	require.Equal(t, 0.45, want.Confidence)

	_, configured := fnValueSQLiteMultiIndexer(t, root)
	require.Equal(t, want, reference(configured))

	writeFile(t, path, body+"\n// saved\n")
	_, err = mi.IncrementalReindexRepo("repo", []string{path})
	require.NoError(t, err)
	require.Equal(t, want, reference(tracked))
}
