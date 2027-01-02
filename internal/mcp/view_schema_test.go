//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestViewSelectorSchemaMatchesRuntimeShapes(t *testing.T) {
	srv, _ := setupTestServer(t)
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{"domain": "read", "operation": "file", "detail": "full_schema"}
	result, err := srv.handleCapabilities(context.Background(), req)
	require.NoError(t, err)
	input := unmarshalResult(t, result)["input_schema"].(map[string]any)
	schema := requirePublishedViewSelector(t, input["properties"].(map[string]any))
	worktreePath := t.TempDir()
	valid := map[string]map[string]any{
		"implicit_auto": {},
		"explicit_auto": {"kind": "auto"},
		"base":          {"kind": "base", "graph_id": "graph-1"},
		"worktree":      {"kind": "worktree", "checkout_id": "checkout-1"},
		"worktree_path": {"kind": "worktree", "path": worktreePath},
		"git_ref":       {"kind": "git_ref", "graph_id": "graph-1", "value": "refs/heads/main"},
		"commit":        {"kind": "commit", "value": "0123456789012345678901234567890123456789"},
	}
	for name, value := range valid {
		t.Run("accepts_"+name, func(t *testing.T) {
			require.NoError(t, validateFacadeSchema(schema, value, "$.view"))
			req := mcpgo.CallToolRequest{}
			req.Params.Arguments = map[string]any{"view": value}
			_, err := takeViewSelector(&req)
			require.NoError(t, err)
		})
		t.Run("accepts_freshness_"+name, func(t *testing.T) {
			withFreshness := facadeSchemaMapForTest(t, value)
			withFreshness["require_exact"] = true
			withFreshness["require_fresh"] = true
			withFreshness["freshness_scope"] = "relations"
			withFreshness["wait_deadline"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			require.NoError(t, validateFacadeSchema(schema, withFreshness, "$.view"))
			req := mcpgo.CallToolRequest{}
			req.Params.Arguments = map[string]any{"view": withFreshness}
			_, err := takeViewSelector(&req)
			require.NoError(t, err)
		})
	}
	for name, value := range map[string]map[string]any{
		"freshness_scope_unknown": {"kind": "auto", "freshness_scope": "whole"},
		"require_fresh_string":    {"kind": "auto", "require_fresh": "yes"},
		"wait_deadline_number":    {"kind": "auto", "wait_deadline": 123},
	} {
		t.Run("rejects_freshness_"+name, func(t *testing.T) {
			require.Error(t, validateFacadeSchema(schema, value, "$.view"))
		})
	}

	invalid := map[string]map[string]any{
		"unknown_kind":               {"kind": "snapshot"},
		"base_without_graph":         {"kind": "base"},
		"mixed_identifiers":          {"kind": "worktree", "checkout_id": "checkout-1", "graph_id": "graph-1"},
		"worktree_id_and_path":       {"kind": "worktree", "checkout_id": "checkout-1", "path": worktreePath},
		"worktree_id_and_empty_path": {"kind": "worktree", "checkout_id": "checkout-1", "path": ""},
		"worktree_path_and_empty_id": {"kind": "worktree", "checkout_id": "", "path": worktreePath},
		"worktree_without_identity":  {"kind": "worktree"},
		"auto_with_path":             {"kind": "auto", "path": worktreePath},
		"auto_with_empty_path":       {"kind": "auto", "path": ""},
		"base_with_path":             {"kind": "base", "graph_id": "graph-1", "path": worktreePath},
		"git_ref_with_path":          {"kind": "git_ref", "value": "refs/heads/main", "path": worktreePath},
		"commit_with_path":           {"kind": "commit", "value": "0123456789012345678901234567890123456789", "path": worktreePath},
		"unknown_field":              {"kind": "auto", "branch": "main"},
	}
	for name, value := range invalid {
		t.Run("rejects_"+name, func(t *testing.T) {
			require.Error(t, validateFacadeSchema(schema, value, "$.view"))
			req := mcpgo.CallToolRequest{}
			req.Params.Arguments = map[string]any{"view": value}
			_, err := takeViewSelector(&req)
			require.Error(t, err)
		})
	}
	// Host-specific path semantics are enforced by the runtime parser. The
	// compact facade validator checks schema shapes, not every string constraint.
	for _, path := range []string{"", "worktrees/feature", " " + worktreePath, worktreePath + " "} {
		t.Run("rejects_runtime_path_"+path, func(t *testing.T) {
			req := mcpgo.CallToolRequest{}
			req.Params.Arguments = map[string]any{"view": map[string]any{"kind": "worktree", "path": path}}
			_, err := takeViewSelector(&req)
			require.Error(t, err)
		})
	}
}

func TestViewSelectorPublishedOnEveryToolSchema(t *testing.T) {
	srv, _ := setupTestServer(t)

	srv.facades.mu.RLock()
	legacyNames := make([]string, 0, len(srv.facades.captured))
	legacyTools := make(map[string]mcpgo.Tool, len(srv.facades.captured))
	for name, captured := range srv.facades.captured {
		legacyNames = append(legacyNames, name)
		legacyTools[name] = captured.tool
	}
	srv.facades.mu.RUnlock()
	sort.Strings(legacyNames)
	require.Greater(t, len(legacyNames), 50, "conformance test must cover the registered legacy catalog")
	for _, name := range legacyNames {
		t.Run("legacy/"+name, func(t *testing.T) {
			require.Equal(t, compactViewSelectorSchema(), requirePublishedViewSelector(t, legacyTools[name].InputSchema.Properties))
		})
	}

	for _, name := range facadeToolNames() {
		t.Run("facade/"+name, func(t *testing.T) {
			require.Equal(t, compactViewSelectorSchema(), requirePublishedViewSelector(t, facadeToolDefinition(name).InputSchema.Properties))
		})
		for _, spec := range srv.facades.availableOperations(name) {
			spec := spec
			t.Run("capability/"+name+"."+spec.Operation, func(t *testing.T) {
				capability := srv.facadeCapability(spec, "schema")
				schema := facadeSchemaMapForTest(t, capability["input_schema"])
				published := requirePublishedViewSelector(t, schema["properties"].(map[string]any))
				require.NotContains(t, published, "oneOf")
				require.Contains(t, published["description"], `detail:"full_schema"`)
				require.NoError(t, validateFacadeSchema(published, map[string]any{"kind": "worktree", "checkout_id": "checkout-1"}, "$.view"))
				require.Error(t, validateFacadeSchema(published, map[string]any{"kind": "snapshot"}, "$.view"))
			})
		}
	}
}

func TestCapabilityViewSchemaDetail(t *testing.T) {
	srv, _ := setupTestServer(t)
	call := func(domain, operation, detail string) map[string]any {
		t.Helper()
		req := mcpgo.CallToolRequest{}
		req.Params.Arguments = map[string]any{"domain": domain, "operation": operation, "detail": detail}
		result, err := srv.handleCapabilities(context.Background(), req)
		require.NoError(t, err)
		require.False(t, result.IsError)
		return unmarshalResult(t, result)
	}
	compact := call("read", "file", "schema")
	full := call("read", "file", "full_schema")
	require.Equal(t, compact["request_shape"], full["request_shape"])
	require.NotEqual(t, compact["schema_hash"], full["schema_hash"])
	for _, capability := range []map[string]any{compact, full} {
		schema := capability["input_schema"].(map[string]any)
		raw, err := json.Marshal(schema)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), capability["schema_hash"])
		require.NoError(t, validateFacadeSchema(schema, capability["request_shape"], "$"))
	}
	operations := call("read", "", "schema")["operations"].([]any)
	foundFile := false
	for _, raw := range operations {
		op := raw.(map[string]any)
		schema := op["input_schema"].(map[string]any)
		selector := requirePublishedViewSelector(t, schema["properties"].(map[string]any))
		require.NotContains(t, selector, "oneOf")
		require.Error(t, validateFacadeSchema(selector, map[string]any{"path": 123}, "$.view"))
		require.Error(t, validateFacadeSchema(selector, map[string]any{"branch": "main"}, "$.view"))
		if op["operation"] == "file" {
			foundFile = true
			require.Equal(t, compact["input_schema"], schema)
			require.Equal(t, compact["schema_hash"], op["schema_hash"])
		}
	}
	require.True(t, foundFile)

	for _, detail := range []string{"schema", "full_schema"} {
		for _, operation := range []string{"subscribe", "unsubscribe", "change"} {
			schema := call("session", operation, detail)["input_schema"].(map[string]any)
			selector := requirePublishedViewSelector(t, schema["properties"].(map[string]any))
			err := validateFacadeSchema(selector, map[string]any{"kind": "auto", "require_fresh": true}, "$.view")
			if operation == "change" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		}
	}
}

func TestCapabilityFullSchemaRequiresOneOperation(t *testing.T) {
	srv, _ := setupTestServer(t)
	for _, args := range []map[string]any{
		{"detail": "full_schema", "domain": "read"},
		{"detail": "full_schema", "operation": "file"},
	} {
		req := mcpgo.CallToolRequest{}
		req.Params.Arguments = args
		result, err := srv.handleCapabilities(context.Background(), req)
		require.NoError(t, err)
		require.True(t, result.IsError)
		require.Contains(t, viewResultText(t, result), "domain and operation")
	}
}

func requirePublishedViewSelector(t testing.TB, properties map[string]any) map[string]any {
	t.Helper()
	raw, published := properties[viewArgName]
	require.True(t, published, "schema omitted the universal %q selector", viewArgName)
	schema, ok := raw.(map[string]any)
	require.True(t, ok, "schema published %q as %T", viewArgName, raw)
	return schema
}

// Every public capability schema must accept the documented request-level
// freshness controls wherever dispatch reads them: top level, options or
// arguments envelopes, and inside view. change_session is the one operation
// that refuses them, so its schema must keep rejecting them.
func TestFacadeCapabilitySchemasPublishRequestFreshnessControls(t *testing.T) {
	srv, _ := setupTestServer(t)
	deadline := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	knobs := map[string]any{
		requireExactArgName:   true,
		requireFreshArgName:   true,
		freshnessScopeArgName: "relations",
		waitDeadlineArgName:   deadline,
	}
	checked := 0
	for _, domain := range facadeToolNames() {
		if domain == "capabilities" {
			continue
		}
		for _, spec := range srv.capabilityOperations(domain) {
			if spec.Hidden || domain == "session" && (spec.Operation == "subscribe" || spec.Operation == "unsubscribe") {
				continue
			}
			// Analyze has legacy per-kind tools with their own request shapes;
			// cover two unified analyze kinds to pin the analyze schema path
			// without asserting unrelated legacy request shapes.
			if domain == "analyze" && spec.Operation != "impact" && spec.Operation != "dead_code" {
				continue
			}
			if _, available := srv.facades.legacy(spec.Legacy); !available {
				continue
			}
			t.Run(domain+"."+spec.Operation, func(t *testing.T) {
				capability := srv.facadeCapability(spec, "schema")
				schema := facadeSchemaMapForTest(t, capability["input_schema"])
				request := facadeSchemaMapForTest(t, capability["request_shape"])
				properties, _ := schema["properties"].(map[string]any)
				if !publishRequestFreshnessControls(spec) {
					withFreshness := facadeSchemaMapForTest(t, request)
					for field, value := range knobs {
						withFreshness[field] = value
					}
					require.Error(t, validateFacadeSchema(schema, withFreshness, "$"), "a rejecting operation must not advertise freshness controls")
					withFreshness = facadeSchemaMapForTest(t, request)
					view := map[string]any{"kind": "auto"}
					for field, value := range knobs {
						view[field] = value
					}
					withFreshness[viewArgName] = view
					require.Error(t, validateFacadeSchema(schema, withFreshness, "$"))
					return
				}
				checked++
				for name := range requestFreshnessArgKeys {
					top, ok := properties[name].(map[string]any)
					require.True(t, ok, "top-level freshness %q missing", name)
					require.Contains(t, top, "description", "top-level freshness %q must carry the description", name)
				}
				t.Run("top", func(t *testing.T) {
					args := facadeSchemaMapForTest(t, request)
					for field, value := range knobs {
						args[field] = value
					}
					require.NoError(t, validateFacadeSchema(schema, args, "$"))
				})
				t.Run("view", func(t *testing.T) {
					args := facadeSchemaMapForTest(t, request)
					view := map[string]any{"kind": "auto"}
					for field, value := range knobs {
						view[field] = value
					}
					args[viewArgName] = view
					require.NoError(t, validateFacadeSchema(schema, args, "$"))
					viewSchema := requirePublishedViewSelector(t, properties)
					viewProperties := viewSchema["properties"].(map[string]any)
					for name := range requestFreshnessArgKeys {
						property, ok := viewProperties[name].(map[string]any)
						require.True(t, ok, "view missing freshness %q", name)
						require.NotContains(t, property, "description", "view.%s must stay bare", name)
					}
				})
				for _, containerName := range []string{"options", "arguments"} {
					containerSchema, _ := properties[containerName].(map[string]any)
					if containerSchema == nil {
						continue
					}
					containerProperties, _ := containerSchema["properties"].(map[string]any)
					if containerProperties == nil {
						continue
					}
					for name := range requestFreshnessArgKeys {
						property, ok := containerProperties[name].(map[string]any)
						require.True(t, ok, "%s missing freshness %q", containerName, name)
						require.NotContains(t, property, "description", "%s.%s must stay bare", containerName, name)
					}
					t.Run(containerName, func(t *testing.T) {
						args := facadeSchemaMapForTest(t, request)
						container, _ := args[containerName].(map[string]any)
						if container == nil {
							container = map[string]any{}
						}
						for field, value := range knobs {
							container[field] = value
						}
						args[containerName] = container
						require.NoError(t, validateFacadeSchema(schema, args, "$"))
					})
				}
			})
		}
	}
	require.Greater(t, checked, 100, "the exhaustive freshness schema contract must cover the public catalog")
}

// change.impact, change.verify and change.guards publish no options
// container of their own, yet dispatch accepts a freshness-only options
// envelope on them. Both capability details must therefore publish that
// closed envelope — and only for those three operations.
func TestChangeCapabilitySchemasPublishFreshnessOnlyOptions(t *testing.T) {
	if !acceptsFreshnessOnlyOptions(facadeOperationSpec{Facade: "change", Operation: "impact"}) ||
		!acceptsFreshnessOnlyOptions(facadeOperationSpec{Facade: "change", Operation: "verify"}) ||
		!acceptsFreshnessOnlyOptions(facadeOperationSpec{Facade: "change", Operation: "guards"}) {
		t.Fatal("impact, verify and guards must accept freshness-only options")
	}
	for _, operation := range []string{"detect", "tests", "contract", "api_impact"} {
		require.False(t, acceptsFreshnessOnlyOptions(facadeOperationSpec{Facade: "change", Operation: operation}),
			"%s must not grow a freshness-only options container", operation)
	}

	srv, _ := setupTestServer(t)
	deadline := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	knobs := map[string]any{
		requireExactArgName:   true,
		requireFreshArgName:   true,
		freshnessScopeArgName: "relations",
		waitDeadlineArgName:   deadline,
	}
	for _, operation := range []string{"impact", "verify", "guards"} {
		spec, ok := srv.capabilityOperation("change", operation)
		require.True(t, ok, "change.%s is not registered", operation)
		if _, available := srv.facades.legacy(spec.Legacy); !available {
			t.Skipf("change.%s legacy tool unavailable", operation)
		}
		for _, detail := range []string{"schema", capabilityFullSchema} {
			t.Run(operation+"/"+detail, func(t *testing.T) {
				capability := srv.facadeCapability(spec, detail)
				schema := facadeSchemaMapForTest(t, capability["input_schema"])
				properties, _ := schema["properties"].(map[string]any)
				options, ok := properties["options"].(map[string]any)
				require.True(t, ok, "capability schema omitted the freshness-only options container")
				require.Equal(t, false, options["additionalProperties"], "options must stay closed")
				optionsProperties, _ := options["properties"].(map[string]any)
				require.NotNil(t, optionsProperties, "options properties missing")
				for name := range requestFreshnessArgKeys {
					property, ok := optionsProperties[name].(map[string]any)
					require.True(t, ok, "options missing freshness %q", name)
					require.NotContains(t, property, "description", "options.%s must stay bare", name)
				}
				request := facadeSchemaMapForTest(t, capability["request_shape"])
				container, _ := request["options"].(map[string]any)
				if container == nil {
					container = map[string]any{}
				}
				for field, value := range knobs {
					container[field] = value
				}
				request["options"] = container
				require.NoError(t, validateFacadeSchema(schema, request, "$"),
					"schema must accept the freshness-only options envelope dispatch accepts")
				container["not_a_freshness_control"] = true
				require.Error(t, validateFacadeSchema(schema, request, "$"),
					"options must not open to arbitrary keys")
			})
		}
	}
}

// The full view schema names strict-pair support from the actual per-spec
// allowlist instead of a generic symbol-relations claim repeated everywhere.
func TestViewSelectorFullSchemaNamesStrictSupportPerOperation(t *testing.T) {
	render := func(spec facadeOperationSpec) string {
		raw, err := json.Marshal(viewSelectorSchemaFor(spec, true))
		require.NoError(t, err)
		return string(raw)
	}
	supported := render(facadeOperationSpec{Facade: "relations", Operation: "callers", Legacy: "get_callers"})
	require.Contains(t, supported, "relations.callers")
	require.Contains(t, supported, "can pair require_fresh with require_exact")
	unsupported := render(facadeOperationSpec{Facade: "read", Operation: "file", Legacy: "read_file"})
	require.Contains(t, unsupported, "not supported for this operation")
	require.NotContains(t, unsupported, "relations.callers")
	require.NotContains(t, unsupported, "symbol relation")
}

func TestRequestFreshnessSchemaPropertiesMatchDispatchAllowlist(t *testing.T) {
	for _, withDescriptions := range []bool{true, false} {
		properties := requestFreshnessSchemaProperties(withDescriptions)
		require.Len(t, properties, len(requestFreshnessArgKeys))
		for name := range requestFreshnessArgKeys {
			property, ok := properties[name].(map[string]any)
			require.True(t, ok, "missing schema for %q", name)
			_, hasDescription := property["description"]
			require.Equal(t, withDescriptions, hasDescription, "%s description presence", name)
		}
		for name := range properties {
			_, ok := requestFreshnessArgKeys[name]
			require.True(t, ok, "schema publishes %q outside the dispatch allowlist", name)
		}
	}
	scope := requestFreshnessSchemaProperties(true)[freshnessScopeArgName].(map[string]any)
	require.Equal(t, freshnessScopeValues, scope["enum"])
}

func BenchmarkViewSelectorSchemaBuildAndValidate(b *testing.B) {
	request := map[string]any{"kind": "worktree", "checkout_id": "checkout-1"}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		tool := facadeToolDefinition("search")
		schema := requirePublishedViewSelector(b, tool.InputSchema.Properties)
		if err := validateFacadeSchema(schema, request, "$.view"); err != nil {
			b.Fatal(err)
		}
	}
}
