package resolver

import (
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Built-in classifier for unresolved method calls.
//
// When resolveMethodCall can't attribute `x.Method()` to any indexed
// definition, we consult these maps so the flow trace UI can label
// `arr.push(x)` as `builtin::js::array::push` instead of the useless
// "unresolved::*.push". Coverage focuses on methods that actually
// show up in captured flows (String / Array / DOM / Promise / Map /
// Set for JS-family; str / list / dict / set for Python). Go stdlib
// is *not* in these maps — it's attributed via import aliases in
// the parser (see `extractCalls` in internal/parser/languages/golang.go).
//
// Value is a category string used purely for UI grouping. `/` means
// the method name is shared across multiple built-in types and we
// can't disambiguate without receiver-type inference. The UI treats
// anything with a `/` as "multi — take your pick".
//
// Categories ending in `.static` are constructor-bound (Array.from,
// String.fromCharCode, …). applyBuiltinIfKnown refines those with
// named-import / unshadowed-global receiver evidence so Buffer.from
// is not labelled as array.static, and a shadowed or lowercase
// `buffer` binding is left unresolved rather than guessed.

var jsBuiltins = map[string]string{
	// Array
	"push": "array", "pop": "array", "shift": "array", "unshift": "array",
	"splice": "array", "reverse": "array", "sort": "array",
	"map": "array", "filter": "array", "reduce": "array", "reduceRight": "array",
	"forEach": "array", "findIndex": "array", "some": "array", "every": "array",
	"flat": "array", "flatMap": "array", "fill": "array", "copyWithin": "array",

	// Shared (array / string)
	"concat": "array/string", "slice": "array/string",
	"includes": "array/string", "indexOf": "array/string", "lastIndexOf": "array/string",
	"find": "array/string",

	// Array static
	"from": "array.static", "isArray": "array.static", "of": "array.static",

	// String
	"charAt": "string", "charCodeAt": "string", "codePointAt": "string",
	"startsWith": "string", "endsWith": "string",
	"match": "string", "matchAll": "string", "normalize": "string",
	"padStart": "string", "padEnd": "string", "repeat": "string",
	"replace": "string", "replaceAll": "string", "search": "string",
	"split": "string", "substring": "string", "substr": "string",
	"toLowerCase": "string", "toUpperCase": "string",
	"trim": "string", "trimStart": "string", "trimEnd": "string",
	"localeCompare": "string", "at": "string",
	"fromCharCode": "string.static", "fromCodePoint": "string.static",

	// Number
	"toFixed": "number", "toPrecision": "number", "toExponential": "number",
	"parseFloat": "number.static", "parseInt": "number.static",
	"isNaN": "number.static", "isFinite": "number.static", "isInteger": "number.static",

	// JSON (static on the JSON object)
	"parse": "json", "stringify": "json",

	// Object (static on Object)
	"assign": "object", "freeze": "object", "create": "object",
	"getPrototypeOf": "object", "setPrototypeOf": "object",
	"defineProperty": "object", "defineProperties": "object",

	// Map / Set / WeakMap / WeakSet
	"set": "map", "get": "map",
	"has": "map/set", "delete": "map/set", "clear": "map/set", "size": "map/set",
	"add": "set",

	// Shared (array / map / object / set): keys/values/entries
	"keys": "array/map/object", "values": "array/map/object", "entries": "array/map/object",

	// Promise
	"then": "promise", "catch": "promise", "finally": "promise",
	"resolve": "promise.static", "reject": "promise.static",
	"all": "promise.static", "allSettled": "promise.static", "race": "promise.static", "any": "promise.static",

	// DOM — Node / Element
	"querySelector": "dom", "querySelectorAll": "dom",
	"getElementById": "dom", "getElementsByClassName": "dom", "getElementsByTagName": "dom",
	"getAttribute": "dom", "setAttribute": "dom", "removeAttribute": "dom", "hasAttribute": "dom",
	"appendChild": "dom", "removeChild": "dom", "insertBefore": "dom",
	"replaceChild": "dom", "cloneNode": "dom",
	"addEventListener": "dom", "removeEventListener": "dom", "dispatchEvent": "dom",
	"click": "dom", "focus": "dom", "blur": "dom",
	"createElement": "dom", "createTextNode": "dom", "createDocumentFragment": "dom",
	"parseFromString": "dom.DOMParser",
	"contains":        "dom/array/string",

	// console
	"log": "console", "warn": "console", "error": "console", "debug": "console", "info": "console",
}

var pyBuiltins = map[string]string{
	// str
	"startswith": "str", "endswith": "str", "rfind": "str",
	"upper": "str", "lower": "str", "capitalize": "str", "title": "str",
	"strip": "str", "lstrip": "str", "rstrip": "str",
	"format": "str",

	// list
	"append": "list", "extend": "list", "insert": "list",

	// dict
	"setdefault": "dict", "update": "dict",

	// set
	"discard": "set", "union": "set", "intersection": "set",
	"difference": "set", "symmetric_difference": "set",

	// Shared across str/list/dict/set
	"split": "str", "rsplit": "str", "join": "str",
	"replace": "str",
	"remove":  "list/set", "pop": "list/dict/set",
	"index": "list/str", "count": "list/str", "sort": "list", "reverse": "list",
	"get": "dict", "keys": "dict", "values": "dict", "items": "dict",
	"add": "set", "has": "set",
	"find": "str",
}

// Exact-case JS/TS constructor spellings that name a `.static` category.
// Lowercase `buffer` is intentionally absent — that is a local binding,
// not Node's Buffer.
var jsStaticConstructorCategory = map[string]string{
	"Array":          "array",
	"Buffer":         "buffer",
	"String":         "string",
	"Number":         "number",
	"Promise":        "promise",
	"Uint8Array":     "uint8array",
	"Uint16Array":    "uint16array",
	"Uint32Array":    "uint32array",
	"Int8Array":      "int8array",
	"Int16Array":     "int16array",
	"Int32Array":     "int32array",
	"Float32Array":   "float32array",
	"Float64Array":   "float64array",
	"BigInt64Array":  "bigint64array",
	"BigUint64Array": "biguint64array",
}

// classifyBuiltin returns the category for a built-in method name in a
// given language family, if any. Languages are normalised upstream by
// langFromFilePath — "ts" and "js" both query jsBuiltins.
func classifyBuiltin(method, lang string) (string, bool) {
	switch lang {
	case "js", "ts":
		c, ok := jsBuiltins[method]
		return c, ok
	case "py":
		c, ok := pyBuiltins[method]
		return c, ok
	}
	return "", false
}

// classifyBuiltinWithReceiver is classifyBuiltin plus receiver-aware
// refinement for constructor-bound (`.static`) JS/TS methods. A bare
// `from` name-only hit becomes array.static historically; exact-case
// constructor spellings remap; lowercase / unknown spellings refuse.
func classifyBuiltinWithReceiver(method, lang, receiver string) (string, bool) {
	category, ok := classifyBuiltin(method, lang)
	if !ok {
		return "", false
	}
	if lang != "js" && lang != "ts" {
		return category, true
	}
	spelling := stripBuiltinReceiverDecorations(receiver)
	if spelling == "" {
		return refineStaticBuiltin(category, method, receiverEvidence{kind: evidenceNone})
	}
	if cat, ok := jsStaticConstructorCategory[spelling]; ok {
		return refineStaticBuiltin(category, method, receiverEvidence{kind: evidenceTrusted, recv: cat})
	}
	return refineStaticBuiltin(category, method, receiverEvidence{kind: evidenceAmbiguous})
}

type evidenceKind int

const (
	evidenceNone evidenceKind = iota
	evidenceTrusted
	evidenceAmbiguous
)

type receiverEvidence struct {
	kind evidenceKind
	recv string // category owner when trusted (array, buffer, …)
}

// refineStaticBuiltin adjusts or rejects a name-only `.static` category
// using receiver evidence. Missing evidence keeps the historical
// name-only guess; trusted constructor evidence remaps; ambiguous
// spellings (shadowed bindings, lowercase `buffer`, unknown names)
// refuse so we do not label Buffer.from as Array.from.
func refineStaticBuiltin(category, method string, evidence receiverEvidence) (string, bool) {
	if !strings.HasSuffix(category, ".static") {
		return category, true
	}
	switch evidence.kind {
	case evidenceNone:
		return category, true
	case evidenceAmbiguous:
		return "", false
	}
	recv := evidence.recv
	if recv == "" {
		return "", false
	}
	expected := strings.TrimSuffix(category, ".static")
	if recv == expected {
		return category, true
	}
	if remapped := staticBuiltinForReceiver(method, recv); remapped != "" {
		return remapped, true
	}
	return "", false
}

// staticBuiltinForReceiver maps (method, normalised receiver category)
// onto a constructor-specific `.static` category when the name-only
// table would otherwise pick the wrong owner.
func staticBuiltinForReceiver(method, recv string) string {
	switch method {
	case "from":
		switch recv {
		case "array":
			return "array.static"
		case "buffer":
			return "buffer.static"
		case "uint8array", "uint16array", "uint32array",
			"int8array", "int16array", "int32array",
			"float32array", "float64array",
			"bigint64array", "biguint64array":
			return recv + ".static"
		}
	case "of", "isArray":
		if recv == "array" {
			return "array.static"
		}
	case "fromCharCode", "fromCodePoint":
		if recv == "string" {
			return "string.static"
		}
	case "parseFloat", "parseInt", "isNaN", "isFinite", "isInteger":
		if recv == "number" {
			return "number.static"
		}
	case "resolve", "reject", "all", "allSettled", "race", "any":
		if recv == "promise" {
			return "promise.static"
		}
	}
	return ""
}

// stripBuiltinReceiverDecorations removes `typeof ` and generic/array
// suffixes so `typeof Buffer` and `Array<string>` compare as spellings.
// Case is preserved — callers must not lowercase before looking up
// jsStaticConstructorCategory.
func stripBuiltinReceiverDecorations(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "typeof ")
	if i := strings.IndexAny(s, "<["); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// edgeStaticReceiverEvidence picks receiver evidence for `.static`
// builtin classification. Named-import / unshadowed-global extractors
// stamp receiver_builtin; typed stamps use receiver_type; a shadowed
// local/parameter binding is ambiguous; a bare receiver_name without
// trusted evidence is also ambiguous (do not treat `buffer` as Buffer).
func edgeStaticReceiverEvidence(e *graph.Edge) receiverEvidence {
	if e == nil || e.Meta == nil {
		return receiverEvidence{kind: evidenceNone}
	}
	switch e.Meta[graph.JSLexicalBindingMeta] {
	case graph.JSLexicalLocal, graph.JSPendingParameter:
		return receiverEvidence{kind: evidenceAmbiguous}
	}
	if s, _ := e.Meta["receiver_builtin"].(string); s != "" {
		s = stripBuiltinReceiverDecorations(s)
		if cat, ok := jsStaticConstructorCategory[s]; ok {
			return receiverEvidence{kind: evidenceTrusted, recv: cat}
		}
		// Already a category owner (extractor stamps "buffer", not "Buffer").
		return receiverEvidence{kind: evidenceTrusted, recv: strings.ToLower(s)}
	}
	if s, _ := e.Meta["receiver_type"].(string); s != "" {
		spelling := stripBuiltinReceiverDecorations(s)
		if cat, ok := jsStaticConstructorCategory[spelling]; ok {
			return receiverEvidence{kind: evidenceTrusted, recv: cat}
		}
		// Typed evidence that is not a known constructor spelling is
		// still trusted as its lowercase category form when non-empty
		// (e.g. a refined type env entry), but unknown spellings refuse.
		if spelling == "" {
			return receiverEvidence{kind: evidenceNone}
		}
		return receiverEvidence{kind: evidenceAmbiguous}
	}
	if s, _ := e.Meta["receiver_name"].(string); s != "" {
		// Name alone is not enough: lowercase `buffer` and shadowed
		// bindings must stay unresolved. Exact-case globals are only
		// trusted when the extractor also stamped receiver_builtin.
		return receiverEvidence{kind: evidenceAmbiguous}
	}
	return receiverEvidence{kind: evidenceNone}
}

// langFromFilePath infers a language family from a file extension.
// Returns "" when the extension isn't one we classify — callers should
// fall back to the normal Unresolved path in that case.
func langFromFilePath(p string) string {
	switch filepath.Ext(p) {
	case ".js", ".jsx", ".mjs", ".cjs":
		return "js"
	case ".ts", ".tsx", ".mts", ".cts":
		return "ts"
	case ".py":
		return "py"
	}
	return ""
}

// jsOrTSLang reports whether langFromFilePath classified the caller as
// JavaScript or TypeScript. Used to keep JS-only constructor rewrites
// (Buffer.from) off Julia / other languages that share the same dotted
// spelling for module-qualified calls.
func jsOrTSLang(lang string) bool {
	return lang == "js" || lang == "ts"
}

// jsStaticReceiverTarget reports whether an unresolved name is a bare
// constructor.member encoding (`Buffer.from`) produced so same-line
// static calls keep distinct edge identities. Restricted to a single
// dot and an exact-case known constructor left-hand side so unrelated
// dotted names stay on the default resolve path.
func jsStaticReceiverTarget(target string) bool {
	if target == "" || strings.Contains(target, "::") || strings.HasPrefix(target, "*.") {
		return false
	}
	dot := strings.IndexByte(target, '.')
	if dot <= 0 || dot != strings.LastIndexByte(target, '.') || dot+1 >= len(target) {
		return false
	}
	_, ok := jsStaticConstructorCategory[target[:dot]]
	return ok
}

// jsStaticReceiverRewriteOK reports whether an encoded constructor.member
// call (`Buffer.from`) should strip to the member for resolveMethodCall.
// Plain .js/.ts paths qualify via extension. Vue/Svelte/Astro host files
// keep the host extension on FilePath even when the edge came from an
// inline <script> block — those still rewrite when the caller node carries
// extractor provenance Meta["inline_script"]. Non-JS hosts (Julia, …)
// keep the previous module-qualified spelling.
func (r *Resolver) jsStaticReceiverRewriteOK(e *graph.Edge) bool {
	if e == nil {
		return false
	}
	if jsOrTSLang(langFromFilePath(e.FilePath)) {
		return true
	}
	return r.inlineJSHostScriptEdge(e)
}

// inlineJSHostScriptEdge reports whether e was extracted from a JS/TS
// inline script whose recorded FilePath is the host document.
func (r *Resolver) inlineJSHostScriptEdge(e *graph.Edge) bool {
	if e == nil {
		return false
	}
	switch filepath.Ext(e.FilePath) {
	case ".vue", ".svelte", ".astro":
	default:
		return false
	}
	source := r.nodeByID[e.From]
	if source == nil {
		source = r.graph.GetNode(e.From)
	}
	if source == nil || source.Meta == nil {
		return false
	}
	v, _ := source.Meta["inline_script"].(bool)
	return v
}
