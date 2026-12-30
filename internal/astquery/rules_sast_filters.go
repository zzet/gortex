package astquery

// PostFilters that drop the safe form of a call or attribute a SAST pattern
// matches by name. They drop a match only when the code shows the safe form;
// a value they cannot judge, such as a variable, keeps the match.

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// phpCurlVerifyNotOn keeps a curl_setopt match unless the value turns the
// check on: true or 1 for VERIFYPEER, 2 for VERIFYHOST, where 1 is not the
// full check on every libcurl version.
func phpCurlVerifyNotOn(qr parser.QueryResult, _ []byte) bool {
	opt, val := qr.Captures["opt"], qr.Captures["val"]
	if opt == nil || val == nil {
		return true
	}
	v := strings.ToLower(strings.Trim(strings.TrimSpace(val.Text), `"'`))
	if opt.Text == "CURLOPT_SSL_VERIFYHOST" {
		return v != "2"
	}
	return v != "true" && v != "1"
}

// pySafeYAMLLoader matches PyYAML's loaders that build only plain values.
var pySafeYAMLLoader = regexp.MustCompile(`^(?:yaml\.)?C?(?:Safe|Base)Loader$`)

// pyYAMLLoaderNotSafe keeps a yaml.load match unless its loader, passed as
// Loader= or as the second argument, is a safe one.
func pyYAMLLoaderNotSafe(qr parser.QueryResult, src []byte) bool {
	args := matchField(qr, "arguments")
	if args == nil {
		return true
	}
	position := 0
	for arg := range args.NamedChildren() {
		switch arg.Type() {
		case "comment":
			continue
		case "keyword_argument":
			name, value := arg.ChildByFieldName("name"), arg.ChildByFieldName("value")
			if name != nil && value != nil && name.Content(src) == "Loader" {
				return !pySafeYAMLLoader.MatchString(value.Content(src))
			}
			continue
		}
		if position++; position == 2 {
			return !pySafeYAMLLoader.MatchString(arg.Content(src))
		}
	}
	return true
}

var jsNoOpener = regexp.MustCompile(`(?i)\b(?:noopener|noreferrer)\b`)

// jsElementAllowsOpener keeps a target="_blank" match unless the same element
// has a rel with noopener or noreferrer, which implies it.
func jsElementAllowsOpener(qr parser.QueryResult, src []byte) bool {
	m := qr.Captures["match"]
	if m == nil || m.Node == nil || m.Node.Parent() == nil {
		return true
	}
	for attr := range m.Node.Parent().NamedChildren() {
		if attr.Type() != "jsx_attribute" {
			continue
		}
		name, value, ok := strings.Cut(attr.Content(src), "=")
		if ok && strings.TrimSpace(name) == "rel" && jsNoOpener.MatchString(value) {
			return false
		}
	}
	return true
}

// rubyOpen3UsesShell keeps an Open3 match unless the program and its arguments
// are passed separately, which starts the program without a shell. A leading
// environment and trailing options are not arguments of the program. The first
// of two words can be an environment unless it is a string.
func rubyOpen3UsesShell(qr parser.QueryResult, _ []byte) bool {
	args := matchField(qr, "arguments")
	if args == nil {
		return true
	}
	words, isFirstString := 0, false
	for arg := range args.NamedChildren() {
		switch arg.Type() {
		case "splat_argument": // *argv
			return false
		case "array": // [program, argv0], in the place of the program
			if words == 0 || words == 1 && !isFirstString {
				return false
			}
		case "comment", "hash", "pair", "hash_splat_argument", "block_argument":
			continue
		case "string":
			if words == 0 {
				isFirstString = true
			}
		}
		words++
	}
	return words < 2 || words == 2 && !isFirstString
}

// javaCertCheck matches the calls that check a certificate, by name. A call
// that checks something else, such as checkNotNull(chain), does not count.
var javaCertCheck = regexp.MustCompile(`^(?:checkValidity|verify|(?:check|verify|validate)\w*(?:Trust|Cert|Chain)\w*)$`)

// javaTrustsAnyCert keeps a checkServerTrusted match unless its body can
// reject the chain: it throws, or calls something that checks a certificate.
func javaTrustsAnyCert(qr parser.QueryResult, src []byte) bool {
	body := qr.Captures["body"]
	return body == nil || body.Node == nil || !javaCanReject(body.Node, src)
}

func javaCanReject(n *sitter.Node, src []byte) bool {
	switch n.Type() {
	case "throw_statement":
		return true
	case "method_invocation":
		if name := n.ChildByFieldName("name"); name != nil && javaCertCheck.MatchString(name.Content(src)) {
			return true
		}
	}
	for child := range n.NamedChildren() {
		if javaCanReject(child, src) {
			return true
		}
	}
	return false
}

// matchField returns a field of the node captured as @match, or nil.
func matchField(qr parser.QueryResult, field string) *sitter.Node {
	m := qr.Captures["match"]
	if m == nil || m.Node == nil {
		return nil
	}
	return m.Node.ChildByFieldName(field)
}
