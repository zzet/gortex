#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=47a3e215ef476970044c4f9fc10d11c3fbc6d7c7
pin=a8278c6f3ee97a4e8a475b5e989b5f6573e864f4
git fetch -q origin +refs/pull/3747/head:refs/remotes/pr/3747
test "$(git rev-parse refs/remotes/pr/3747)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" "$pin")
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1)
    go test "${race[@]}" ./internal/graph ./cmd/gortex -run 'Test.*(Startup|Rebuild|Restore|Replaced|ParkRepo|EdgeKey|Layer)' -count=1 -timeout 45m
    go test "${race[@]}" ./internal/graph/store_sqlite -run 'Test.*(Reindex|ReplaceFiles|Evict|Shadow|ChainFold|EnrichmentResume|EdgeTextCache)' -count=1 -timeout 45m
    go test "${race[@]}" ./cmd/gortex -run '^Test(StartupReadsAChangedCallWhileTheLibraryIsRebuilt|RebuildKeepsLinksFromOtherRepositories)$' -count=2 -timeout 20m -v
    ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run 'Test.*(ParkRepoIncoming|ReplacedRepository|RepoReplace|Rebuild|Reindex|DeletionImporter|ManifestInert|ReindexIncremental)' -count=1 -timeout 45m
    ;;
  4)
    go vet ./cmd/gortex/... ./internal/graph/... ./internal/indexer/...
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./cmd/gortex/... ./internal/graph/... ./internal/indexer/...
    ;;
  5)
    cat > "$RUNNER_TEMP/parked_payload_test.go" <<'PARKED_PAYLOAD'
package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestParkingRetainsCurrentPayloadAtSameIdentity(t *testing.T) {
	db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	caller := &graph.Node{ID: "app/handler.go::Handle", Name: "Handle", Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/handler.go", Language: "go"}
	target := &graph.Node{ID: "lib/store.go::Save", Name: "Save", Kind: graph.KindFunction, RepoPrefix: "lib", FilePath: "lib/store.go", Language: "go"}
	edge := &graph.Edge{From: caller.ID, To: target.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 5, Origin: graph.OriginASTResolved, Meta: map[string]any{"marker": "original"}}
	db.AddBatch([]*graph.Node{caller, target}, []*graph.Edge{edge})
	require.Len(t, db.GetOutEdges(caller.ID), 1)
	_, err = parkRepoIncoming(&rereadWhileParking{Store: db, reread: func() {
		db.EvictFile(caller.FilePath)
		newer := *edge
		newer.Meta = map[string]any{"marker": "current"}
		db.AddBatch([]*graph.Node{caller}, []*graph.Edge{&newer})
		current := db.GetOutEdges(caller.ID)
		require.Len(t, current, 1)
		require.Equal(t, "current", current[0].Meta["marker"])
	}}, "lib")
	require.NoError(t, err)
	parked := db.GetOutEdges(caller.ID)
	require.Len(t, parked, 1)
	require.True(t, graph.IsUnresolvedTarget(parked[0].To))
	require.Equal(t, "current", parked[0].Meta["marker"], "parking must preserve the newer committed call payload")
}
PARKED_PAYLOAD
    cat > "$RUNNER_TEMP/refused_retirement_test.go" <<'REFUSED_RETIREMENT'
package store_sqlite

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRefusedParkingDoesNotReportClearedRepository(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	target := &graph.Node{ID: "lib/store.go::Save", Name: "Save", Kind: graph.KindFunction, RepoPrefix: "lib", FilePath: "lib/store.go"}
	db.AddBatch([]*graph.Node{target}, nil)
	before := db.RepoRetirements()
	nodes, edges, err := db.EvictRepoForShadowReplacement(t.Context(), "lib", func() error {
		return errors.New("publication refused before removal")
	})
	require.ErrorContains(t, err, "publication refused")
	require.Zero(t, nodes)
	require.Zero(t, edges)
	require.NotNil(t, db.GetNode(target.ID))
	var reported bool
	caller := &graph.Node{ID: "app/handler.go::Handle", Name: "Handle", Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/handler.go"}
	_, err = db.ReplaceFiles(FileReplacement{
		Paths:       []string{caller.FilePath},
		Nodes:       []*graph.Node{caller},
		Retirements: before,
		Retired:     func(cleared func(string) bool) { reported = cleared("lib") },
	})
	require.NoError(t, err)
	require.False(t, reported, "file replacement must not park a live library after publication refusal")
}
REFUSED_RETIREMENT
    printf '{"Replace":{"%s/internal/indexer/zz_parked_payload_probe_test.go":"%s/parked_payload_test.go","%s/internal/graph/store_sqlite/zz_refused_retirement_probe_test.go":"%s/refused_retirement_test.go"}}
'         "$PWD" "$RUNNER_TEMP" "$PWD" "$RUNNER_TEMP" >"$RUNNER_TEMP/probes.json"
    go test "${race[@]}" -overlay "$RUNNER_TEMP/probes.json" -run '^Test(ParkingRetainsCurrentPayloadAtSameIdentity|RefusedParkingDoesNotReportClearedRepository)$'         -count=1 -v ./internal/indexer ./internal/graph/store_sqlite
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact startup library recovery %s phase %s\n' "$pin" "$PART"
