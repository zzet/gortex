//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"go/ast"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// analyzeDispatch splits handleAnalyze into the functions each kind's case
// calls and the ones the dispatcher calls for every kind.
func analyzeDispatch(t *testing.T, files map[string]*ast.File) (kinds map[string]map[string]bool, shared map[string]bool) {
	t.Helper()
	kinds, shared = map[string]map[string]bool{}, map[string]bool{}
	names := func(n ast.Node, into map[string]bool, skip ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			if n != nil && n == skip {
				return false
			}
			if sel, ok := n.(*ast.SelectorExpr); ok {
				into[sel.Sel.Name] = true
			}
			if id, ok := n.(*ast.Ident); ok {
				into[id.Name] = true
			}
			return true
		})
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "handleAnalyze" {
				continue
			}
			var dispatch *ast.SwitchStmt
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				// The scope switch above it has a handful of cases.
				if sw, ok := n.(*ast.SwitchStmt); ok && (dispatch == nil || len(sw.Body.List) > len(dispatch.Body.List)) {
					dispatch = sw
				}
				return true
			})
			require.NotNil(t, dispatch)
			for _, stmt := range dispatch.Body.List {
				clause := stmt.(*ast.CaseClause)
				refs := map[string]bool{}
				for _, body := range clause.Body {
					names(body, refs, nil)
				}
				for _, expr := range clause.List {
					kind, ok := argReadString(expr)
					require.True(t, ok)
					kinds[kind] = refs
				}
			}
			names(fn.Body, shared, dispatch)
		}
	}
	return kinds, shared
}

// The published options of a kind must be exactly the ones its handler reads.
// A missing one makes the guard call a working option ignored, and an extra one
// is advertised but does nothing.
func TestAnalyzeKindOptionsMatchHandlers(t *testing.T) {
	fset, files := parsePackageForArgReads(t)
	scan := scanArgReads(fset, files)
	reads := func(refs map[string]bool) map[string]bool {
		depth, _ := scan.reach(&argReadTool{handlerRefs: refs})
		keys := map[string]bool{}
		for fn := range depth {
			for _, site := range scan.reads[fn] {
				if !argReadExemptKey(site.key) {
					keys[site.key] = true
				}
			}
		}
		return keys
	}
	kinds, dispatcher := analyzeDispatch(t, files)
	require.ElementsMatch(t, AnalyzeKinds(), slices.Collect(maps.Keys(kinds)))

	// These narrow or format every kind's answer.
	shared := []string{"compact", "project", "ref", "repo", "scope", "view", "workspace"}
	for _, key := range []string{"project", "ref", "repo", "scope", "workspace"} {
		require.True(t, reads(dispatcher)[key], "the dispatcher must read %s for every kind", key)
	}
	// def_use reads these through symbolIDList, which takes a plain map, so
	// the scan cannot see them.
	unseen := map[string][]string{"def_use": {"id", "ids"}}

	srv := newFullTestServer(t)
	analyze, ok := srv.facades.legacy("analyze")
	require.True(t, ok)
	for _, kind := range AnalyzeKinds() {
		want := append([]string(nil), unseen[kind]...)
		for key := range reads(kinds[kind]) {
			if !slices.Contains(shared, key) {
				want = append(want, key)
			}
		}
		var got []string
		for key := range analyzeKindProperties(kind, analyze.tool.InputSchema.Properties) {
			if !slices.Contains(shared, key) && !argReadExemptKey(key) {
				got = append(got, key)
			}
		}
		require.ElementsMatch(t, want, got, "options of analyze(kind=%s)", kind)
	}
	for kind := range analyzeKindOptions {
		require.Contains(t, kinds, kind)
	}
}

// The table is for what the tool schema leaves out; a repeat could drift.
func TestAnalyzeKindOptionsDoNotRepeatTheSchema(t *testing.T) {
	srv := newFullTestServer(t)
	analyze, _ := srv.facades.legacy("analyze")
	for kind, options := range analyzeKindOptions {
		seen := map[string]bool{}
		for _, option := range options {
			require.NotEmpty(t, option.name, kind)
			require.NotEmpty(t, option.description, "%s.%s", kind, option.name)
			require.False(t, seen[option.name], "%s.%s is listed twice", kind, option.name)
			seen[option.name] = true
			property, declared := analyze.tool.InputSchema.Properties[option.name]
			if !declared {
				continue
			}
			require.False(t, analyzeFieldApplies(kind, property), "the analyze schema already covers %s.%s", kind, option.name)
			require.Equal(t, property.(map[string]any)["type"], option.jsonType, "%s.%s", kind, option.name)
		}
	}
}
