package mcp

import (
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"
)

// aliasCanonicals maps a hallucinated / mistyped MCP parameter name to the
// canonical Gortex parameter name(s) an agent most likely intended. A
// rewrite only fires when exactly one candidate is a real, not-yet-set
// parameter of the tool being called (see resolveParamAlias), so a
// multi-target entry resolves itself against the tool's actual schema.
var aliasCanonicals = map[string][]string{
	// identifier
	"symbol":    {"id"},
	"symbol_id": {"id"},
	"symbolid":  {"id"},
	"node":      {"id"},
	"node_id":   {"id"},
	"target":    {"id"},
	// file path
	"file":      {"path"},
	"filepath":  {"path"},
	"file_path": {"path"},
	"filename":  {"path"},
	// query / search text
	"q":       {"query"},
	"search":  {"query"},
	"text":    {"query"},
	"term":    {"query"},
	"keyword": {"query"},
	// `pattern` only resolves to `query` on tools that have no real `pattern`
	// parameter (search_symbols / search_text). On search_ast / grep_results /
	// ctx_grep — where `pattern` is a real parameter — it is never treated as
	// unknown, so the alias is inert there.
	"pattern": {"query"},
	// edit payloads
	"new_body":    {"new_string", "new_source", "content"},
	"new_content": {"new_string", "new_source", "content"},
	"body":        {"content", "new_string", "new_source"},
	"old_body":    {"old_string", "old_source"},
	"replacement": {"new_string", "new_source"},
	// task / instruction
	"prompt":      {"task"},
	"goal":        {"task"},
	"instruction": {"task"},
}

// listPluralAliases maps, per tool, the plural spelling of a parameter that
// already takes a comma-separated list to that parameter: a plural sent to it
// means the same list. It is per tool because aliasCanonicals applies to every
// tool, and on most tools the singular takes one value, so a global entry
// would rename paths into a single file path. The edit-distance matcher no
// longer makes these renames, since paths, kinds and languages are names
// other tools declare.
var listPluralAliases = map[string]map[string]string{
	"analyze":          {"languages": "language"},
	"explore":          {"paths": "path"},
	"export_context":   {"paths": "path"},
	"find_declaration": {"kinds": "kind"},
	"find_files":       {"paths": "path"},
	"search_symbols":   {"kinds": "kind", "paths": "path"},
	"search_text":      {"paths": "path"},
	"smart_context":    {"paths": "path"},
	"winnow_symbols":   {"kinds": "kind"},
}

// aliasScope is what the alias matcher knows beyond the tool's own
// parameters. The zero value knows nothing more.
type aliasScope struct {
	// declared reports whether some registered tool declares a lower-cased
	// key. Such a key is a real parameter name, not a typo, so the
	// edit-distance matcher leaves it alone.
	declared func(string) bool
	// plurals is the tool's entry in listPluralAliases.
	plurals map[string]string
}

// paramRewrite records one applied alias rewrite, for debug logging.
type paramRewrite struct{ from, to string }

// toolParams is the parameter surface a tool really declares: parameter name
// to the JSON Schema type it advertises ("" when the schema leaves the type
// unspecified).
type toolParams map[string]string

func (p toolParams) declares(name string) bool {
	_, ok := p[name]
	return ok
}

// accepts reports whether value could plausibly be what the named parameter
// expects. Shape compatibility is a hard precondition for a rewrite, not a
// nicety: moving an object into a string parameter does not produce a wrong
// answer loudly, it produces one silently — the handler's stringArg read
// yields "" and it runs exactly as though the argument had never been sent.
// That is the fail-open shape this guard exists to prevent, so a candidate
// whose declared type cannot hold the value is rejected rather than guessed
// at. It is also what keeps the public envelope containers (target, options,
// source, guard, …) from being renamed into unrelated scalar fields.
func (p toolParams) accepts(name string, value any) bool {
	declared, ok := p[name]
	if !ok {
		return false
	}
	switch declared {
	case "object":
		_, isObject := value.(map[string]any)
		return isObject
	case "array":
		switch value.(type) {
		case []any, []string:
			return true
		default:
			return false
		}
	case "":
		// An unspecified schema type still may not swallow a container:
		// every canonical in aliasCanonicals is a scalar field, and a
		// typo-matched candidate is at best a guess.
		return !isContainerValue(value)
	default:
		// string / number / integer / boolean: scalars only. Cross-scalar
		// coercion stays permitted — mcp-go already tolerates it.
		return !isContainerValue(value)
	}
}

func isContainerValue(value any) bool {
	switch value.(type) {
	case map[string]any, []any, []string, []map[string]any:
		return true
	default:
		return false
	}
}

// reconcileArgKeys rewrites, in place, argument keys that are not real
// parameters of the tool to their canonical names. A key is rewritten
// only when it confidently resolves to exactly one real, not-yet-supplied
// parameter that can hold the supplied value. Returns the rewrites applied.
func reconcileArgKeys(args map[string]any, real toolParams) []paramRewrite {
	return reconcileScopedArgKeys(args, real, aliasScope{})
}

// reconcileScopedArgKeys is reconcileArgKeys with what the matcher knows
// beyond the tool's own parameters (see aliasScope).
func reconcileScopedArgKeys(args map[string]any, real toolParams, scope aliasScope) []paramRewrite {
	if len(args) == 0 || len(real) == 0 {
		return nil
	}
	var unknown []string
	for k := range args {
		if !real.declares(k) {
			unknown = append(unknown, k)
		}
	}
	var rewrites []paramRewrite
	for _, k := range unknown {
		target := resolveParamAlias(k, real, args, scope)
		if target == "" {
			continue
		}
		args[target] = args[k]
		delete(args, k)
		rewrites = append(rewrites, paramRewrite{from: k, to: target})
	}
	return rewrites
}

// resolveParamAlias returns the canonical parameter name key was most
// likely meant to be, or "" when there is no confident single match. A
// candidate qualifies only if it is a real parameter of the tool, is not
// already present in args (so an explicit value is never displaced), and
// declares a type that can hold the value being moved.
func resolveParamAlias(key string, real toolParams, args map[string]any, scope aliasScope) string {
	keyLower := strings.ToLower(strings.TrimSpace(key))
	candidates := map[string]struct{}{}
	for _, c := range aliasCanonicals[keyLower] {
		candidates[c] = struct{}{}
	}
	if c, ok := scope.plurals[keyLower]; ok {
		candidates[c] = struct{}{}
	}
	// Edit-distance typo match against the tool's real parameters.
	realName := scope.declared != nil && scope.declared(keyLower)
	for r := range real {
		if len(r) < 4 {
			continue // too short to typo-match safely
		}
		// A key that some registered tool declares is a real name, not a
		// typo, so it is renamed only through aliasCanonicals above: source
		// is two edits from force, and track_repository used to take
		// another tool's source as force. listPluralAliases names the
		// plurals that stay.
		if realName {
			continue
		}
		candidate := strings.ToLower(r)
		if invertsMeaning(keyLower, candidate) {
			continue
		}
		if distinctScopeSelectors(keyLower, candidate) {
			continue
		}
		if d := levenshtein(keyLower, candidate); d > 0 && d <= 2 {
			candidates[r] = struct{}{}
		}
	}
	var viable []string
	for c := range candidates {
		if !real.accepts(c, args[key]) {
			continue
		}
		if _, present := args[c]; present {
			continue
		}
		viable = append(viable, c)
	}
	if len(viable) == 1 {
		return viable[0]
	}
	return ""
}

// opposedAffixes are the parameter-name affix pairs that negate each other.
// Each pair is exactly two edits apart in several of its instances, which is
// precisely the distance the typo matcher accepts.
var opposedAffixes = [][2]string{
	{"include_", "exclude_"},
	{"enable_", "disable_"},
	{"with_", "without_"},
	{"allow_", "deny_"},
	{"min_", "max_"},
	{"first_", "last_"},
	{"before_", "after_"},
	{"start_", "end_"},
	{"source_", "sink_"},
	{"from_", "to_"},
}

// invertsMeaning reports whether two parameter names are opposites sharing a
// stem — include_tests / exclude_tests, min_score / max_score — rather than one
// being a typo of the other. The edit-distance matcher cannot tell the
// difference: "include" and "exclude" differ by two substitutions, the same
// budget a genuine typo gets. Accepting the match hands the handler the exact
// negation of what the caller asked for, and the response looks ordinary — a
// filtered-out set reads exactly like an unfiltered one. A caller who really
// meant the opposite parameter can always spell it; a caller who meant what
// they typed must never be silently inverted.
func invertsMeaning(key, candidate string) bool {
	if key == candidate {
		return false
	}
	for _, pair := range opposedAffixes {
		for _, ordered := range [][2]string{{pair[0], pair[1]}, {pair[1], pair[0]}} {
			one, other := ordered[0], ordered[1]
			if strings.HasPrefix(key, one) && strings.HasPrefix(candidate, other) &&
				strings.TrimPrefix(key, one) == strings.TrimPrefix(candidate, other) {
				return true
			}
			if strings.HasSuffix(key, "_"+strings.TrimSuffix(one, "_")) &&
				strings.HasSuffix(candidate, "_"+strings.TrimSuffix(other, "_")) &&
				strings.TrimSuffix(key, "_"+strings.TrimSuffix(one, "_")) ==
					strings.TrimSuffix(candidate, "_"+strings.TrimSuffix(other, "_")) {
				return true
			}
		}
	}
	return false
}

// scopeSelectorKeys name different scopes, not spellings of one: ref is a
// reference tag, repo a repository prefix. "ref" is two edits from "repo", so
// the typo matcher used to rewrite a lone ref into repo on a tool that
// declares only repo, before the guard could report or refuse it (#2289).
var scopeSelectorKeys = map[string]struct{}{
	"repo": {}, "project": {}, "ref": {}, "workspace": {}, "scope": {},
}

// distinctScopeSelectors reports whether key and candidate are two different
// scope selectors, which the typo matcher must never map onto each other.
func distinctScopeSelectors(key, candidate string) bool {
	if key == candidate {
		return false
	}
	_, keyIsSelector := scopeSelectorKeys[key]
	_, candidateIsSelector := scopeSelectorKeys[candidate]
	return keyIsSelector && candidateIsSelector
}

// levenshtein computes the edit distance between two short strings.
func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

// declaredParamNames is the set of parameter names, lower-cased, that the
// tools registered through prepareTool declare. The alias matcher consults it
// so that one tool's real parameter is never taken for a typo of another's.
type declaredParamNames struct {
	mu    sync.RWMutex
	names map[string]struct{}
}

// recordDeclaredParams adds tool's parameter names to the server's set.
func (s *Server) recordDeclaredParams(tool mcp.Tool) {
	if len(tool.InputSchema.Properties) == 0 {
		return
	}
	s.paramNames.mu.Lock()
	defer s.paramNames.mu.Unlock()
	if s.paramNames.names == nil {
		s.paramNames.names = make(map[string]struct{})
	}
	for k := range tool.InputSchema.Properties {
		s.paramNames.names[strings.ToLower(k)] = struct{}{}
	}
}

// isDeclaredParamName reports whether some registered tool declares key.
func (s *Server) isDeclaredParamName(key string) bool {
	s.paramNames.mu.RLock()
	defer s.paramNames.mu.RUnlock()
	_, ok := s.paramNames.names[strings.ToLower(key)]
	return ok
}

// toolParamNames returns the real parameters declared by the named tool's
// input schema keyed by name, each carrying its declared JSON Schema type
// ("" when the schema omits one). Returns nil when the tool or its schema is
// unknown.
func (s *Server) toolParamNames(toolName string) toolParams {
	if s == nil || s.mcpServer == nil {
		return nil
	}
	st := s.mcpServer.GetTool(toolName)
	if st == nil {
		return nil
	}
	props := st.Tool.InputSchema.Properties
	if len(props) == 0 {
		return nil
	}
	out := make(toolParams, len(props))
	for k, raw := range props {
		declared := ""
		if property, ok := raw.(map[string]any); ok {
			declared, _ = property["type"].(string)
		}
		out[k] = declared
	}
	return out
}

// reconcileToolParams tolerates hallucinated / mistyped parameter names on
// an incoming tool call: any argument key that is not a real parameter of
// the tool but confidently resolves to one is rewritten in place before
// the handler reads arguments. A no-op when every key is already valid.
func (s *Server) reconcileToolParams(req *mcp.CallToolRequest) {
	if req == nil {
		return
	}
	args, ok := req.Params.Arguments.(map[string]any)
	if !ok || len(args) == 0 {
		return
	}
	real := s.toolParamNames(req.Params.Name)
	if len(real) == 0 {
		return
	}
	scope := aliasScope{declared: s.isDeclaredParamName, plurals: listPluralAliases[req.Params.Name]}
	for _, rw := range reconcileScopedArgKeys(args, real, scope) {
		if s.logger != nil {
			s.logger.Debug("tool_param_alias: accepted aliased parameter",
				zap.String("tool", req.Params.Name),
				zap.String("from", rw.from),
				zap.String("to", rw.to))
		}
	}
}
