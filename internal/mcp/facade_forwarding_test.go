//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/localizationauth"
)

const (
	facadeTargetReplacesOption = "target.symbol replaces it: the handler receives the target's id, and the option is not reported"
	facadeKindNotRead          = "the kind that selected the operation; its dedicated handler does not read it"
	facadeLoweredAndPassedOn   = "the dispatcher lowers the selector to the handler's own field and passes the raw key on as well"
	facadeDispatcherAlsoPasses = "read by the dispatcher itself and passed on as well"
)

// facadeOptionsNotForwarded lists the published options that leave the
// arguments a legacy handler receives unchanged. The guard counts each of
// them as honoured, so nothing reports them to the caller. Report-only: an
// entry records today's behaviour, and a change to it is decided on its own.
var facadeOptionsNotForwarded = map[string]string{
	"analyze.co_change options.symbol_id": facadeTargetReplacesOption,
	"analyze.def_use options.id":          facadeTargetReplacesOption,
	"analyze.impact options.id":           facadeTargetReplacesOption,
	"analyze.why options.id":              facadeTargetReplacesOption,
	"explore.task options.continue_task":  "read by the dispatcher to resume the localized task, then removed",
}

// facadeAnsweredWithoutDispatch lists the published options whose call
// succeeds without reaching the handler. Any other call that does not reach
// the handler must be refused, so the caller is told.
var facadeAnsweredWithoutDispatch = map[string]string{}

// facadeForwardedUndeclared lists the keys a legacy handler receives although
// neither its schema nor facadeUndeclaredReads lists them (for analyze, the
// kind's own options). Report-only, like facadeOptionsNotForwarded.
var facadeForwardedUndeclared = map[string]string{
	"analyze.agent_config kind":           facadeKindNotRead,
	"analyze.architecture kind":           facadeKindNotRead,
	"analyze.churn kind":                  facadeKindNotRead,
	"analyze.citation kind":               facadeKindNotRead,
	"analyze.clones kind":                 facadeKindNotRead,
	"analyze.co_change kind":              facadeKindNotRead,
	"analyze.communities kind":            facadeKindNotRead,
	"analyze.contracts kind":              facadeKindNotRead,
	"analyze.coupling kind":               facadeKindNotRead,
	"analyze.extraction kind":             facadeKindNotRead,
	"analyze.health kind":                 facadeKindNotRead,
	"analyze.inspection_catalog kind":     facadeKindNotRead,
	"analyze.inspections kind":            facadeKindNotRead,
	"analyze.knowledge_gaps kind":         facadeKindNotRead,
	"analyze.lint kind":                   facadeKindNotRead,
	"analyze.processes kind":              facadeKindNotRead,
	"analyze.recent_changes kind":         facadeKindNotRead,
	"analyze.replay kind":                 facadeKindNotRead,
	"analyze.surprising_connections kind": facadeKindNotRead,
	"analyze.untested kind":               facadeKindNotRead,
	"analyze.why kind":                    facadeKindNotRead,
	"read.file new_user_task":             facadeDispatcherAlsoPasses,
	"session.subscribe channel":           facadeDispatcherAlsoPasses,
	"session.unsubscribe channel":         facadeDispatcherAlsoPasses,
	"trace.flow to_symbol":                facadeLoweredAndPassedOn,
	"trace.path to_symbol":                facadeLoweredAndPassedOn,
	"trace.taint query":                   facadeLoweredAndPassedOn,
	"trace.taint to_query":                facadeLoweredAndPassedOn,
}

// TestFacadeOptionsReachTheHandler is the runtime side of
// TestFacadeGuardAcceptsEverythingCapabilitiesPublishes, which checks that
// the guard accepts every published option but not that it arrives. Every
// captured legacy handler is replaced with one that records its arguments.
// Each available operation is called through the request middleware with
// its published request_shape, then once more per published option.
//
// An option either changes what the handler receives, is refused with an
// error result, or is listed in facadeOptionsNotForwarded. A call that
// succeeds without reaching the handler is listed in
// facadeAnsweredWithoutDispatch, and a handler that runs more than once for
// one call fails the test. Every key the handler receives outside what it
// declares is listed in facadeForwardedUndeclared. The lists are compared
// exactly, so a new entry or a stale one fails.
func TestFacadeOptionsReachTheHandler(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", FacadeSurfaceVersion)
	srv, _ := setupTestServer(t)
	ctx := context.Background()

	var got map[string]any
	calls := 0
	record := func(_ context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		calls++
		got = cloneArgs(req.GetArguments())
		return mcplib.NewToolResultText("recorded"), nil
	}
	srv.facades.mu.Lock()
	for name, captured := range srv.facades.captured {
		captured.handler = record
		srv.facades.captured[name] = captured
	}
	srv.facades.mu.Unlock()

	operations, options, refused := 0, 0, 0
	notForwarded := map[string]string{}
	answered := map[string]string{}
	undeclared := map[string]string{}
	var problems []string
	for _, facade := range facadeToolNames() {
		handler := srv.wrapToolHandler(func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			return srv.handleFacade(ctx, facade, req)
		})
		call := func(args map[string]any) (*mcplib.CallToolResult, map[string]any, int) {
			req := mcplib.CallToolRequest{}
			req.Params.Name = facade
			req.Params.Arguments = cloneArgs(args)
			calls, got = 0, nil
			res, err := handler(ctx, req)
			require.NoError(t, err, facade)
			require.NotNil(t, res, facade)
			return res, got, calls
		}
		for _, spec := range srv.capabilityOperations(facade) {
			operations++
			name := spec.Facade + "." + spec.Operation
			capability := srv.facadeCapability(spec, "schema")
			base, _ := capability["request_shape"].(map[string]any)
			base = cloneArgs(base)
			if channel, _ := base["channel"].(string); strings.HasPrefix(channel, "<") {
				base["channel"] = facadeSessionChannels[0] // the shape's placeholder names no channel
			}
			schema, _ := capability["input_schema"].(map[string]any)
			properties, _ := schema["properties"].(map[string]any)
			honoured := facadeHandlerFields(srv, spec)

			res, baseGot, n := call(base)
			if n != 1 {
				problems = append(problems, fmt.Sprintf("%s: the published request_shape reached the handler %d times, not once: %.200s", name, n, resultText(res)))
				continue
			}
			noteUndeclared := func(args map[string]any) {
				for key := range args {
					if _, ok := honoured[key]; !ok {
						undeclared[name+" "+key] = ""
					}
				}
			}
			noteUndeclared(baseGot)

			for _, path := range srv.facadePublishedOptions(spec) {
				if path == "target" || path == "to" || path == "channel" || spec.Facade == "analyze" && path == "kind" {
					continue // these choose the operation or its subject
				}
				if path == viewArgName {
					continue // the request middleware validates and removes it before dispatch
				}
				options++
				container, field, nested := strings.Cut(path, ".")
				property := properties[path]
				if nested {
					envelope, _ := properties[container].(map[string]any)
					fields, _ := envelope["properties"].(map[string]any)
					property = fields[field]
				}
				propertySchema, _ := property.(map[string]any)

				// A pinned collision: the handler must receive the target's
				// symbol, in the request_shape call and in every probe.
				key := name + " " + path
				replaced := facadeOptionsNotForwarded[key] == facadeTargetReplacesOption
				requireTarget := func(sent, received map[string]any) {
					target, _ := sent["target"].(map[string]any)
					want, have := target["symbol"], received[field]
					if want == nil || !argsEqual(map[string]any{field: have}, map[string]any{field: want}) {
						problems = append(problems, fmt.Sprintf("%s: %s is listed as replaced by target.symbol, but the handler receives %s=%v, not the target %v", name, path, field, have, want))
					}
				}
				if replaced {
					requireTarget(base, baseGot)
				}

				// Two different values, so a value that happens to equal
				// the example or the default does not look dropped.
				reached, changed, answeredOK := false, false, false
				var optionGot map[string]any
				for _, alternate := range []bool{false, true} {
					args := cloneArgs(base)
					value := facadeProbeValue(propertySchema, alternate)
					if nested {
						envelope, _ := args[container].(map[string]any)
						if envelope == nil {
							envelope = map[string]any{}
						}
						envelope[field] = value
						args[container] = envelope
					} else {
						args[path] = value
					}
					res, received, n := call(args)
					if n > 1 {
						problems = append(problems, fmt.Sprintf("%s: with %s the handler ran %d times for one call", name, path, n))
						continue
					}
					if n == 0 {
						// Not dispatched: the caller must be told, or the
						// option is listed as answered without dispatch.
						if !res.IsError {
							answeredOK = true
						}
						continue
					}
					reached = true
					if replaced {
						requireTarget(args, received)
					}
					if !argsEqual(received, baseGot) {
						changed, optionGot = true, received
						break
					}
				}
				switch {
				case answeredOK:
					answered[key] = ""
				case !reached:
					refused++
				case !changed:
					notForwarded[key] = ""
				default:
					noteUndeclared(optionGot)
				}
			}
		}
	}
	t.Logf("%d operations, %d published options, %d refused, %d answered without dispatch, %d not forwarded, %d undeclared keys forwarded",
		operations, options, refused, len(answered), len(notForwarded), len(undeclared))
	require.Greater(t, operations, 200, "the sweep must cover the real catalogue")
	require.Empty(t, problems)
	facadeRequireSameKeys(t, "facadeOptionsNotForwarded", notForwarded, facadeOptionsNotForwarded)
	facadeRequireSameKeys(t, "facadeAnsweredWithoutDispatch", answered, facadeAnsweredWithoutDispatch)
	facadeRequireSameKeys(t, "facadeForwardedUndeclared", undeclared, facadeForwardedUndeclared)
}

// facadeHandlerFields is what the operation's handler takes: its schema, the
// keys it reads undeclared, or for analyze the kind's own options, plus the
// keys the request middleware and the guard accept on every call.
func facadeHandlerFields(srv *Server, spec facadeOperationSpec) map[string]struct{} {
	legacy, _ := srv.facades.legacy(spec.Legacy)
	properties := legacy.tool.InputSchema.Properties
	if spec.Facade == "analyze" || spec.Legacy == "analyze" {
		properties = analyzeKindProperties(spec.Operation, properties)
	}
	fields := map[string]struct{}{localizationauth.ArgumentKey: {}}
	if spec.Legacy == "analyze" {
		fields["kind"] = struct{}{}
	}
	for key := range properties {
		fields[key] = struct{}{}
	}
	for _, key := range facadeUndeclaredReads[spec.Legacy] {
		fields[key] = struct{}{}
	}
	for key := range toolArgShapingKeys {
		fields[key] = struct{}{}
	}
	for key := range requestFreshnessArgKeys {
		fields[key] = struct{}{}
	}
	return fields
}

func facadeProbeValue(schema map[string]any, alternate bool) any {
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		if alternate && len(enum) > 1 {
			return enum[1]
		}
		return enum[0]
	}
	switch schema["type"] {
	case "boolean":
		return !alternate
	case "integer", "number":
		if alternate {
			return 9
		}
		return 7
	case "array":
		if alternate {
			return []any{"alternate"}
		}
		return []any{"probe"}
	case "object":
		if alternate {
			return map[string]any{"alternate": []any{"alternate"}}
		}
		return map[string]any{"probe": []any{"probe"}}
	default:
		if alternate {
			return "alternate"
		}
		return "probe"
	}
}

func facadeRequireSameKeys(t *testing.T, list string, observed, pinned map[string]string) {
	t.Helper()
	var added, stale []string
	for key := range observed {
		if _, ok := pinned[key]; !ok {
			added = append(added, key)
		}
	}
	for key := range pinned {
		if _, ok := observed[key]; !ok {
			stale = append(stale, key)
		}
	}
	slices.Sort(added)
	slices.Sort(stale)
	require.True(t, len(added) == 0 && len(stale) == 0,
		"%s is out of date.\n  observed but not listed (add with a reason, or fix the forwarding):\n    %s\n  listed but no longer observed (remove):\n    %s",
		list, strings.Join(added, "\n    "), strings.Join(stale, "\n    "))
}
