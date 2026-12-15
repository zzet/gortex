package contracts

import (
	"net/netip"
	"regexp"
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// sameFileURLConstRe matches a simple file-level or local string binding whose
// literal value is an HTTP(S) URL, e.g.:
//
//	BASE_URL = "https://api.exchange.example"
//	const BASE_URL = 'https://api.stripe.com/v1'
//	export const API_BASE: string = "https://api.github.com"
var sameFileURLConstRe = regexp.MustCompile(`(?m)^[ \t]*(?:(?:export|public|private|protected|static|final|readonly|const|let|var|val|pub)[ \t]+)*(?:[A-Za-z_][A-Za-z0-9_.<>\[\]&*]*[ \t]+)?([A-Za-z_][A-Za-z0-9_]*)(?:[ \t]*:[ \t]*[A-Za-z0-9_.:<>\[\]&* |]+)?[ \t]*=[ \t]*["'` + "`" + `](https?://[^"'` + "`" + `\r\n]+)["'` + "`" + `]`)

// tplLeadingIdentRe matches a leading JS/TS template-literal placeholder
// referencing a bare identifier, e.g. `${BASE_URL}/v2/ticker`.
var tplLeadingIdentRe = regexp.MustCompile(`^/?\$\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}`)

// adjacentWrapperTailRe matches a single bare `${ident}` placeholder
// immediately following a base-URL placeholder without a separating slash,
// e.g. the `${path}` tail of `fetch(`${SERVER_URL}${path}`)` — the classic
// HTTP-wrapper shape that InlineWrappers seeds from.
var adjacentWrapperTailRe = regexp.MustCompile(`^\$\{\s*[A-Za-z_][A-Za-z0-9_]*\s*\}$`)

// httpSchemePrefixRe validates an RFC 3986 scheme at the start of a URL.
var httpSchemePrefixRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)

// sameFileURLConsts lazily parses unambiguous same-file HTTP(S) URL string
// constants at most once per file, only when a consumer actually encounters a
// leading placeholder or bare identifier argument.
type sameFileURLConsts struct {
	text   string
	parsed bool
	vals   map[string]string
}

func (c *sameFileURLConsts) lookup(name string) (string, bool) {
	if c == nil || name == "" {
		return "", false
	}
	if !c.parsed {
		c.parsed = true
		c.vals = extractSameFileURLConsts(c.text)
	}
	v, ok := c.vals[name]
	return v, ok
}

// extractSameFileURLConsts scans text for unambiguous HTTP(S) URL string
// constant bindings in the same file. If the same identifier is assigned two
// different URLs, it is dropped rather than guessed.
func extractSameFileURLConsts(text string) map[string]string {
	if !strings.Contains(text, "://") {
		return nil
	}
	var out map[string]string
	var ambiguous map[string]bool
	for _, m := range sameFileURLConstRe.FindAllStringSubmatch(text, -1) {
		name, val := m[1], strings.TrimSpace(m[2])
		if name == "" || name == "string" || name == "str" || val == "" || ambiguous[name] {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		if prev, exists := out[name]; exists && prev != val {
			delete(out, name)
			if ambiguous == nil {
				ambiguous = make(map[string]bool)
			}
			ambiguous[name] = true
			continue
		}
		out[name] = val
	}
	return out
}

// extractHTTPURLHost extracts the lowercase hostname (without port or
// userinfo) from a scheme-bearing URL. Returns "" for relative paths or URLs
// whose authority contains template placeholders (e.g. `https://${HOST}/...`).
func extractHTTPURLHost(raw string) string {
	raw = strings.Trim(raw, " \t\"'`")
	if !httpSchemePrefixRe.MatchString(raw) {
		return ""
	}
	idx := strings.Index(raw, "://")
	if idx < 0 {
		return ""
	}
	rest := raw[idx+3:]
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	if rest == "" || strings.ContainsAny(rest, "${}%<> \t") {
		return ""
	}
	if strings.HasPrefix(rest, "[") {
		if closeIdx := strings.Index(rest, "]"); closeIdx > 1 {
			rest = rest[1:closeIdx]
		} else {
			return ""
		}
	} else if colon := strings.LastIndex(rest, ":"); colon >= 0 {
		rest = rest[:colon]
	}
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(rest)), ".")
}

// hasUnresolvedURLHost reports whether raw starts with a scheme whose
// authority segment contains a template/interpolation placeholder.
func hasUnresolvedURLHost(raw string) bool {
	raw = strings.Trim(raw, " \t\"'`")
	if !httpSchemePrefixRe.MatchString(raw) {
		return false
	}
	idx := strings.Index(raw, "://")
	rest := raw[idx+3:]
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	return strings.ContainsAny(rest, "${}")
}

// isExternalHTTPHost reports whether host looks like an external third-party
// origin rather than a local or in-workspace service.
//
// Single-label hostnames (e.g. `service-b`, `api`), loopback/private IPs,
// localhost, and cluster/internal DNS suffixes (`.local`, `.internal`, `.svc`,
// `.cluster.local`, etc.) return false so intra-workspace calls keep full
// orphan checking.
func isExternalHTTPHost(host string) bool {
	if host == "" {
		return false
	}
	switch host {
	case "localhost", "localhost.localdomain", "host.docker.internal", "gateway.docker.internal":
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return !addr.IsLoopback() && !addr.IsPrivate() &&
			!addr.IsLinkLocalUnicast() && !addr.IsLinkLocalMulticast() && !addr.IsUnspecified()
	}
	if !strings.Contains(host, ".") {
		return false
	}
	for _, suffix := range []string{
		".local", ".localhost", ".internal", ".svc", ".cluster.local",
		".lan", ".home", ".corp", ".intranet", ".localdomain", ".test",
	} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	return true
}

// stampHTTPClientHost records host and external metadata on an HTTP consumer
// contract when the URL carries a concrete host.
func stampHTTPClientHost(meta map[string]any, host string) {
	if host == "" {
		return
	}
	meta["host"] = host
	if isExternalHTTPHost(host) {
		meta["external"] = true
	}
}

// httpConsumerHost returns the lowercased host metadata stamped on an HTTP
// consumer contract, or "" if none was recorded.
func httpConsumerHost(c Contract) string {
	if c.Meta == nil {
		return ""
	}
	host, _ := c.Meta["host"].(string)
	return strings.ToLower(strings.TrimSpace(host))
}

// joinBaseURLAndRest joins a resolved scheme-bearing base URL with a trailing
// path or placeholder fragment. When rest starts with a placeholder or bare
// segment rather than "/", "?", or "#" (e.g. `${API_URL}${path}` where API_URL
// is "https://api.example.com" and path carries a leading slash at runtime), a
// "/" separator is inserted so the tail stays in the path instead of fusing
// into the URL authority.
func joinBaseURLAndRest(base, rest string) string {
	if rest == "" {
		return base
	}
	if strings.HasPrefix(rest, "/") {
		return strings.TrimRight(base, "/") + rest
	}
	if strings.HasPrefix(rest, "?") || strings.HasPrefix(rest, "#") {
		return base + rest
	}
	if strings.HasSuffix(base, "/") {
		return base + rest
	}
	return base + "/" + rest
}

// isValidConstURLFallback checks that a URL dereferenced solely from a
// same-file constant (without any additional path literal at the call site)
// carries a real HTTP route path rather than a bare origin like
// "http://billing-svc:8080" or a filesystem/static-asset path.
func isValidConstURLFallback(rawURL string) bool {
	normPath := NormalizeHTTPPath(rawURL)
	return hasLiteralPathSegment(normPath) &&
		IsLikelyHTTPRouteLiteral(normPath, "") &&
		!IsStaticAssetPath(normPath)
}

// resolveLeadingTemplateURL expands a leading `${IDENT}` placeholder from
// fileConsts when known, and reports whether the URL still has an unresolved
// leading base-URL placeholder (e.g. `${server}/${topic}` or `${API_URL}/v1`).
// Adjacent wrapper templates (`${SERVER_URL}${path}` with no separating slash)
// keep unresolvedBase=false so seedWrappers can still discover and inline the
// wrapper's callers even when SERVER_URL is imported from another file.
func resolveLeadingTemplateURL(raw string, fileConsts *sameFileURLConsts) (resolved string, unresolvedBase bool) {
	trimmed := strings.Trim(raw, " \t\"'`")
	if m := tplLeadingIdentRe.FindStringSubmatchIndex(trimmed); m != nil {
		ident := trimmed[m[2]:m[3]]
		rest := trimmed[m[1]:]
		if val, ok := fileConsts.lookup(ident); ok && val != "" {
			return joinBaseURLAndRest(val, rest), false
		}
		if adjacentWrapperTailRe.MatchString(rest) {
			return trimmed, false
		}
		return trimmed, true
	}
	if loc := tplBasePrefix.FindStringIndex(trimmed); loc != nil {
		rest := trimmed[loc[1]:]
		if adjacentWrapperTailRe.MatchString(rest) {
			return trimmed, false
		}
		return trimmed, true
	}
	return trimmed, false
}

// hasLiteralPathSegment reports whether a normalized HTTP path contains at
// least one concrete (non-empty, non-placeholder) segment. Both "/" and
// parameter-only paths like "/{p1}" return false.
func hasLiteralPathSegment(normPath string) bool {
	for _, seg := range strings.Split(normPath, "/") {
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			continue
		}
		return true
	}
	return false
}

// shouldDropUnresolvedDynamicConsumer reports whether an HTTP consumer URL has
// an unresolved leading host/base placeholder and no concrete path segments
// (e.g. `f"{server}/{topic}"` or a template literal `${url}`), carrying too little route
// identity to report as a missing provider route.
func shouldDropUnresolvedDynamicConsumer(host, normPath string, unresolvedBase bool) bool {
	return host == "" && unresolvedBase && !hasLiteralPathSegment(normPath)
}

// isInterpolationNode reports whether a tree-sitter child node represents an
// interpolation hole inside a template/f-string.
func isInterpolationNode(nodeType string) bool {
	switch nodeType {
	case "interpolation", "template_substitution", "embedded_expression", "string_interpolation":
		return true
	}
	return false
}

// interpolationExprName extracts the bare expression/identifier name from a
// tree-sitter interpolation node such as Python `{BASE_URL}` or `{topic!s}`.
func interpolationExprName(n *sitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	raw := strings.TrimSpace(n.Content(src))
	raw = strings.TrimPrefix(raw, "${")
	raw = strings.TrimPrefix(raw, "#{")
	raw = strings.TrimPrefix(raw, "{")
	raw = strings.TrimSuffix(raw, "}")
	raw = strings.TrimPrefix(raw, "$")
	if idx := strings.IndexAny(raw, ":!"); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.TrimSpace(raw)
}

// resolveInterpolatedClientURL reconstructs an interpolated client-library URL
// string (e.g. Python f-strings `f"{BASE_URL}/v2/ticker"` and
// `f"{server}/{topic}"`) without dropping interpolations or trailing literal
// segments. Returns handled=false for plain non-interpolated strings so callers
// retain ResolveEndpointArg's exact existing behavior.
func resolveInterpolatedClientURL(
	arg *sitter.Node,
	src []byte,
	fileConsts *sameFileURLConsts,
	filePath, repoPrefix string,
	store EndpointConstStore,
) (rawURL string, unresolvedBase bool, handled bool) {
	if arg == nil {
		return "", false, false
	}
	switch arg.Type() {
	case "string", "string_literal", "template_string", "interpolated_string_expression":
	default:
		return "", false, false
	}
	childCount := int(arg.NamedChildCount())
	hasInterp := false
	for i := 0; i < childCount; i++ {
		if ch := arg.NamedChild(i); ch != nil && isInterpolationNode(ch.Type()) {
			hasInterp = true
			break
		}
	}
	if !hasInterp {
		return "", false, false
	}

	var leadResolved string
	hasLeadResolved := false
	var b strings.Builder
	for i := 0; i < childCount; i++ {
		ch := arg.NamedChild(i)
		if ch == nil {
			continue
		}
		switch ch.Type() {
		case "string_content", "string_fragment":
			b.WriteString(ch.Content(src))
		default:
			if !isInterpolationNode(ch.Type()) {
				continue
			}
			expr := interpolationExprName(ch, src)
			if !hasLeadResolved && b.Len() == 0 {
				val := ""
				if expr != "" {
					if v, ok := fileConsts.lookup(expr); ok {
						val = v
					} else if store != nil {
						if v, ok := resolveConstIdentifier(expr, filePath, repoPrefix, store); ok {
							val = v
						}
					}
				}
				if val != "" {
					leadResolved = val
					hasLeadResolved = true
				} else {
					unresolvedBase = true
					if expr == "" {
						expr = "base"
					}
					b.WriteString("${" + expr + "}")
				}
			} else {
				paramName := expr
				if dot := strings.LastIndex(paramName, "."); dot >= 0 {
					paramName = paramName[dot+1:]
				}
				if paramName == "" || !isSimpleParamIdent(paramName) {
					paramName = "param"
				}
				b.WriteString("{" + paramName + "}")
			}
		}
	}
	if hasLeadResolved {
		if b.Len() == 0 && !isValidConstURLFallback(leadResolved) {
			return "", false, true
		}
		return joinBaseURLAndRest(leadResolved, b.String()), false, true
	}
	return b.String(), unresolvedBase, true
}

func isSimpleParamIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			continue
		}
		return false
	}
	return true
}
