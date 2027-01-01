package resolver_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

func rustSQLxGraph(t *testing.T, src string) *graph.Graph {
	t.Helper()
	rust, err := languages.NewRustExtractor().Extract("src/store.rs", []byte(src))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(rust.Nodes, rust.Edges)
	return g
}

func addSQLxMigration(t *testing.T, g *graph.Graph, file, src string) {
	t.Helper()
	ddl, err := languages.NewSQLExtractor().Extract(file, []byte(src))
	require.NoError(t, err)
	g.AddBatch(ddl.Nodes, ddl.Edges)
}

func TestResolveSQLCallsites_TypeScriptSameFileOverload(t *testing.T) {
	ts, err := languages.NewTypeScriptExtractor().Extract("app.ts", []byte(`
export function load(client: any) {
    client.rpc('lookup');
    client.rpc('summary');
}`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(ts.Nodes, ts.Edges)
	addSQLxMigration(t, g, "schema.sql", `
CREATE FUNCTION public.lookup(id bigint) RETURNS bigint LANGUAGE sql AS $$ SELECT id $$;
CREATE FUNCTION public.lookup(id text) RETURNS text LANGUAGE sql AS $$ SELECT id $$;
CREATE FUNCTION public.summary() RETURNS bigint LANGUAGE sql AS $$ SELECT 1 $$;`)
	resolver.RunFrameworkSynthesizers(g)
	require.NotNil(t, g.GetNode("schema.sql::public.lookup"))
	var calls []string
	for _, edge := range g.GetOutEdges("app.ts::load") {
		if edge.Meta["via"] == "sql.callsite" {
			calls = append(calls, edge.To)
		}
	}
	require.ElementsMatch(t, []string{"unresolved::sqlfn::lookup", "schema.sql::public.summary"}, calls)
}

func TestRustSQLxScopedSavesWithoutSQLEvidence(t *testing.T) {
	g := rustSQLxGraph(t, `fn load() { helper(); }`)
	addSQLxMigration(t, g, "schema.sql", `CREATE TABLE users (id bigint);`)
	selection, err := resolver.NewFrameworkSynthesizerSelection([]string{resolver.SynthSQLCallsite})
	require.NoError(t, err)
	for _, file := range []string{"src/store.rs", "schema.sql"} {
		require.NotEmpty(t, g.GetFileNodes(file))
		report := resolver.RunFrameworkSynthesizersScopedForFilesWithSelection(g, nil, []string{file}, false, selection)
		require.Zero(t, report.Per[0].ScopeRows, "SQL pass read candidates for %s", file)
	}
}

func TestRustSQLxMigrationImpact(t *testing.T) {
	g := rustSQLxGraph(t, `use sqlx::{query, query_scalar};
async fn load(id: i64) {
    sqlx::query_as!(models::Row, r#"
        SELECT * FROM "billing"."balance"($1)
    "#, id);
}
fn total() {
    sqlx::query_scalar::<_, i64>("SELECT billing.balance($1)");
}
fn nested() {
    query!("SELECT coalesce(billing.balance(7), 0)");
}
fn lookup() {
    query_scalar("SELECT \"billing\".balance(8)");
}
fn unrelated() {
    other::query!("SELECT billing.balance(7)");
    let _example = "SELECT billing.balance(7)";
    sqlx::query!("SELECT $1", "billing.balance(8)");
    sqlx::query!("SELECT 'billing.balance(3)' /* billing.balance(4) */ -- billing.balance(5)");
    sqlx::query("INSERT INTO billing.balance(id) VALUES ($1)");
    sqlx::query_file!("billing.balance(1).sql");
}`)
	const migration = "migrations/001_balance.sql"
	addSQLxMigration(t, g, migration, `
CREATE OR REPLACE FUNCTION billing.balance(p_id bigint) RETURNS bigint LANGUAGE sql AS $$ SELECT p_id $$;
CREATE FUNCTION accounting.balance(p_id bigint) RETURNS bigint LANGUAGE sql AS $$ SELECT p_id $$;`)
	resolver.New(g).ResolveAll()
	resolver.RunFrameworkSynthesizers(g)
	const target = migration + "::billing.balance"
	impact := analysis.AnalyzeImpact(g, []string{target}, nil, nil)
	var callers []string
	for _, row := range impact.ByDepth[1] {
		callers = append(callers, row.ID)
	}
	require.ElementsMatch(t, []string{"src/store.rs::load", "src/store.rs::total", "src/store.rs::nested", "src/store.rs::lookup"}, callers)
	for _, e := range g.GetInEdges(target) {
		if e.From == "src/store.rs::load" {
			require.Equal(t, 4, e.Line)
			require.Equal(t, resolver.SynthSQLCallsite, e.Meta[resolver.MetaSynthesizedBy])
		}
	}
	other := analysis.AnalyzeImpact(g, []string{migration + "::accounting.balance"}, nil, nil)
	require.Zero(t, other.TotalAffected)
	require.False(t, other.LowerBound)
}

func TestRustSQLxUnresolvedImpact(t *testing.T) {
	g := rustSQLxGraph(t, `fn read() {
    sqlx::query!("SELECT ledger.lookup(1), missing.lookup(2), local.pick(3)");
}`)
	const one, two = "migrations/one.sql", "migrations/two.sql"
	addSQLxMigration(t, g, one, `
CREATE FUNCTION ledger.lookup(p_id bigint) RETURNS bigint LANGUAGE sql AS $$ SELECT p_id $$;
CREATE FUNCTION local.pick(p_id bigint) RETURNS bigint LANGUAGE sql AS $$ SELECT p_id $$;
CREATE FUNCTION local.pick(p_id text) RETURNS text LANGUAGE sql AS $$ SELECT p_id $$;
CREATE FUNCTION other.lookup(p_id bigint) RETURNS bigint LANGUAGE sql AS $$ SELECT p_id $$;`)
	addSQLxMigration(t, g, two, `CREATE FUNCTION ledger.lookup(p_id text) RETURNS text LANGUAGE sql AS $$ SELECT p_id $$;`)
	resolver.New(g).ResolveAll()
	resolver.RunFrameworkSynthesizers(g)
	var parked []string
	for _, edge := range g.GetOutEdges("src/store.rs::read") {
		if edge.Meta["via"] == "sql.callsite" {
			parked = append(parked, edge.To)
		}
	}
	require.ElementsMatch(t, []string{"unresolved::sqlfn::ledger.lookup", "unresolved::sqlfn::missing.lookup", "unresolved::sqlfn::local.pick"}, parked)
	for _, seed := range []string{one + "::ledger.lookup", two + "::ledger.lookup", one + "::local.pick"} {
		require.NotNil(t, g.GetNode(seed))
		impact := analysis.AnalyzeImpact(g, []string{seed}, nil, nil)
		require.Zero(t, impact.TotalAffected, seed)
		require.True(t, impact.LowerBound, seed)
		require.Len(t, impact.Boundaries, 1, seed)
		require.Equal(t, seed, impact.Boundaries[0].SeedID)
	}
	unrelated := analysis.AnalyzeImpact(g, []string{one + "::other.lookup"}, nil, nil)
	require.False(t, unrelated.LowerBound)
}

func TestRustSQLxFileFrontier(t *testing.T) {
	const migration = "migrations/001.sql"
	const definition = `CREATE FUNCTION billing.amount() RETURNS bigint LANGUAGE sql AS $$ SELECT 1 $$;`
	for _, file := range []string{"src/store.rs", migration} {
		t.Run(file, func(t *testing.T) {
			g := rustSQLxGraph(t, `fn amount() { sqlx::query("SELECT billing.amount()"); }`)
			addSQLxMigration(t, g, migration, definition)
			resolver.RunFrameworkSynthesizersScopedForFiles(g, nil, []string{file}, false)
			assertRustEdgeTarget(t, g.GetOutEdges("src/store.rs::amount"), graph.EdgeCalls, migration+"::billing.amount")

			const second = "migrations/002.sql"
			addSQLxMigration(t, g, second, `CREATE FUNCTION billing.amount(p_id text) RETURNS text LANGUAGE sql AS $$ SELECT p_id $$;`)
			resolver.RunFrameworkSynthesizersScopedForFiles(g, nil, []string{second}, false)
			assertRustEdgeTarget(t, g.GetOutEdges("src/store.rs::amount"), graph.EdgeCalls, "unresolved::sqlfn::billing.amount")
			assertRustNoEdgeTarget(t, g.GetOutEdges("src/store.rs::amount"), graph.EdgeCalls, migration+"::billing.amount")
		})
	}
}
