//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/tstypes"
)

// A single-file save must re-run incremental semantic enrichment so the
// file's edges are re-confirmed by the in-process type resolvers, rather
// than staying at their pre-enrichment tier until the next full reindex.
// This exercises the indexFile -> Manager.EnrichFile wiring end to end.
func TestIndexFile_RunsIncrementalSemanticEnrichment(t *testing.T) {
	dir := t.TempDir()

	svc := filepath.Join(dir, "a", "Svc.java")
	app := filepath.Join(dir, "b", "App.java")
	require.NoError(t, os.MkdirAll(filepath.Dir(svc), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(app), 0o755))
	require.NoError(t, os.WriteFile(svc, []byte(`package a;

public class Svc {
    public void run() {}
}
`), 0o644))
	require.NoError(t, os.WriteFile(app, []byte(`package b;

import a.Svc;

public class App {
    public void handle(Svc s) {
    }
}
`), 0o644))

	g := graph.New()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Workers = 2
	idx := New(g, reg, cfg, zap.NewNop())

	// Semantic manager with the in-process type resolvers and watch-mode
	// enrichment enabled.
	mgr := semantic.NewManager(semantic.Config{Enabled: true, EnrichOnWatch: true}, zap.NewNop())
	for _, p := range tstypes.DefaultProviders(zap.NewNop()) {
		mgr.RegisterProvider(p)
	}
	idx.SetSemanticManager(mgr)

	if _, err := idx.Index(dir); err != nil {
		t.Fatalf("index: %v", err)
	}

	caller := "b/App.java::App.handle"
	target := "a/Svc.java::Svc.run"

	// At this point handle() has no body call. Now edit App.java to add a
	// receiver-qualified call and re-index just that file.
	require.NoError(t, os.WriteFile(app, []byte(`package b;

import a.Svc;

public class App {
    public void handle(Svc s) {
        s.run();
    }
}
`), 0o644))

	require.NoError(t, idx.IndexFile(app))

	// The incremental semantic pass must have resolved + stamped the call.
	var e *graph.Edge
	for _, oe := range g.GetOutEdges(caller) {
		if oe.Kind == graph.EdgeCalls && oe.To == target {
			e = oe
			break
		}
	}
	require.NotNilf(t, e, "incremental semantic enrichment did not resolve the call; edges: %v", g.GetOutEdges(caller))
	require.Equal(t, "ast_resolved", e.Origin, "edge not stamped by the in-process type resolver")
	require.NotNil(t, e.Meta)
	require.Equal(t, "java-types", e.Meta["semantic_source"])
}

// Removing a caller and restoring it must preserve the cold Java override
// fan-out's declared-target provenance, even with general watch enrichment
// disabled. Unproven siblings must keep their speculative origin.
func TestJavaOverrideRestorePreservesDeclaredTargetProvenance(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, disabled := range []bool{false, true} {
		name := "enabled"
		if disabled {
			name = "java_provider_disabled"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			const src = `package example;
public class Use {
    String read(Base r) {
        return r.next();
    }
    String readDerived(Derived r) {
        return r.next();
    }
    String unbound(Object r) {
        return r.next();
    }
    String ordinary(Base r) {
        return r.only();
    }
}
`
			app := filepath.Join(dir, "Use.java")
			require.NoError(t, os.WriteFile(app, []byte(src), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "Base.java"), []byte(`package example;
public class Base {
    public String next() { return "base"; }
    public String only() { return "only"; }
}
`), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "Derived.java"), []byte(`package example;
public class Derived extends Base { public String next() { return "derived"; } }
`), 0o644))
			_, g := newSQLiteIndexer(t)
			cfg := config.Default().Index
			cfg.Workers = 2
			idx := New(g, builderRegistry(), cfg, zap.NewNop())
			semcfg := semantic.Config{Enabled: true}
			if disabled {
				semcfg.Providers = []semantic.ProviderConfig{{Name: "java-types", Enabled: false}}
			}
			mgr := semantic.NewManager(semcfg, zap.NewNop())
			mgr.RegisterProvider(tstypes.NewProvider(tstypes.JavaSpec(), zap.NewNop()))
			idx.SetSemanticManager(mgr)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			type payload struct {
				Origin     string
				Confidence float64
				Label      string
				Meta       map[string]any
			}
			rows := func() map[string]payload {
				out := make(map[string]payload)
				for _, caller := range []string{"read", "readDerived", "unbound"} {
					for _, e := range g.GetOutEdges("Use.java::Use." + caller) {
						if e.Kind == graph.EdgeCalls && e.Meta["dispatch"] == "override" {
							out[caller+"->"+e.To] = payload{e.Origin, e.Confidence, e.ConfidenceLabel, e.Meta}
						}
					}
				}
				return out
			}
			want := rows()
			require.Len(t, want, 6)
			for key, e := range want {
				origin := graph.OriginSpeculative
				if !disabled && (key == "read->Base.java::Base.next" || key == "readDerived->Derived.java::Derived.next") {
					origin = graph.OriginASTResolved
				}
				require.Equal(t, origin, e.Origin, key)
			}
			require.NoError(t, os.WriteFile(app, []byte(strings.NewReplacer("return r.next();", "return null;", "return r.only();", "return null;").Replace(src)), 0o644))
			require.NoError(t, idx.IndexFile(app))
			require.Empty(t, rows())
			require.NoError(t, os.WriteFile(app, []byte(src), 0o644))
			require.NoError(t, idx.IndexFile(app))
			require.Equal(t, want, rows())
			// An ordinary call remains at its usual watch-disabled tier.
			ordinary := false
			for _, e := range g.GetOutEdges("Use.java::Use.ordinary") {
				if e.Kind == graph.EdgeCalls && e.To == "Base.java::Base.only" {
					ordinary = true
					require.NotEqual(t, "java-types", e.Meta["semantic_source"])
				}
			}
			require.True(t, ordinary)
		})
	}
}
