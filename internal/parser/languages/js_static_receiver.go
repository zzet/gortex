package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// jsStaticConstructorCategory maps exact-case JS/TS constructor spellings
// onto builtin `.static` category owners. Case is load-bearing: a local
// binding named `buffer` must not look like Node's `Buffer`.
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

type jsNamedImport struct {
	path, original string
}

// jsCollectNamedImportLocals records the module and exported name for named
// import bindings (`import { Buffer } from "node:buffer"`, including
// `import { X as Y }`). Default/namespace imports are handled separately
// by the selector→extern path.
func jsCollectNamedImportLocals(importNode *sitter.Node, importPath string, src []byte, into map[string]jsNamedImport) {
	if importNode == nil || into == nil {
		return
	}
	named := jsNamedImportsNode(importNode)
	if named == nil {
		return
	}
	for _, sp := range jsCollectChildren(named, "import_specifier") {
		orig, alias := jsSpecifierNames(sp, src)
		if orig == "" {
			continue
		}
		local := orig
		if alias != "" {
			local = alias
		}
		into[local] = jsNamedImport{path: importPath, original: orig}
	}
}

// jsBareStaticReceiver reports whether receiver is a bare identifier
// spelling (constructor / binding) rather than a chain or call.
func jsBareStaticReceiver(receiver string) bool {
	return receiver != "" && !strings.Contains(receiver, ".") && !strings.Contains(receiver, "(")
}

// stampJSBareStaticReceiver records receiver evidence for the builtin
// classifier and, for known exact-case constructors only, encodes the
// receiver into the unresolved target so same-line Buffer.from /
// Array.from keep distinct edge identities (Meta is outside the logical
// key). Ordinary bare receivers (items.map) keep unresolved::*.method so
// method lookup still runs.
//
//   - named import of a known constructor module → receiver_builtin
//   - unshadowed exact-case global constructor → receiver_builtin
//   - shadowed local/parameter → lexical binding stamp only (ambiguous)
//   - other spellings → receiver_name only (ambiguous for `.static`)
func stampJSBareStaticReceiver(
	edge *graph.Edge,
	receiver, method string,
	scopes *jsScopeCache,
	expr *sitter.Node,
	src []byte,
	namedImports map[string]jsNamedImport,
) {
	if edge == nil || !jsBareStaticReceiver(receiver) || method == "" {
		return
	}
	if edge.Meta == nil {
		edge.Meta = map[string]any{}
	}
	edge.Meta["receiver_name"] = receiver

	// Ordinary bare receivers (items.map, x.helper) only need receiver_name.
	// Lexical stamps belong on known constructors: putting js_lexical_binding
	// on a parameter receiver would exclude the edge from incremental reuse
	// poisoning and prior-binding carry (reusableResolvedEdge /
	// stagePriorBindings both refuse lexical edges).
	cat, knownCtor := jsStaticConstructorCategory[receiver]
	if !knownCtor {
		return
	}
	edge.To = "unresolved::" + receiver + "." + method

	if scopes != nil && expr != nil {
		scopes.stamp(edge, expr, receiver, src)
	}
	switch edge.Meta[graph.JSLexicalBindingMeta] {
	case graph.JSLexicalLocal, graph.JSPendingParameter:
		// Shadowed: spelling alone is not Node-Buffer / Array evidence.
		return
	case graph.JSLexicalRequire:
		if modCat := jsStaticCategoryFromModule(receiver, jsMetaString(edge.Meta, graph.JSLexicalRequireSpecMeta)); modCat != "" {
			edge.Meta["receiver_builtin"] = modCat
		}
		return
	}

	if binding, ok := namedImports[receiver]; ok {
		if modCat := jsStaticCategoryFromModule(receiver, binding.path); modCat != "" {
			edge.Meta["receiver_builtin"] = modCat
		}
		return
	}

	edge.Meta["receiver_builtin"] = cat
}

func jsMetaString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	s, _ := meta[key].(string)
	return s
}

// jsStaticCategoryFromModule maps (local constructor spelling, module
// path) onto a `.static` category when the import is evidence for that
// builtin (e.g. `Buffer` from `node:buffer` / `buffer`).
func jsStaticCategoryFromModule(receiver, modulePath string) string {
	cat, ok := jsStaticConstructorCategory[receiver]
	if !ok {
		return ""
	}
	mod := strings.Trim(strings.TrimSpace(modulePath), `"'`+"`")
	switch cat {
	case "buffer":
		switch mod {
		case "buffer", "node:buffer", "node:buffer/":
			return cat
		}
		return ""
	default:
		// Other constructors are language globals; an import of the same
		// spelling from an arbitrary module is not global evidence.
		return ""
	}
}
