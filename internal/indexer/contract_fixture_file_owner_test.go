//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// runColdContractFollowup indexes files as a new repository "fixture", runs
// its contract analysis and returns the store, the files the analysis covered
// and the contracts it published, by ID.
func runColdContractFollowup(t *testing.T, files map[string]string) (*store_sqlite.Store, []ContractFollowupFile, map[string]*graph.Node) {
	t.Helper()
	// A hang guard over the whole cold index, reconcile and follow-up, not a
	// latency claim: a slow Windows runner took more than 5 s for the whole.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	idx, store := newSQLiteIndexer(t)
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix("fixture")
	root := t.TempDir()
	for name, source := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, source)
	}
	backend, err := newPrimaryContractCoreStorageBackend(ctx, store, "fixture")
	require.NoError(t, err)
	idx.contractCoreInputs, err = newContractCoreInputJournal(ctx, backend)
	require.NoError(t, err)
	result, err := idx.IndexCtx(ctx, root)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	mi := NewMultiIndexer(store, idx.registry, search.NewNull(), nil, zap.NewNop())
	mi.repos["fixture"] = &RepoMetadata{RepoPrefix: "fixture", RootPath: root}
	mi.indexers["fixture"] = idx
	leases := graphview.NewLeaseManager()
	registration, err := leases.RegisterRawRepositoryOwnerPrepared(graphview.RawRepositoryOwner{RepoPrefix: "fixture", RootIdentity: root, Incarnation: t.Name()}, nil)
	require.NoError(t, err)
	_, err = leases.CaptureInitialRawRepositorySource(ctx, registration, "accepted-fixture-core")
	require.NoError(t, err)
	mi.SetOutputGenerationAuthority(NewOutputGenerationAuthority(leases))
	materializer := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases}
	options := ContractFollowupCaptureOptions{Context: ctx, Store: store, Materializer: materializer, MultiIndexer: mi, Registry: idx.registry, Config: idx.config, Logger: zap.NewNop(), Yield: func(ctx context.Context) error { return ctx.Err() }}
	require.NoError(t, reconcilePrimaryContractBaseline(ctx, options, "fixture"))
	inputs, err := materializer.CaptureContractInputs(ctx, nil, "fixture", "")
	require.NoError(t, err)
	require.True(t, inputs.State.Accepted)
	snapshot, targets, err := NewContractFollowupCapture(options)(ctx, nil, inputs, "fixture", "")
	require.NoError(t, err)
	defer snapshot.Release()
	require.Len(t, targets, 1)
	snapshot.Work = targets[0].Work
	_, payload, err := store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: "fixture-contract", LayerID: "fixture-owner", GenerationKind: "contract_analysis", ConfigHash: "fixture-config", ExtractorVersions: `{"go":"1","json":"1"}`, ResolverVersion: "contract-only", CreatedAt: 1})
	require.NoError(t, err)
	request := ContractFollowupRequest{RebuildReason: ContractFollowupColdBaseline, Snapshot: snapshot, Payload: payload, Catalog: targets[0].Catalog, Registry: idx.registry, Config: idx.config, RepoConfigs: snapshot.RepoConfigs, Leases: leases, Logger: zap.NewNop(), Yield: options.Yield}
	report, err := RunContractFollowup(ctx, request)
	require.NoError(t, err, "every contract needs an owner that the graph has")
	require.True(t, report.Published)
	analysis, err := materializer.OpenContractAnalysisForInputs(ctx, nil, inputs)
	require.NoError(t, err)
	defer analysis.Close()
	nodes, err := analysis.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindContract})
	require.NoError(t, err)
	require.NoError(t, analysis.Validate(ctx))
	published := make(map[string]*graph.Node, len(nodes))
	for _, node := range nodes {
		published[node.ID] = node
	}
	return store, snapshot.Files, published
}

func TestContractFollowupPublishesCanonicalColdFixtureFiles(t *testing.T) {
	store, census, published := runColdContractFollowup(t, map[string]string{
		"testdata/data.json":   `{"fixture_key":"accepted-json"}`,
		"testdata/endpoint.go": "package fixture\nfunc register(router *Router) { router.GET(\"/fixture-owner\", serve) }\nfunc serve() {}\n",
	})
	for _, path := range []string{"fixture/testdata/data.json", "fixture/testdata/endpoint.go"} {
		node := store.GetNode(path)
		require.NotNil(t, node)
		require.Equal(t, graph.KindFixture, node.Kind, "real cold classification replaces the file kind without creating another owner; analysis must not rewrite it")
		require.Equal(t, path, node.ID)
		require.Equal(t, path, node.FilePath)
		require.Equal(t, true, node.Meta["fixture"])
	}
	require.Len(t, census, 2, "both JSON and Go fixtures stay in the exact accepted census")
	require.Contains(t, published, "http::GET::/fixture-owner", "fixture source contracts must remain nonempty, not silently discarded")
}

// A contract that no function holds belongs to its file, whatever kind of node
// the file has. One contract without an owner fails the whole workspace.
func TestContractFollowupOwnsContractsOutsideFunctions(t *testing.T) {
	for _, test := range []struct{ name, path, source, contract, symbol string }{
		{"route with an inline handler", "src/app.ts", "app.get('/real', (c) => c.text('x'))\n", "http::GET::/real", "fixture/src/app.ts::express-handler@1"},
		{"route of a receiver that is not taken for a router", "src/app.ts", "ctx.app.get('/nested', (c) => c.text('x'))\n", "http::GET::/nested", ""},
		{"variable of a file", "config.go", "package fixture\nimport \"os\"\nvar home = os.Getenv(\"FIXTURE_HOME\")\n", "env::FIXTURE_HOME", ""},
		{"variable of a file of test data", "testdata/config.go", "package fixture\nimport \"os\"\nvar home = os.Getenv(\"FIXTURE_HOME\")\n", "env::FIXTURE_HOME", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, published := runColdContractFollowup(t, map[string]string{test.path: test.source})
			require.Contains(t, published, test.contract)
			require.Equal(t, test.symbol, published[test.contract].Meta["symbol_id"])
			require.Equal(t, true, published[test.contract].Meta["contract_owner_record"])
		})
	}
}

// A route in a comment is not a contract, so it needs no owner (#2872).
func TestContractFollowupSkipsARouteInAComment(t *testing.T) {
	_, _, published := runColdContractFollowup(t, map[string]string{
		"src/app.ts": "/**\n * app.get('/example', (c) => c.text('x'))\n */\napp.get('/real', (c) => c.text('x'))\n",
	})
	require.Contains(t, published, "http::GET::/real")
	require.NotContains(t, published, "http::GET::/example")
}

func TestContractMissingOwnerErrorLimitsExamples(t *testing.T) {
	err := missingOwnerError([]contracts.Contract{
		{ID: "http::GET::/a", FilePath: "repo/a.ts", Line: 3},
		{ID: "env::B", FilePath: "repo/b.go", Line: 4},
		{ID: "env::C", FilePath: "repo/c.go", Line: 5},
		{ID: "env::D", FilePath: "repo/d.go", Line: 6},
	})
	require.EqualError(t, err, `contract followup: 4 missing selected source owners; "http::GET::/a" in "repo/a.ts":3; "env::B" in "repo/b.go":4; "env::C" in "repo/c.go":5`)
}

func TestContractMissingOwnerFieldsNamesTheFirstTen(t *testing.T) {
	missing := []contracts.Contract{
		{ID: "http::GET::/a", FilePath: "repo/a.ts", Line: 3, SymbolID: "repo/a.ts::gone"},
		{ID: "env::B", FilePath: "repo/b.go", Line: 4},
	}
	for range 20 {
		missing = append(missing, contracts.Contract{ID: "env::C", FilePath: "repo/c.go"})
	}
	core, logs := observer.New(zap.WarnLevel)
	zap.New(core).Warn("missing", contractMissingOwnerFields(missing)...)
	fields := logs.All()[0].ContextMap()
	require.EqualValues(t, 22, fields["count"])
	first, _ := fields["first"].([]any)
	require.Len(t, first, 10)
	require.Equal(t, "http::GET::/a in repo/a.ts:3, no node repo/a.ts::gone", first[0])
	require.Equal(t, "env::B in repo/b.go:4, no node file repo/b.go", first[1])
}

func TestContractFollowupFixtureOwnerRefusesNoncanonicalEvidence(t *testing.T) {
	for _, mode := range []string{"canonical", "wrong_id", "missing_marker", "false_marker", "wrong_path", "wrong_repo", "nonfixture_path", "declaration", "absent"} {
		t.Run(mode, func(t *testing.T) {
			path := "fixture/testdata/data.json"
			if mode == "nonfixture_path" {
				path = "fixture/assets/data.json"
			}
			owner := &graph.Node{ID: path, Kind: graph.KindFixture, RepoPrefix: "fixture", FilePath: path, Meta: map[string]any{"fixture": true}}
			var rows ContractFollowupCoreFile
			switch mode {
			case "wrong_id":
				owner.ID += "::declaration"
			case "missing_marker":
				owner.Meta = nil
			case "false_marker":
				owner.Meta["fixture"] = false
			case "wrong_path":
				owner.FilePath = "fixture/testdata/other.json"
			case "wrong_repo":
				owner.RepoPrefix = "other"
			case "declaration":
				owner.Kind = graph.KindVariable
			}
			if mode != "absent" {
				rows.Nodes = []*graph.Node{owner}
			}
			scratch := newFTSStore(t)
			evidence := &contractFollowupEvidence{Store: scratch, scratch: scratch, ctx: t.Context(), allowedRepos: map[string]bool{"fixture": true}, files: map[string]ContractFollowupFile{path: {RepoPrefix: "fixture", Path: path}}, readCore: func(context.Context, ContractFollowupFile) (ContractFollowupCoreFile, error) { return rows, nil }}
			nodes, edges, err := evidence.loadFile(path)
			if mode == "canonical" {
				require.NoError(t, err)
				require.Len(t, nodes, 1)
				require.Equal(t, graph.KindFixture, nodes[0].Kind)
				require.Equal(t, path, nodes[0].ID)
				return
			}
			require.Error(t, err)
			require.Nil(t, nodes)
			require.Nil(t, edges)
			require.Nil(t, scratch.GetNode(owner.ID), "refused evidence cannot seed a partial analysis")
		})
	}
}
