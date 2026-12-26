//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// Static coverage credits a Rust symbol only when a runnable test reaches
// it through a qualifying call: #[test] / #[sqlx::test] roots in a
// production path, tests reached through helpers in tests/, and
// cross-crate integration callers count; an uncalled tests/ fixture, a
// mere reference, a speculative edge, and an inferred edge without the
// resolver's path proof do not. Go keeps its legacy references rule.
func TestRustStaticCoverageCreditsOnlyRunnableTestCalls(t *testing.T) {
	const (
		directFn    = "support/src/lib.rs::direct_fn"
		directTest  = "support/src/lib.rs::direct_test"
		sqlxTest    = "support/src/lib.rs::sqlx_test"
		policyCheck = "support/src/policy.rs::Policy.check"
		viaHelper   = "support/src/lib.rs::via_helper_fn"
		isolatedFn  = "support/src/lib.rs::isolated_fn"
		referenceFn = "support/src/lib.rs::reference_fn"
		speculFn    = "support/src/lib.rs::speculative_fn"
		guessedFn   = "support/src/lib.rs::guessed_fn"
		inferredFn  = "support/src/lib.rs::inferred_fn"
		foreignFn   = "support/src/lib.rs::foreign_fn"

		setupID   = "checks/tests/fixtures.rs::setup"
		fixtureID = "checks/tests/fixtures.rs::unused_fixture"
		checksID  = "checks/tests/policy.rs::checks_policy"
		refOnlyID = "checks/tests/policy.rs::ref_only"
		speculID  = "checks/tests/policy.rs::speculative_case"
		guessedID = "checks/tests/policy.rs::guessed_case"
		inferID   = "checks/tests/policy.rs::inferred_case"

		foreignTest   = "foreign/tests/foreign.rs::foreign_test"
		foreignHelper = "foreign/src/helper.rs::foreign_helper"

		goCovered = "app/main.go::go_covered"
		goTest    = "app/main_test.go::TestGo"
	)
	rust := func(id, file, repo string) *graph.Node {
		return &graph.Node{ID: id, Kind: graph.KindFunction, RepoPrefix: repo, FilePath: file, Language: "rust"}
	}
	testStamped := func(n *graph.Node) *graph.Node {
		n.Meta = map[string]any{"is_test": true}
		return n
	}
	resolved := graph.OriginASTResolved
	s := openContractCoreCapStore(t)
	s.AddBatch([]*graph.Node{
		rust(directFn, "support/src/lib.rs", "support"),
		rust(viaHelper, "support/src/lib.rs", "support"),
		rust(isolatedFn, "support/src/lib.rs", "support"),
		rust(referenceFn, "support/src/lib.rs", "support"),
		rust(speculFn, "support/src/lib.rs", "support"),
		rust(guessedFn, "support/src/lib.rs", "support"),
		rust(inferredFn, "support/src/lib.rs", "support"),
		rust(foreignFn, "support/src/lib.rs", "support"),
		{ID: policyCheck, Kind: graph.KindMethod, RepoPrefix: "support", FilePath: "support/src/policy.rs", Language: "rust"},
		testStamped(rust(directTest, "support/src/lib.rs", "support")),
		// No is_test stamp: only the #[sqlx::test] annotation edge proves
		// this production-path function is a runnable test.
		rust(sqlxTest, "support/src/lib.rs", "support"),
		testStamped(rust(checksID, "checks/tests/policy.rs", "checks")),
		testStamped(rust(refOnlyID, "checks/tests/policy.rs", "checks")),
		testStamped(rust(speculID, "checks/tests/policy.rs", "checks")),
		testStamped(rust(guessedID, "checks/tests/policy.rs", "checks")),
		testStamped(rust(inferID, "checks/tests/policy.rs", "checks")),
		testStamped(rust(setupID, "checks/tests/fixtures.rs", "checks")),
		testStamped(rust(fixtureID, "checks/tests/fixtures.rs", "checks")),
		testStamped(rust(foreignTest, "foreign/tests/foreign.rs", "foreign")),
		rust(foreignHelper, "foreign/src/helper.rs", "foreign"),
		{ID: goCovered, Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/main.go", Language: "go"},
		{ID: goTest, Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/main_test.go", Language: "go"},
	}, []*graph.Edge{
		{From: directTest, To: "annotation::rust::test", Kind: graph.EdgeAnnotated},
		{From: directTest, To: directFn, Kind: graph.EdgeCalls, Origin: resolved, Confidence: 1},
		{From: sqlxTest, To: "annotation::rust::sqlx::test", Kind: graph.EdgeAnnotated},
		{From: sqlxTest, To: policyCheck, Kind: graph.EdgeCalls, Origin: resolved, Confidence: 1},
		{From: checksID, To: "annotation::rust::test", Kind: graph.EdgeAnnotated},
		{From: checksID, To: setupID, Kind: graph.EdgeCalls, Origin: resolved, Confidence: 1},
		{From: setupID, To: viaHelper, Kind: graph.EdgeCalls, Origin: resolved, Confidence: 1, CrossRepo: true},
		{From: fixtureID, To: isolatedFn, Kind: graph.EdgeCalls, Origin: resolved, Confidence: 1, CrossRepo: true},
		{From: refOnlyID, To: "annotation::rust::test", Kind: graph.EdgeAnnotated},
		{From: refOnlyID, To: referenceFn, Kind: graph.EdgeReferences, Confidence: 1},
		{From: speculID, To: "annotation::rust::test", Kind: graph.EdgeAnnotated},
		{From: speculID, To: speculFn, Kind: graph.EdgeCalls, Origin: graph.OriginSpeculative, Meta: map[string]any{graph.MetaSpeculative: true}},
		{From: guessedID, To: "annotation::rust::test", Kind: graph.EdgeAnnotated},
		{From: guessedID, To: guessedFn, Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
		{From: inferID, To: "annotation::rust::test", Kind: graph.EdgeAnnotated},
		{From: inferID, To: inferredFn, Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred, Meta: map[string]any{"rust_path": "support::inferred_fn", "rust_resolution": "module_path"}},
		{From: foreignTest, To: "annotation::rust::test", Kind: graph.EdgeAnnotated},
		{From: foreignTest, To: foreignHelper, Kind: graph.EdgeCalls, Origin: resolved, Confidence: 1},
		{From: foreignHelper, To: foreignFn, Kind: graph.EdgeCalls, Origin: resolved, Confidence: 1, CrossRepo: true},
		{From: goTest, To: goCovered, Kind: graph.EdgeReferences, Confidence: 1},
	})
	reader := newContractCoreEdges(s, t.Context(), nil)
	scope := graph.NodeScope{RepoAllow: map[string]bool{"support": true, "checks": true, "foreign": true, "app": true}}
	candidates, err := untestedCandidates(t.Context(), reader, scope, "")
	require.NoError(t, err)
	candidateIDs := make(map[string]bool, len(candidates))
	for _, n := range candidates {
		candidateIDs[n.ID] = true
	}
	for _, id := range []string{directTest, sqlxTest, checksID, setupID, fixtureID, goTest} {
		require.False(t, candidateIDs[id], "%s is test code, not a candidate", id)
	}
	for _, id := range []string{directFn, policyCheck, viaHelper, isolatedFn, referenceFn, speculFn, guessedFn, inferredFn, foreignFn, foreignHelper, goCovered} {
		require.True(t, candidateIDs[id], "%s should be a candidate", id)
	}

	covered, fanIn, err := candidateTestCoverage(t.Context(), reader, candidates)
	require.NoError(t, err)
	for _, id := range []string{directFn, policyCheck, viaHelper, inferredFn, foreignFn, setupID, goCovered} {
		require.True(t, covered[id], "%s is reached from a runnable test", id)
	}
	for _, id := range []string{isolatedFn, referenceFn, speculFn, guessedFn} {
		require.False(t, covered[id], "%s has no qualifying test call", id)
	}
	require.Equal(t, 1, fanIn[directFn])
	require.Equal(t, 1, fanIn[policyCheck])
	require.Equal(t, 1, fanIn[viaHelper])
	require.Equal(t, 1, fanIn[goCovered], "legacy fan-in counts Go references")
	require.Equal(t, 1, fanIn[isolatedFn], "the fixture's qualifying call counts as fan-in, but no test reaches the fixture")
	require.Zero(t, fanIn[speculFn])
	require.Zero(t, fanIn[guessedFn])
	require.Zero(t, fanIn[referenceFn])

	// The whole-corpus oracle agrees with the closure walk, Rust included.
	wantCovered := reachableFromTests(reader)
	for _, candidate := range candidates {
		require.Equal(t, wantCovered[candidate.ID], covered[candidate.ID], candidate.ID)
	}
}

// The same rule against a real indexed crate: a #[test] and a #[sqlx::test]
// in src/lib.rs cover their callees (directly, through a helper, and a
// method), while a fixture nobody calls covers nothing.
func TestGetUntestedSymbols_RustHarnessRootsAgainstIndex(t *testing.T) {
	dir := t.TempDir()
	body := `
pub struct Policy;
impl Policy {
    pub fn check(&self) -> bool { true }
    pub fn unused_method(&self) -> bool { false }
}
pub fn direct_fn() -> bool { true }
pub fn helper_fn() -> bool { true }
pub fn isolated_fn() -> bool { true }
pub fn sqlx_fn() -> bool { true }

#[cfg(test)]
mod tests {
    use super::*;
    fn helper() -> bool { helper_fn() }
    fn fixture() -> bool { isolated_fn() }
    #[test]
    fn direct() { assert!(direct_fn()); assert!(Policy::check(&Policy)); }
    #[test]
    fn via_helper() { assert!(helper()); }
    #[sqlx::test]
    async fn sqlx_case() { assert!(sqlx_fn()); }
}
`
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "lib.rs"), []byte(body), 0o644))
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

	// Local decode: decodeUntested lives in the shard1 test file.
	var resp struct {
		Untested []struct {
			Name string `json:"name"`
		} `json:"untested"`
	}
	result := callTool(t, srv, "get_untested_symbols", nil)
	require.False(t, result.IsError, "%s", result.Content[0].(mcplib.TextContent).Text)
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcplib.TextContent).Text), &resp))
	flagged := make(map[string]bool, len(resp.Untested))
	for _, e := range resp.Untested {
		flagged[e.Name] = true
	}
	for _, name := range []string{"direct_fn", "helper_fn", "sqlx_fn", "check", "helper"} {
		assert.False(t, flagged[name], "%s is reached from a Rust test", name)
	}
	for _, name := range []string{"unused_method", "isolated_fn", "fixture"} {
		assert.True(t, flagged[name], "%s has no runnable Rust test reaching it", name)
	}
}
