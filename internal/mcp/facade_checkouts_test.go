//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

func TestWorkspaceCheckoutsFacadeDiscovery(t *testing.T) {
	registry := newFacadeRegistry()
	spec, ok := registry.operation("workspace", "checkouts")
	if !ok {
		t.Fatal("workspace checkouts operation is not registered")
	}
	if spec.Legacy != "list_checkouts" || spec.Effect != facadeEffectRead || spec.Hidden {
		t.Fatalf("workspace checkouts must expose the read-only checkout inventory: %+v", spec)
	}
	if len(spec.Fixed) != 0 {
		t.Fatalf("checkout inventory arguments must not be overridden: %#v", spec.Fixed)
	}

	domain, operation, ok := PublicOperationForLegacy("list_checkouts")
	if !ok || domain != "workspace" || operation != "checkouts" {
		t.Fatalf("checkout inventory has no public migration path: %q %q %v", domain, operation, ok)
	}

	// Agents discover operations from tools/list before asking capabilities
	// for their argument schema. A backend-only mapping is insufficient.
	encoded, err := json.Marshal(facadeToolDefinition("workspace"))
	if err != nil {
		t.Fatal(err)
	}
	var definition struct {
		InputSchema struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		} `json:"inputSchema"`
	}
	if err := json.Unmarshal(encoded, &definition); err != nil {
		t.Fatal(err)
	}
	for _, operation := range definition.InputSchema.Properties["operation"].Enum {
		if operation == "checkouts" {
			return
		}
	}
	t.Fatal("workspace tools/list schema does not advertise checkouts")
}

func TestWorkspaceCheckoutsFacadeDispatchPreservesFilters(t *testing.T) {
	srv, _ := setupTestServer(t)
	var received map[string]any
	srv.facades.capture(mcpgo.NewTool("list_checkouts",
		mcpgo.WithString("family"),
	), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		received = req.GetArguments()
		return mcpgo.NewToolResultText("checkout-inventory-sentinel"), nil
	})

	filters := map[string]any{
		"family": "family-fixture",
	}
	req := mcpgo.CallToolRequest{}
	req.Params.Name = "workspace"
	req.Params.Arguments = map[string]any{
		"operation": "checkouts", "arguments": filters,
		"output": map[string]any{"format": "json"},
	}
	result, err := srv.handleFacade(context.Background(), "workspace", req)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, result.IsError)
	require.NotNil(t, received, "the public workspace operation must reach the inventory handler")
	for key, expected := range filters {
		require.Equal(t, expected, received[key], "inventory filter %s must retain its scope", key)
	}
	require.Equal(t, "json", received["format"])
	require.NotContains(t, received, "operation")
	require.NotContains(t, received, "arguments")
	out := unmarshalResult(t, result)
	require.Equal(t, "workspace", out["tool"])
	require.Equal(t, "text", out["format"])
	require.Equal(t, "checkout-inventory-sentinel", out["text"])
}

func TestWorkspaceCheckoutsFacadeCapabilitiesExposeFilters(t *testing.T) {
	srv, _ := setupTestServer(t)
	srv.facades.capture(mcpgo.NewTool("list_checkouts",
		mcpgo.WithString("family", mcpgo.Description("Git family filter")),
	), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		t.Fatal("capability discovery must not invoke the inventory handler")
		return nil, nil
	})
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"domain": "workspace", "operation": "checkouts", "detail": "schema",
	}
	result, err := srv.handleCapabilities(context.Background(), req)
	require.NoError(t, err)
	out := unmarshalResult(t, result)
	require.Equal(t, "workspace", out["domain"])
	require.Equal(t, "checkouts", out["operation"])
	require.Equal(t, true, out["available"])
	inputSchema := out["input_schema"].(map[string]any)
	properties := inputSchema["properties"].(map[string]any)
	arguments := properties["arguments"].(map[string]any)
	argumentProperties := arguments["properties"].(map[string]any)
	property, ok := argumentProperties["family"].(map[string]any)
	require.True(t, ok, "capabilities must expose the backend family filter")
	require.Equal(t, "string", property["type"])
	require.Equal(t, "Git family filter", property["description"])
}

func TestWorkspaceCheckoutsRepoRefusalNamesFamily(t *testing.T) {
	srv, _ := setupTestServer(t)
	srv.facades.capture(mcpgo.NewTool("list_checkouts",
		mcpgo.WithString("family"),
	), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText("checkout-inventory-sentinel"), nil
	})
	spec, ok := srv.facades.operation("workspace", "checkouts")
	require.True(t, ok)

	refused := srv.validateFacadeInput(spec, map[string]any{
		"operation": "checkouts", "arguments": map[string]any{"repo": "frontend"},
	})
	require.NotNil(t, refused)
	var structured StructuredError
	require.NoError(t, json.Unmarshal([]byte(toolResultText(refused)), &structured))
	require.Equal(t, ErrCodeInvalidArgument, structured.ErrorCode)
	require.Equal(t, "arguments.family", structured.Data["suggested_field"])
	require.Contains(t, structured.Message, "use arguments.family to select a repository")
	require.NotContains(t, structured.Message, "set_active_project")

	require.Nil(t, srv.validateFacadeInput(spec, map[string]any{
		"operation": "checkouts", "arguments": map[string]any{"family": "frontend"},
	}), "the suggested field must be accepted")
}

func TestCheckoutOverviewWorkspaceScope(t *testing.T) {
	overview := indexer.FamiliesOverview{Families: []indexer.FamilyOverview{
		{
			FamilyID: "shared", CommonDir: "/primary/.git", PrimaryGraphID: "primary", PrimaryRepoPrefix: "repo-primary",
			Graphs: []indexer.GraphOverview{
				{GraphID: "primary", RepoPrefix: "repo-primary", IsPrimary: true},
				{GraphID: "separate", RepoPrefix: "repo-separate"},
			},
			Checkouts: []indexer.CheckoutOverview{
				{CheckoutID: "primary-owner", RootPath: "/primary", GraphID: "primary"},
				{CheckoutID: "dormant-overlay", RootPath: "/overlay"},
				{CheckoutID: "active-overlay", RootPath: "/active", Route: &indexer.RouteOverview{GraphID: "primary"}},
				{CheckoutID: "other-owner", RootPath: "/separate-secret", GitDir: "/separate-secret/.git", GraphID: "separate"},
				{CheckoutID: "stale-route", RootPath: "/stale-secret", GraphID: "primary", Route: &indexer.RouteOverview{GraphID: "separate"}},
			},
			RefViews: []indexer.RefViewOverview{
				{RefViewID: "primary-ref", GraphID: "primary"},
				{RefViewID: "other-ref-secret", GraphID: "separate"},
			},
		},
		{
			FamilyID: "foreign-secret", CommonDir: "/foreign-secret/.git", PrimaryGraphID: "foreign",
			Graphs:    []indexer.GraphOverview{{GraphID: "foreign", RepoPrefix: "repo-foreign"}},
			Checkouts: []indexer.CheckoutOverview{{CheckoutID: "foreign-checkout", RootPath: "/foreign-secret", GraphID: "foreign"}},
		},
	}}
	original, err := json.Marshal(overview)
	require.NoError(t, err)

	t.Run("primary and automatic overlays only", func(t *testing.T) {
		visible := checkoutOverviewInScope(overview, map[string]bool{"repo-primary": true}, true)
		require.Len(t, visible.Families, 1)
		family := visible.Families[0]
		require.Len(t, family.Graphs, 1)
		require.False(t, family.PrimaryInOtherWorkspace)
		require.Len(t, family.Checkouts, 3)
		require.Equal(t, "dormant-overlay", family.Checkouts[1].CheckoutID)
		require.Equal(t, "active-overlay", family.Checkouts[2].CheckoutID)
		require.Len(t, family.RefViews, 1)
		raw, err := json.Marshal(visible)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "secret")
	})
	t.Run("independent dedicated graph excludes primary", func(t *testing.T) {
		visible := checkoutOverviewInScope(overview, map[string]bool{"repo-separate": true}, true)
		require.Len(t, visible.Families, 1)
		family := visible.Families[0]
		require.Empty(t, family.CommonDir)
		require.Empty(t, family.PrimaryGraphID)
		require.Empty(t, family.PrimaryRepoPrefix)
		require.True(t, family.PrimaryInOtherWorkspace)
		raw, err := json.Marshal(visible)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "repo-primary")
		require.NotContains(t, string(raw), "/primary")
		require.Len(t, family.Graphs, 1)
		require.Len(t, family.Checkouts, 1)
		require.Equal(t, "other-owner", family.Checkouts[0].CheckoutID)
		require.Len(t, family.RefViews, 1)
		require.Equal(t, "other-ref-secret", family.RefViews[0].RefViewID)
	})
	t.Run("family without a primary is not reported as elsewhere", func(t *testing.T) {
		none := indexer.FamiliesOverview{Families: []indexer.FamilyOverview{{
			FamilyID: "shared", Graphs: []indexer.GraphOverview{{GraphID: "separate", RepoPrefix: "repo-separate"}},
		}}}
		visible := checkoutOverviewInScope(none, map[string]bool{"repo-separate": true}, true)
		require.Len(t, visible.Families, 1)
		require.False(t, visible.Families[0].PrimaryInOtherWorkspace)
	})
	t.Run("bound empty scope fails closed", func(t *testing.T) {
		visible := checkoutOverviewInScope(overview, nil, true)
		require.Empty(t, visible.Families)
	})
	t.Run("unbound administration retains full inventory", func(t *testing.T) {
		require.Equal(t, overview, checkoutOverviewInScope(overview, nil, false))
	})
	t.Run("out-of-scope LatestViewBuild is stripped without mutating input and empty checkouts drop family", func(t *testing.T) {
		withBuild := indexer.FamiliesOverview{Families: []indexer.FamilyOverview{
			{
				FamilyID: "shared", PrimaryGraphID: "primary",
				Graphs: []indexer.GraphOverview{
					{GraphID: "primary", RepoPrefix: "repo-primary", IsPrimary: true},
					{GraphID: "separate", RepoPrefix: "repo-separate"},
				},
				Checkouts: []indexer.CheckoutOverview{
					{
						CheckoutID: "c-primary", RootPath: "/primary", GraphID: "primary",
						LatestViewBuild: &indexer.ViewBuildOverview{GenerationID: 9, GraphID: "separate", State: "ready"},
					},
				},
			},
		}}
		visible := checkoutOverviewInScope(withBuild, map[string]bool{"repo-primary": true}, true)
		require.Len(t, visible.Families, 1)
		require.Len(t, visible.Families[0].Checkouts, 1)
		require.Nil(t, visible.Families[0].Checkouts[0].LatestViewBuild)
		require.NotNil(t, withBuild.Families[0].Checkouts[0].LatestViewBuild)

		unauthorized := checkoutOverviewInScope(withBuild, map[string]bool{"repo-separate": true}, true)
		require.Len(t, unauthorized.Families, 1)
		require.Empty(t, unauthorized.Families[0].Checkouts)
		dropped := dropFamiliesWithoutCheckouts(unauthorized)
		require.Empty(t, dropped.Families)
	})
	after, err := json.Marshal(overview)
	require.NoError(t, err)
	require.Equal(t, original, after, "scoping a response must not mutate the shared catalog snapshot")
}

func TestWorkspaceCheckoutsFacadeCapabilitiesExposeCheckoutAndPathFilters(t *testing.T) {
	f := newCheckoutAdminFixture(t)
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"domain": "workspace", "operation": "checkouts", "detail": "schema",
	}
	result, err := f.srv.handleCapabilities(context.Background(), req)
	require.NoError(t, err)
	out := unmarshalResult(t, result)
	inputSchema := out["input_schema"].(map[string]any)
	properties := inputSchema["properties"].(map[string]any)
	arguments := properties["arguments"].(map[string]any)
	argProps := arguments["properties"].(map[string]any)
	for _, key := range []string{"family", "checkout_id", "path"} {
		prop, ok := argProps[key].(map[string]any)
		require.True(t, ok, "workspace.checkouts schema must expose %s", key)
		require.Equal(t, "string", prop["type"])
	}
}

func TestWorkspaceCheckoutsFacadeFiltersByCheckoutIDAndRejectsUnknownArgs(t *testing.T) {
	f := newCheckoutAdminFixture(t)
	f.quiesce(t)
	ctx := context.Background()

	initial := f.families(t, map[string]any{}).Families[0]
	linked := checkoutNamed(t, initial, "wt")
	commitGen := seedGeneration(t, f.catalog, initial.PrimaryGraphID, linked.CheckoutID, "commit")
	require.NoError(t, f.catalog.UpsertCheckoutRoute(ctx, store_sqlite.CheckoutRoute{
		CheckoutID:         linked.CheckoutID,
		GraphID:            initial.PrimaryGraphID,
		CommitGenerationID: commitGen,
		RouteEpoch:         1,
		State:              store_sqlite.RoutePending,
	}))

	req := mcpgo.CallToolRequest{}
	req.Params.Name = "workspace"
	req.Params.Arguments = map[string]any{
		"operation": "checkouts",
		"arguments": map[string]any{"checkout_id": linked.CheckoutID},
		"output":    map[string]any{"format": "json"},
	}
	res, err := f.srv.handleFacade(ctx, "workspace", req)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError, "workspace.checkouts failed: %+v", res.Content)

	var overview indexer.FamiliesOverview
	require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), &overview))
	require.Len(t, overview.Families, 1)
	require.Len(t, overview.Families[0].Checkouts, 1)
	got := overview.Families[0].Checkouts[0]
	require.Equal(t, linked.CheckoutID, got.CheckoutID)
	require.NotNil(t, got.Route)
	require.Equal(t, commitGen, got.Route.CommitGenerationID)
	require.NotNil(t, got.LatestViewBuild)
	require.Equal(t, commitGen, got.LatestViewBuild.GenerationID)

	badReq := mcpgo.CallToolRequest{}
	badReq.Params.Name = "workspace"
	badReq.Params.Arguments = map[string]any{
		"operation": "checkouts",
		"arguments": map[string]any{"bogus_filter": "x"},
		"output":    map[string]any{"format": "json"},
	}
	badRes, err := f.srv.handleFacade(ctx, "workspace", badReq)
	require.NoError(t, err)
	require.NotNil(t, badRes)
	require.True(t, badRes.IsError)
	var se StructuredError
	require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, badRes.Content)), &se))
	require.Equal(t, ErrCodeInvalidArgument, se.ErrorCode)
	require.Contains(t, se.Message, "bogus_filter")
}
