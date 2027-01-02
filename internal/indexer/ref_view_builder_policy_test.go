//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRefViewAliasRegistryPolicy(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	f := newRefViewFixture(t)
	publishCommittedBase(t, f)
	tree := builderTreeB()
	tree["rules.refpolicy"] = "rule Alpha Beta\n"
	commit, _ := f.commitTree(tree, "rules")
	const ref = "refs/heads/rules"
	f.setRef(ref, commit)

	// Same repository config, language, extension and extractor type. Only
	// the capture group installed by the daemon's own configuration differs.
	manager := func(group int) *RefViewManager {
		return f.certifiedManager(nil, func(cfg *RefViewManagerConfig) {
			languages.RegisterFallbackChunkers(cfg.Builder.Registry, []config.FallbackChunkerSpec{{
				Language:   "refpolicy",
				Extensions: []string{".refpolicy"},
				Patterns:   []config.ChunkPattern{{Kind: "function", Regex: `rule (\w+) (\w+)`, NameGroup: group}},
			}}, cfg.Logger)
		})
	}
	first := f.selectReady(manager(1), f.request(ref))
	const prefix = builderRepoPrefix + "/rules.refpolicy::"
	require.NotNil(t, f.store.AtGeneration(first.GenerationID).GetNode(prefix+"Alpha"))
	second := manager(2)
	exact := f.commitRequest(commit)
	next := f.selectReady(second, exact)
	require.NotEqual(t, first.GenerationID, next.GenerationID)
	require.NotNil(t, f.store.AtGeneration(next.GenerationID).GetNode(prefix+"Beta"))
	require.Equal(t, next.GenerationID, f.selectReady(second, exact).GenerationID)
}

func TestRefViewAliasResolverPolicy(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "0")
	t.Setenv("GORTEX_SYNTH_SPECULATIVE", "0")
	t.Setenv("GORTEX_EVENT_BUS_DISABLE", "0")
	t.Setenv("CODEGRAPH_EVENT_CONFIG", "")
	f := newRefViewFixture(t)
	publishCommittedBase(t, f)
	tree := builderTreeB()
	tree["external.go"] = "package fixture\nimport \"example.org/library\"\nfunc Caller() { library.Hello() }\n"
	commit, _ := f.commitTree(tree, "external call")
	const ref = "refs/heads/caller"
	f.setRef(ref, commit)
	branch, exact := f.request(ref), f.commitRequest(commit)
	selectID := func(req RefViewRequest) int64 {
		m := f.certifiedManager(nil, nil)
		id := f.selectReady(m, req).GenerationID
		require.NoError(t, m.Close())
		return id
	}

	const caller = builderRepoPrefix + "/external.go::Caller"
	off := selectID(branch)
	require.Equal(t, "dep::example.org/library::Hello", callTargetFrom(t, f.store.AtGeneration(off), caller))
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "1")
	on := selectID(exact)
	require.NotEqual(t, off, on)
	require.Equal(t, "external-call::dep::example.org/library", callTargetFrom(t, f.store.AtGeneration(on), caller))

	// Equivalent spellings still share; other effective overrides re-key.
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "true")
	require.Equal(t, on, selectID(branch))
	t.Setenv("GORTEX_SYNTH_SPECULATIVE", "1")
	speculative := selectID(exact)
	require.NotEqual(t, on, speculative)
	t.Setenv("CODEGRAPH_EVENT_CONFIG", `[{"name":"bus","type":"producer","match":{"callee":"library.Hello"}}]`)
	require.NotEqual(t, speculative, selectID(branch))
}
