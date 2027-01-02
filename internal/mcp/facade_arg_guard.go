package mcp

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/zzet/gortex/internal/localizationauth"
)

// facadeUndeclaredReads lists the options a legacy handler reads although its
// schema does not declare them. The closed-schema guard never sees the open
// tools here (analyze, explore, review), so the omissions went unnoticed, but
// calling a working option ignored would be worse than saying nothing.
// TestFacadeUndeclaredReadsMatchHandlers derives the same set from the source.
// analyze is not here: its options differ per kind (see analyzeKindOptions).
var facadeUndeclaredReads = map[string][]string{
	"explore":           {"localize", "project", "ref", "scope", "workspace"},
	"get_symbol_source": {"project", "ref", "repo", "scope", "workspace"},
	"read_file":         {"project", "ref", "repo", "scope", "workspace"},
	"review":            {"project", "ref", "workspace"},
}

// facadeIgnoredOptions returns the dotted paths of the request fields that
// neither the dispatcher nor the operation's handler reads. target and to are
// not checked here: an unusable selector is always refused.
func (s *Server) facadeIgnoredOptions(spec facadeOperationSpec, input map[string]any) []string {
	var ignored []string
	forEachFacadeRequestField(input, func(container, field, path string, value any) *mcpgo.CallToolResult {
		if !s.facadeOptionHonored(spec, container, field, path, value) {
			ignored = append(ignored, path)
		}
		return nil
	})
	sort.Strings(ignored)
	return ignored
}

func (s *Server) facadeOptionHonored(spec facadeOperationSpec, container, field, path string, value any) bool {
	if value == nil || field == localizationauth.ArgumentKey || spec.Facade == "analyze" && field == "kind" {
		return true
	}
	if _, shaping := toolArgShapingKeys[field]; shaping {
		return true
	}
	if _, freshness := requestFreshnessArgKeys[field]; freshness {
		return true
	}
	// Clients reuse one output envelope across operations that implement
	// different subsets of the presentation hints.
	if container == "output" && (field == "compact" || field == "summary_only") {
		return true
	}
	if fixed, ok := spec.Fixed[field]; ok {
		// The dispatcher overwrites the caller's value. That only matters
		// when the caller asked for something else.
		return reflect.DeepEqual(fixed, value)
	}
	if s.operationDeclaresField(spec, field) {
		return true
	}
	for _, read := range facadeUndeclaredReads[spec.Legacy] {
		if field == read {
			return true
		}
	}
	// Aliases and compatibility shapes count when they lower into a field the
	// handler declares.
	if s.facadeFieldConsumed(spec, container, field, value) {
		return true
	}
	for _, published := range s.facadePublishedOptions(spec) {
		if path == published {
			return true // read by the dispatcher itself, e.g. options.new_user_task
		}
	}
	if container == "" && facadeZeroValue(value) {
		// One facade schema serves several operations, and strict clients
		// send every top-level field it lists, empty when unused.
		_, listed := facadeToolDefinition(spec.Facade).InputSchema.Properties[field]
		return listed
	}
	return false
}

func facadeZeroValue(value any) bool {
	switch typed := value.(type) {
	case []any:
		return len(typed) == 0
	case map[string]any:
		return len(typed) == 0
	default:
		return reflect.ValueOf(value).IsZero()
	}
}

// facadePublishedOptions lists the fields of the operation's capability schema
// as dotted paths. Building that schema is expensive, so the result is cached
// until another handler is captured.
func (s *Server) facadePublishedOptions(spec facadeOperationSpec) []string {
	if spec.Facade == "session" {
		// Dispatch appends the channel to the operation the schema is
		// published under.
		for _, operation := range []string{"subscribe", "unsubscribe"} {
			if strings.HasPrefix(spec.Operation, operation+"_") {
				spec.Operation = operation
			}
		}
	}
	key := spec.Facade + "." + spec.Operation
	if cached, ok := s.facades.optionPaths.Load(key); ok {
		return cached.([]string)
	}
	schema, _ := s.facadeCapability(spec, "schema")["input_schema"].(map[string]any)
	properties, _ := schema["properties"].(map[string]any)
	paths := make([]string, 0, len(properties))
	for field, raw := range properties {
		if _, freshness := requestFreshnessArgKeys[field]; freshness || field == "operation" {
			continue
		}
		if !isFacadeEnvelopeKey(field) || field == "target" || field == "to" {
			paths = append(paths, field)
			continue
		}
		container, _ := raw.(map[string]any)
		nested, _ := container["properties"].(map[string]any)
		for name := range nested {
			if _, freshness := requestFreshnessArgKeys[name]; freshness {
				continue // accepted on every request
			}
			paths = append(paths, field+"."+name)
		}
	}
	sort.Strings(paths)
	s.facades.optionPaths.Store(key, paths)
	return paths
}

func (s *Server) facadeArgGuardVerdict(spec facadeOperationSpec, req mcpgo.CallToolRequest) (toolArgGuardVerdict, bool) {
	ignored := s.facadeIgnoredOptions(spec, req.GetArguments())
	if len(ignored) == 0 {
		return toolArgGuardVerdict{}, false
	}
	name := spec.Facade + "." + spec.Operation
	if spec.Facade == "analyze" {
		name = fmt.Sprintf("analyze(kind=%s)", spec.Operation)
	}
	return newToolArgGuardVerdict(name, ignored, s.facadePublishedOptions(spec)), true
}

// rejectIgnoredFacadeOptions refuses the call under the reject opt-in.
func (s *Server) rejectIgnoredFacadeOptions(spec facadeOperationSpec, req mcpgo.CallToolRequest) *mcpgo.CallToolResult {
	if toolArgGuardMode() != toolArgGuardReject {
		return nil
	}
	verdict, found := s.facadeArgGuardVerdict(spec, req)
	if !found {
		return nil
	}
	return verdict.refusal()
}

// warnIgnoredFacadeOptions adds the rider to a successful result.
func (s *Server) warnIgnoredFacadeOptions(ctx context.Context, spec facadeOperationSpec, req mcpgo.CallToolRequest, result *mcpgo.CallToolResult) {
	if result == nil || result.IsError || toolArgGuardMode() == toolArgGuardOff {
		return
	}
	if verdict, found := s.facadeArgGuardVerdict(spec, req); found {
		verdict.warn(ctx, result)
	}
}

// callLegacyShape runs a reused name's own handler for a call in the old flat
// shape, under the same guard as the facade operations.
func (s *Server) callLegacyShape(ctx context.Context, name string, req mcpgo.CallToolRequest, handler server.ToolHandlerFunc) (*mcpgo.CallToolResult, error) {
	mode := toolArgGuardMode()
	if mode == toolArgGuardOff {
		return handler(ctx, req)
	}
	verdict, found := s.legacyShapeVerdict(name, req)
	if !found {
		return handler(ctx, req)
	}
	if mode == toolArgGuardReject {
		return verdict.refusal(), nil
	}
	result, err := handler(ctx, req)
	if err == nil {
		verdict.warn(ctx, result)
	}
	return result, err
}

func (s *Server) legacyShapeVerdict(name string, req mcpgo.CallToolRequest) (toolArgGuardVerdict, bool) {
	captured, available := s.facades.legacy(name)
	if !available {
		return toolArgGuardVerdict{}, false
	}
	declared := captured.tool.InputSchema.Properties
	label, valid := name, make(map[string]struct{})
	if name == "analyze" {
		kind := req.GetString("kind", "")
		if AnalyzeKindDescription(kind) == "" {
			return toolArgGuardVerdict{}, false // help, or a kind the handler refuses
		}
		label = fmt.Sprintf("analyze(kind=%s)", kind)
		valid["kind"] = struct{}{}
		for field := range analyzeKindProperties(kind, declared) {
			valid[field] = struct{}{}
		}
	} else {
		for field := range declared {
			valid[field] = struct{}{}
		}
		for _, field := range facadeUndeclaredReads[name] {
			valid[field] = struct{}{}
		}
	}
	var ignored []string
	for field, value := range req.GetArguments() {
		if _, ok := valid[field]; ok || value == nil || field == localizationauth.ArgumentKey {
			continue
		}
		if _, shaping := toolArgShapingKeys[field]; shaping {
			continue
		}
		if _, freshness := requestFreshnessArgKeys[field]; freshness {
			continue
		}
		if _, listed := declared[field]; listed && facadeZeroValue(value) {
			continue // a strict client sends every field the schema lists
		}
		ignored = append(ignored, field)
	}
	if len(ignored) == 0 {
		return toolArgGuardVerdict{}, false
	}
	sort.Strings(ignored)
	return newToolArgGuardVerdict(label, ignored, slices.Sorted(maps.Keys(valid))), true
}
