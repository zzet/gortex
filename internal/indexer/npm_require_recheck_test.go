//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"iter"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// The require re-check covers every repository until a complete re-check
// ran against the current package snapshot, then only package providers,
// and every repository again once a manifest changes the package set.
func TestNpmRequireRecheckNarrowsOnlyForCheckedSnapshot(t *testing.T) {
	root := t.TempDir()
	writePackageJSON(t, root, `{"name":"p","main":"index.ts"}`)
	backdateTree(t, root)
	mi := &MultiIndexer{configMgr: newTestConfigManager(t), repos: map[string]*RepoMetadata{"prov": {RootPath: root}}}

	_, recheck := mi.npmPackageLookups()
	repos, done := recheck()
	require.Nil(t, repos, "no complete re-check yet: check every repository")
	require.NotNil(t, done)

	_, recheck = mi.npmPackageLookups()
	repos, _ = recheck()
	require.Nil(t, repos, "an unfinished re-check never narrows the next one")

	done()
	_, recheck = mi.npmPackageLookups()
	repos, _ = recheck()
	require.Equal(t, []string{"prov"}, repos)

	writePackageJSON(t, filepath.Join(root, "packages", "q"), `{"name":"q","main":"index.ts"}`)
	writePackageJSON(t, root, `{"name":"p","main":"index.ts","workspaces":["packages/*"]}`)
	_, recheck = mi.npmPackageLookups()
	repos, _ = recheck()
	require.Nil(t, repos, "a changed package set checks every repository again")
}

type recheckCrossRepoScanCountingStore struct {
	graph.Store
	crossRepoCallScans atomic.Int64
}

func (s *recheckCrossRepoScanCountingStore) EdgesLightSeqErr(ctx context.Context, kinds ...graph.EdgeKind) (iter.Seq[*graph.Edge], func() error) {
	for _, k := range kinds {
		if k == graph.EdgeCrossRepoCalls {
			s.crossRepoCallScans.Add(1)
		}
	}
	if checked, ok := s.Store.(graph.CheckedLightEdgeSequencer); ok {
		return checked.EdgesLightSeqErr(ctx, kinds...)
	}
	return graph.EdgesLightSeq(s.Store, kinds...), func() error { return nil }
}

func TestNpmRequireRecheckPreservedWithinRacyWindow(t *testing.T) {
	t.Run("Go-only workspace skips EdgesLightSeqErr on Pass 2 even after root edit within racy window", func(t *testing.T) {
		for _, backend := range []string{"memory", "sqlite"} {
			t.Run(backend, func(t *testing.T) {
				var base graph.Store = graph.New()
				if backend == "sqlite" {
					sq, err := store_sqlite.Open(filepath.Join(t.TempDir(), "go-only.sqlite"))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, sq.Close()) })
					base = sq
				}
				goRepo := t.TempDir()
				writeWorkspaceFile(t, goRepo, "go.mod", "module example.com/svc\n\ngo 1.23\n")
				writeWorkspaceFile(t, goRepo, "main.go", "package main\nfunc main() {}\n")

				counted := &recheckCrossRepoScanCountingStore{Store: base}
				reg := newTestRegistry()
				reg.Register(languages.NewGoExtractor())
				mi := NewMultiIndexer(counted, reg, search.NewNull(), newTestConfigManager(t), zap.NewNop())
				t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

				_, err := mi.TrackRepoCtx(t.Context(), config.RepoEntry{Name: "svc", Path: goRepo, Workspace: "ws"})
				require.NoError(t, err)

				// Pass 1 completes the initial unscoped require re-check.
				mi.runCrossRepoResolve(false)
				require.Equal(t, int64(1), counted.crossRepoCallScans.Load(), "Go-only Pass 1 must run the initial unscoped EdgesLightSeqErr(EdgeCrossRepoCalls) scan")
				snap1 := mi.npmPackageCache
				require.NotNil(t, snap1)

				// Create a new non-manifest file in the repo root within manifestRacyWindow.
				writeWorkspaceFile(t, goRepo, "extra.go", "package main\nfunc extra() {}\n")
				require.True(t, snap1.unchanged(), "non-workspace repo root mtime change must not invalidate npm snapshot")

				// Pass 2 must preserve npmRequireChecked and skip EdgesLightSeqErr(EdgeCrossRepoCalls).
				counted.crossRepoCallScans.Store(0)
				mi.runCrossRepoResolve(false)
				require.Zero(t, counted.crossRepoCallScans.Load(), "Go-only Pass 2 must issue 0 EdgesLightSeqErr(EdgeCrossRepoCalls) scans")
			})
		}
	})

	t.Run("mixed workspace preserves npmRequireChecked across racy rebuild and invalidates on edits, repo changes, and config revision", func(t *testing.T) {
		prov, consumer, extra := t.TempDir(), t.TempDir(), t.TempDir()
		writePackageJSON(t, prov, `{"name":"p","exports":"./index.ts"}`)
		writePackageJSON(t, consumer, `{"private":true,"dependencies":{"p":"^1"}}`)
		writePackageJSON(t, extra, `{"name":"q","exports":"./index.ts"}`)
		// Deliberately DO NOT call backdateTree: both manifests are inside manifestRacyWindow.

		cm := newTestConfigManager(t)
		mi := &MultiIndexer{
			configMgr: cm,
			repos: map[string]*RepoMetadata{
				"prov": {RootPath: prov},
				"app":  {RootPath: consumer},
			},
		}

		// Pass 1: fresh snapshot, no complete re-check yet.
		_, recheck := mi.npmPackageLookups()
		repos, done := recheck()
		require.Nil(t, repos)
		require.NotNil(t, done)
		snap1 := mi.npmPackageCache
		require.NotNil(t, snap1)
		done()

		// Pass 2 within manifestRacyWindow: unchanged() is false so a new snapshot
		// is built, but identical manifestDigest must preserve npmRequireChecked.
		require.False(t, snap1.unchanged(), "fresh manifest must trigger racy rebuild")
		_, recheck = mi.npmPackageLookups()
		repos, _ = recheck()
		require.NotSame(t, snap1, mi.npmPackageCache, "racy rebuild must produce a new snapshot pointer")
		require.Equal(t, []string{"prov"}, repos, "identical racy rebuild must preserve npmRequireChecked (targetRepos != nil)")

		// (a1) Editing provider package.json invalidates npmRequireChecked.
		writePackageJSON(t, prov, `{"name":"p","exports":"./changed.ts"}`)
		_, recheck = mi.npmPackageLookups()
		repos, done = recheck()
		require.Nil(t, repos, "editing provider package.json must invalidate npmRequireChecked")
		done()

		// (a2) Editing unnamed consumer package.json invalidates npmRequireChecked.
		writePackageJSON(t, consumer, `{"private":true,"dependencies":{"p":"^2"}}`)
		_, recheck = mi.npmPackageLookups()
		repos, done = recheck()
		require.Nil(t, repos, "editing unnamed consumer package.json must invalidate npmRequireChecked")
		done()

		// (b1) Adding a repo invalidates npmRequireChecked.
		mi.repos["extra"] = &RepoMetadata{RootPath: extra}
		_, recheck = mi.npmPackageLookups()
		repos, done = recheck()
		require.Nil(t, repos, "adding a repo must invalidate npmRequireChecked")
		done()

		// (b2) Removing a repo invalidates npmRequireChecked.
		delete(mi.repos, "extra")
		_, recheck = mi.npmPackageLookups()
		repos, done = recheck()
		require.Nil(t, repos, "removing a repo must invalidate npmRequireChecked")
		done()

		// Confirm re-armed before config revision test.
		_, recheck = mi.npmPackageLookups()
		repos, _ = recheck()
		require.Equal(t, []string{"prov"}, repos)

		// (c) Advancing configMgr.Revision() (e.g. operator cross_workspace_deps reload)
		// with unchanged package.json invalidates npmRequireChecked.
		require.NoError(t, cm.Global().AddRepo(config.RepoEntry{
			Name:      "app",
			Path:      consumer,
			Workspace: "wsB",
			CrossWorkspaceDeps: []config.CrossWorkspaceDep{
				{Workspace: "wsA", Modules: []string{"p"}, Mode: "read-only"},
			},
		}))
		require.NoError(t, cm.Global().Save())
		require.NoError(t, cm.Reload())
		_, recheck = mi.npmPackageLookups()
		repos, _ = recheck()
		require.Nil(t, repos, "advancing configMgr.Revision() must invalidate npmRequireChecked")
	})
}
