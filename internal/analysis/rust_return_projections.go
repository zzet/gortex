package analysis

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/rustparams"
	"github.com/zzet/gortex/internal/query"
)

// checkRustReturnProjections verifies a changed Rust return type against
// the field/index/tuple/?/await projections call sites actually apply
// to the returned value. The parser stamps each call edge with the
// chains it observed (Meta["rust_projection"], one "step,step;ctx" per
// line); stored bindings are followed within their scope. A chain is a
// definite caller mismatch only when the new type's shape — walked in
// step with the old type's — proves the projection impossible (a
// resolved struct without the field, a shorter tuple, a non-indexable
// or non-Result new type). Anything the graph cannot resolve is
// reported unknown, never guessed from a name.
func (r *VerifyResult) checkRustReturnProjections(g graph.Reader, node *graph.Node, stored, proposed string, imports map[string]string) {
	if strings.TrimSpace(stored) == "" || strings.TrimSpace(proposed) == "" || strings.TrimSpace(stored) == strings.TrimSpace(proposed) {
		return
	}
	// Collect consumer evidence first: with no stamped projection at
	// any call site there is nothing to check, and no signature needs
	// parsing for this feature.
	type consumer struct {
		edge       *graph.Edge
		stamp      string
		incomplete bool
	}
	var consumers []consumer
	for _, e := range g.GetInEdges(node.ID) {
		if e.Kind != graph.EdgeCalls || query.IsSpeculativeUsageEdge(e) || query.IsSuppressibleUsageNameMatch(e) {
			continue
		}
		stamp, _ := e.Meta["rust_projection"].(string)
		incomplete, _ := e.Meta["rust_projection_incomplete"].(bool)
		if stamp == "" && !incomplete {
			continue
		}
		consumers = append(consumers, consumer{e, stamp, incomplete})
		if len(consumers) > MaxVerifiedCallers {
			break
		}
	}
	if len(consumers) == 0 {
		return
	}
	oldType, oldAsync, oldOK := rustparams.ParseReturnSignature(stored, imports)
	newType, newAsync, newOK := rustparams.ParseReturnSignature(proposed, imports)
	if !oldOK || !newOK {
		r.addUnknown(fmt.Sprintf("%s: Rust return type unknown; projection compatibility unverified", node.ID))
		return
	}
	if oldType.Key == newType.Key && oldAsync == newAsync {
		return
	}
	if len(consumers) > MaxVerifiedCallers {
		r.addUnknown(fmt.Sprintf("%s: Rust return projection verification incomplete after %d call sites", node.ID, MaxVerifiedCallers))
		consumers = consumers[:MaxVerifiedCallers]
	}
	checker := newRustProjectionChecker(g, node, imports)
	checker.oldAsync, checker.newAsync = oldAsync, newAsync
	for _, consumer := range consumers {
		e := consumer.edge
		caller := g.GetNode(e.From)
		mismatch, unknownAt := checker.checkStamp(oldType, newType, consumer.stamp)
		switch {
		case mismatch != "":
			if caller == nil {
				r.addUnknown(fmt.Sprintf("%s: Rust return projection verification incomplete: caller unresolved at %s:%d", node.ID, e.From, e.Line))
				continue
			}
			r.Violations = append(r.Violations, ContractViolation{
				SymbolID: caller.ID, Name: caller.Name, FilePath: caller.FilePath, Line: e.Line,
				Kind:        "caller_mismatch",
				Description: mismatch + " in " + node.ID,
				RepoPrefix:  caller.RepoPrefix,
			})
		case consumer.incomplete:
			r.addUnknown(fmt.Sprintf("%s: Rust return projection evidence incomplete at %s:%d", node.ID, e.From, e.Line))
		case unknownAt != "":
			r.addUnknown(fmt.Sprintf("%s: Rust return projection %s compatibility unknown at %s:%d", node.ID, unknownAt, e.From, e.Line))
		}
	}
}

type rustProjectionChecker struct {
	g       graph.Reader
	callee  *graph.Node
	imports map[string]string

	oldAsync bool
	newAsync bool

	typeCache   map[string]*rustparams.ProjectionType
	resolveMemo map[string]*graph.Node
	fieldsMemo  map[string]rustFieldsResult
}

type rustFieldsResult struct {
	fields   map[string]string
	resolved bool
	isStruct bool
}

func newRustProjectionChecker(g graph.Reader, callee *graph.Node, imports map[string]string) *rustProjectionChecker {
	return &rustProjectionChecker{
		g: g, callee: callee, imports: imports,
		typeCache:   map[string]*rustparams.ProjectionType{},
		resolveMemo: map[string]*graph.Node{},
		fieldsMemo:  map[string]rustFieldsResult{},
	}
}

func (c *rustProjectionChecker) parseFieldType(text string) *rustparams.ProjectionType {
	if parsed, ok := c.typeCache[text]; ok {
		return parsed
	}
	parsed, ok := rustparams.ParseTypeText(text, c.imports)
	if !ok {
		parsed = nil
	}
	c.typeCache[text] = parsed
	return parsed
}

type rustProjectionStep struct {
	kind  string // f field, t tuple index, i index, ?, await, *
	name  string // field name / tuple index digits
	index int    // literal index, -1 when not a literal
}

func parseRustProjectionStamp(stamp string) []struct {
	steps []rustProjectionStep
	ctx   byte
} {
	var chains []struct {
		steps []rustProjectionStep
		ctx   byte
	}
	for _, line := range strings.Split(stamp, "\n") {
		chainPart, ctxPart, found := strings.Cut(line, ";")
		if !found || chainPart == "" {
			continue
		}
		ctx := byte('u')
		if ctxPart == "d" {
			ctx = 'd'
		}
		var steps []rustProjectionStep
		ok := true
		for _, raw := range strings.Split(chainPart, ",") {
			switch {
			case raw == "?" || raw == "await" || raw == "*":
				steps = append(steps, rustProjectionStep{kind: raw, index: -1})
			case strings.HasPrefix(raw, "f:") && len(raw) > 2:
				steps = append(steps, rustProjectionStep{kind: "f", name: raw[2:], index: -1})
			case strings.HasPrefix(raw, "t:") && rustStampTupleIndex(raw[2:]):
				steps = append(steps, rustProjectionStep{kind: "t", name: raw[2:], index: -1})
			case raw == "i":
				steps = append(steps, rustProjectionStep{kind: "i", index: -1})
			case strings.HasPrefix(raw, "i:"):
				n, err := strconv.Atoi(raw[2:])
				if err != nil {
					ok = false
				} else {
					steps = append(steps, rustProjectionStep{kind: "i", index: n})
				}
			default:
				ok = false
			}
			if !ok {
				break
			}
		}
		if ok && len(steps) > 0 {
			chains = append(chains, struct {
				steps []rustProjectionStep
				ctx   byte
			}{steps, ctx})
		}
	}
	return chains
}

// rustStampTupleIndex reports whether a stamped tuple index parses as
// a plain non-negative decimal (the parser only emits digit spellings).
func rustStampTupleIndex(s string) bool {
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil
}

// checkStamp returns a definite mismatch message, or the first chain
// whose compatibility could not be proven.
func (c *rustProjectionChecker) checkStamp(oldType, newType *rustparams.ProjectionType, stamp string) (mismatch, unknown string) {
	render := func(steps []rustProjectionStep) string {
		var parts []string
		for _, s := range steps {
			switch s.kind {
			case "f":
				parts = append(parts, "."+s.name)
			case "t":
				parts = append(parts, "."+s.name)
			case "i":
				if s.index >= 0 {
					parts = append(parts, fmt.Sprintf("[%d]", s.index))
				} else {
					parts = append(parts, "[]")
				}
			default:
				parts = append(parts, s.kind)
			}
		}
		return strings.Join(parts, "")
	}
	chains := parseRustProjectionStamp(stamp)
	// Asyncness is part of the return shape: stored signatures spell
	// the output type directly, so an async change is invisible to the
	// type walk unless a chain actually awaits.
	if c.oldAsync != c.newAsync {
		awaited := func(steps []rustProjectionStep) bool {
			for _, s := range steps {
				if s.kind == "await" {
					return true
				}
			}
			return false
		}
		if c.newAsync {
			// Async added: the value is now a future. A chain that
			// does not await first projects the future itself,
			// which has no fields, indices, or ? propagation.
			for _, chain := range chains {
				if len(chain.steps) > 0 && chain.steps[0].kind != "await" {
					return fmt.Sprintf("return changed from %s to %s: projection %s no longer valid (now async; the value is a future and needs .await first)", oldType.Key, newType.Key, render(chain.steps)), ""
				}
			}
		} else {
			// Async removed: an awaited chain loses its future.
			var firstAwaited []rustProjectionStep
			for _, chain := range chains {
				if !awaited(chain.steps) {
					continue
				}
				if c.knownNonFuture(newType) {
					return fmt.Sprintf("return changed from %s to %s: projection %s no longer valid (no longer async; %s is not a future)", oldType.Key, newType.Key, render(chain.steps), newType.Key), ""
				}
				if firstAwaited == nil {
					firstAwaited = chain.steps
				}
			}
			if firstAwaited != nil {
				return "", render(firstAwaited) + " (asyncness changed)"
			}
			if len(chains) > 0 {
				return "", render(chains[0].steps) + " (asyncness changed)"
			}
		}
	}
	for _, chain := range chains {
		desc, verdict := c.walk(oldType, newType, chain.steps, chain.ctx)
		switch verdict {
		case rustProjMismatch:
			if mismatch == "" {
				mismatch = fmt.Sprintf("return changed from %s to %s: projection %s no longer valid (%s)", oldType.Key, newType.Key, render(chain.steps), desc)
			}
		case rustProjUnknown:
			if unknown == "" {
				unknown = render(chain.steps) + " (" + desc + ")"
			}
		}
		if mismatch != "" {
			return mismatch, ""
		}
	}
	return "", unknown
}

// hasTraitImpl reports whether the graph shows an `impl <trait> for
// <candidate>` edge (unresolved::<trait> or a resolved trait node).
func (c *rustProjectionChecker) hasTraitImpl(candidate *graph.Node, trait string) bool {
	if candidate == nil {
		return false
	}
	for _, e := range c.g.GetOutEdges(candidate.ID) {
		if e.Kind != graph.EdgeImplements {
			continue
		}
		if target := c.g.GetNode(e.To); target != nil && target.Name == trait {
			return true
		}
		last := e.To
		if i := strings.LastIndex(last, "::"); i >= 0 {
			last = last[i+2:]
		}
		if last == trait {
			return true
		}
	}
	return false
}

// knownNonFuture reports whether a type provably cannot be awaited:
// primitives, tuples, collections, Result/Option, and resolved
// structs/enums with no Future impl in the graph.
func (c *rustProjectionChecker) knownNonFuture(t *rustparams.ProjectionType) bool {
	t = rustDerefType(t)
	if t == nil {
		return false
	}
	switch t.Kind {
	case "tuple", "array", "slice":
		return true
	case "named":
		switch t.Head {
		case "Vec", "Option", "Result":
			return true
		}
		if rustPrimitiveHeads[t.Head] {
			return true
		}
		if candidate := c.resolveType(t); candidate != nil {
			flavor, _ := candidate.Meta["type_flavor"].(string)
			if flavor == "struct" || flavor == "enum" {
				return !c.hasTraitImpl(candidate, "Future")
			}
			if flavor == "alias" {
				if expanded := c.expandAlias(t, 0); expanded != nil && expanded != t {
					return c.knownNonFuture(expanded)
				}
			}
		}
	}
	return false
}

type rustProjVerdict int

const (
	rustProjOK rustProjVerdict = iota
	rustProjMismatch
	rustProjUnknown
)

var rustPrimitiveHeads = map[string]bool{
	"u8": true, "u16": true, "u32": true, "u64": true, "u128": true, "usize": true,
	"i8": true, "i16": true, "i32": true, "i64": true, "i128": true, "isize": true,
	"f32": true, "f64": true, "bool": true, "char": true, "str": true, "String": true,
	"unit": true, "!": true,
}

func rustParenUnwrap(t *rustparams.ProjectionType) *rustparams.ProjectionType {
	for t != nil && t.Kind == "paren" {
		t = t.Inner
	}
	return t
}

func rustBoxInner(t *rustparams.ProjectionType) *rustparams.ProjectionType {
	if t != nil && t.Kind == "named" && t.Head == "Box" && len(t.Args) == 1 {
		return t.Args[0]
	}
	return nil
}

// rustDerefType unwraps the wrappers Rust auto-derefs for field and
// index access (references, pointers, parens, Box) without consuming a
// projection step. Vec/String deref to slices only under an explicit *.
func rustDerefType(t *rustparams.ProjectionType) *rustparams.ProjectionType {
	for t != nil {
		switch t.Kind {
		case "paren", "ref", "ptr":
			t = t.Inner
		default:
			if inner := rustBoxInner(t); inner != nil {
				t = inner
				continue
			}
			return t
		}
	}
	return nil
}

func (c *rustProjectionChecker) walk(oldT, newT *rustparams.ProjectionType, steps []rustProjectionStep, ctx byte) (string, rustProjVerdict) {
	if oldT == nil || newT == nil {
		return "return type unresolved", rustProjUnknown
	}
	if oldT.Key == newT.Key {
		return "", rustProjOK
	}
	if len(steps) == 0 {
		if ctx == 'd' {
			return "", rustProjOK // the value (or its error) is consumed, the payload discarded
		}
		return fmt.Sprintf("type changed from %s to %s", oldT.Key, newT.Key), rustProjUnknown
	}
	step, rest := steps[0], steps[1:]
	switch step.kind {
	case "f":
		return c.walkField(oldT, newT, step.name, rest, ctx)
	case "t":
		k, _ := strconv.Atoi(step.name)
		return c.walkTupleIndex(oldT, newT, k, step.name, rest, ctx)
	case "i":
		return c.walkIndex(oldT, newT, step.index, rest, ctx)
	case "?":
		return c.walkTry(oldT, newT, rest, ctx)
	case "await":
		return c.walkAwait(oldT, newT, rest, ctx)
	case "*":
		oldD, newD := rustExplicitDeref(oldT), rustExplicitDeref(newT)
		if oldD == nil || newD == nil {
			return fmt.Sprintf("dereference of %s", oldT.Key), rustProjUnknown
		}
		return c.walk(oldD, newD, rest, ctx)
	}
	return "unrecognized projection step", rustProjUnknown
}

func rustExplicitDeref(t *rustparams.ProjectionType) *rustparams.ProjectionType {
	t = rustParenUnwrap(t)
	if t == nil {
		return nil
	}
	switch t.Kind {
	case "ref", "ptr":
		return t.Inner
	case "named":
		if inner := rustBoxInner(t); inner != nil {
			return inner
		}
	}
	return nil
}

func (c *rustProjectionChecker) walkField(oldT, newT *rustparams.ProjectionType, name string, rest []rustProjectionStep, ctx byte) (string, rustProjVerdict) {
	o := c.expandAlias(rustDerefType(oldT), 0)
	n := c.expandAlias(rustDerefType(newT), 0)
	if o == nil || n == nil {
		return "field receiver alias expansion unproven", rustProjUnknown
	}
	if n.Kind == "named" && (n.Head == "Option" || n.Head == "Result") && c.resolveType(n) == nil {
		return fmt.Sprintf("%s has no field %q", n.Key, name), rustProjMismatch
	}
	if n.Kind == "tuple" {
		return fmt.Sprintf("tuples have no field %q", name), rustProjMismatch
	}
	if o.Kind == "tuple" {
		return fmt.Sprintf("field %q on the old tuple type is unproven", name), rustProjUnknown
	}
	if !rustFieldable(n) {
		if rustKnownNonFieldable(n, c) {
			return fmt.Sprintf("%s has no field %q", n.Key, name), rustProjMismatch
		}
		return fmt.Sprintf("field %q on %s is unproven", name, n.Key), rustProjUnknown
	}
	if !rustFieldable(o) {
		return fmt.Sprintf("field %q on the old type %s is unproven", name, o.Key), rustProjUnknown
	}
	oldFields, oldResolved, oldStruct := c.fieldsOf(o, 0)
	newFields, newResolved, newStruct := c.fieldsOf(n, 0)
	if !newResolved {
		return fmt.Sprintf("fields of %s are not in the graph", n.Head), rustProjUnknown
	}
	if !newStruct {
		if oldResolved && !oldStruct {
			return fmt.Sprintf("field %q on %s is unproven", name, n.Head), rustProjUnknown
		}
		if c.hasTraitImpl(c.resolveType(n), "Deref") {
			return fmt.Sprintf("field %q on %s may come through Deref", name, n.Head), rustProjUnknown
		}
		return fmt.Sprintf("%s has no field %q", n.Head, name), rustProjMismatch
	}
	oldType, oldHas := oldFields[name]
	if !oldHas {
		if !oldResolved || !oldStruct {
			return fmt.Sprintf("field %q on the old type %s is unproven", name, o.Head), rustProjUnknown
		}
		return fmt.Sprintf("field %q did not exist on %s", name, o.Head), rustProjUnknown
	}
	newFieldType, newHas := newFields[name]
	if !newHas {
		if c.hasTraitImpl(c.resolveType(n), "Deref") {
			return fmt.Sprintf("field %q on %s may come through Deref", name, n.Head), rustProjUnknown
		}
		return fmt.Sprintf("%s has no field %q", n.Head, name), rustProjMismatch
	}
	return c.walkFieldTypes(oldType, newFieldType, name, o, n, rest, ctx)
}

func (c *rustProjectionChecker) walkFieldTypes(oldType, newType, name string, oldUsage, newUsage *rustparams.ProjectionType, rest []rustProjectionStep, ctx byte) (string, rustProjVerdict) {
	oldParsed := c.substituteUsage(oldUsage, c.parseFieldType(oldType))
	newParsed := c.substituteUsage(newUsage, c.parseFieldType(newType))
	if oldParsed == nil || newParsed == nil {
		if ctx == 'd' && len(rest) == 0 {
			return "", rustProjOK // field existence is proven; its payload is discarded
		}
		return fmt.Sprintf("field %q type is unproven", name), rustProjUnknown
	}
	return c.walk(oldParsed, newParsed, rest, ctx)
}

func rustFieldable(t *rustparams.ProjectionType) bool {
	return t.Kind == "named" && !rustPrimitiveHeads[t.Head] && t.Head != "Vec"
}

func rustKnownNonFieldable(t *rustparams.ProjectionType, c *rustProjectionChecker) bool {
	switch t.Kind {
	case "tuple", "array", "slice":
		return true
	case "named":
		if rustPrimitiveHeads[t.Head] {
			return true
		}
		if (t.Head == "Vec" || t.Head == "Option" || t.Head == "Result") && c.resolveType(t) == nil {
			return true
		}
		if _, resolved, isStruct := c.fieldsOf(t, 0); resolved && !isStruct {
			return true
		}
	}
	return false
}

func (c *rustProjectionChecker) walkTupleIndex(oldT, newT *rustparams.ProjectionType, k int, name string, rest []rustProjectionStep, ctx byte) (string, rustProjVerdict) {
	o := c.expandAlias(rustDerefType(oldT), 0)
	n := c.expandAlias(rustDerefType(newT), 0)
	if o == nil || n == nil {
		return "tuple index receiver alias expansion unproven", rustProjUnknown
	}
	if n.Kind == "tuple" {
		if k >= len(n.Elems) {
			return fmt.Sprintf("tuple index %s out of range for %d-element %s", name, len(n.Elems), n.Key), rustProjMismatch
		}
		if o.Kind != "tuple" {
			return fmt.Sprintf("tuple index %s type changed from %s", name, o.Key), rustProjUnknown
		}
		if k >= len(o.Elems) {
			return fmt.Sprintf("tuple index %s did not exist on %s", name, o.Key), rustProjUnknown
		}
		return c.walk(o.Elems[k], n.Elems[k], rest, ctx)
	}
	if n.Kind == "named" && !rustPrimitiveHeads[n.Head] {
		oldFields, oldResolved, oldStruct := c.fieldsOf(o, 0)
		newFields, newResolved, newStruct := c.fieldsOf(n, 0)
		if newResolved && newStruct {
			newFieldType, newHas := newFields[name]
			oldFieldType, oldHas := oldFields[name]
			if !newHas {
				if !oldResolved || !oldStruct || !oldHas || c.hasTraitImpl(c.resolveType(n), "Deref") {
					return fmt.Sprintf("tuple index %s on %s is unproven", name, n.Head), rustProjUnknown
				}
				return fmt.Sprintf("%s has no field %s", n.Head, name), rustProjMismatch
			}
			if !oldResolved || !oldStruct || !oldHas {
				return fmt.Sprintf("tuple index %s on the old type %s is unproven", name, o.Head), rustProjUnknown
			}
			return c.walkFieldTypes(oldFieldType, newFieldType, name, o, n, rest, ctx)
		}
		return fmt.Sprintf("tuple index %s on %s is unproven", name, n.Key), rustProjUnknown
	}
	if rustKnownNonFieldable(n, c) || n.Kind == "array" || n.Kind == "slice" {
		return fmt.Sprintf("%s has no tuple field %s", n.Key, name), rustProjMismatch
	}
	return fmt.Sprintf("tuple index %s on %s is unproven", name, n.Key), rustProjUnknown
}

// rustIndexElem returns the element type indexing produces and whether
// that is proven ("never" = the type is known not to be indexable).
func rustIndexElem(t *rustparams.ProjectionType) (*rustparams.ProjectionType, string) {
	t = rustDerefType(t)
	if t == nil {
		return nil, "unknown"
	}
	switch t.Kind {
	case "array", "slice":
		if t.Elem != nil {
			return t.Elem, "known"
		}
		return nil, "unknown"
	case "tuple":
		return nil, "never"
	case "named":
		switch t.Head {
		case "Vec":
			if len(t.Args) > 0 {
				return t.Args[0], "known"
			}
		case "String":
			return &rustparams.ProjectionType{Key: "u8", Kind: "named", Head: "u8", Path: "u8", Len: -1}, "known"
		case "HashMap", "BTreeMap":
			if len(t.Args) >= 2 {
				return t.Args[1], "known"
			}
		case "Box":
			if inner := rustBoxInner(t); inner != nil {
				return rustIndexElem(inner)
			}
		}
		if rustPrimitiveHeads[t.Head] {
			return nil, "never"
		}
	}
	return nil, "unknown"
}

func (c *rustProjectionChecker) walkIndex(oldT, newT *rustparams.ProjectionType, index int, rest []rustProjectionStep, ctx byte) (string, rustProjVerdict) {
	oldT = c.expandAlias(oldT, 0)
	newT = c.expandAlias(newT, 0)
	if oldT == nil || newT == nil {
		return "index receiver alias expansion unproven", rustProjUnknown
	}
	n := rustDerefType(newT)
	if n != nil && n.Kind == "array" && n.Len >= 0 && index >= n.Len {
		if o := rustDerefType(oldT); o != nil && o.Kind == "array" && o.Len >= 0 && index >= o.Len {
			return fmt.Sprintf("index %d did not exist on %s", index, o.Key), rustProjUnknown
		}
		return fmt.Sprintf("index %d out of range for %s", index, n.Key), rustProjMismatch
	}
	elemNew, stateNew := rustIndexElem(newT)
	if stateNew == "never" {
		return fmt.Sprintf("%s is not indexable", newT.Key), rustProjMismatch
	}
	elemOld, stateOld := rustIndexElem(oldT)
	if stateOld == "never" {
		return fmt.Sprintf("indexing the old type %s is unproven", oldT.Key), rustProjUnknown
	}
	if stateNew != "known" || stateOld != "known" {
		return fmt.Sprintf("index element of %s is unproven", newT.Key), rustProjUnknown
	}
	return c.walk(elemOld, elemNew, rest, ctx)
}

type rustTryState int

const (
	rustTryUnknown rustTryState = iota
	rustTryNever
	rustTryKnown
)

// tryInner returns the Ok/Some payload type and, for Result, the error
// type (nil when the spelling carries none, read as ()).
func (c *rustProjectionChecker) tryInner(t *rustparams.ProjectionType, depth int) (*rustparams.ProjectionType, *rustparams.ProjectionType, rustTryState, string) {
	t = rustParenUnwrap(t)
	if t == nil || depth > 4 {
		return nil, nil, rustTryUnknown, ""
	}
	switch t.Kind {
	case "tuple", "array", "slice":
		return nil, nil, rustTryNever, ""
	case "named":
		switch t.Head {
		case "Result", "Option":
			if len(t.Args) > 0 {
				var errType *rustparams.ProjectionType
				if t.Head == "Result" && len(t.Args) > 1 {
					errType = t.Args[1]
				}
				return t.Args[0], errType, rustTryKnown, t.Head
			}
			return nil, nil, rustTryUnknown, ""
		case "Vec":
			return nil, nil, rustTryNever, ""
		}
		if rustPrimitiveHeads[t.Head] {
			return nil, nil, rustTryNever, ""
		}
		if candidate := c.resolveType(t); candidate != nil {
			flavor, _ := candidate.Meta["type_flavor"].(string)
			switch flavor {
			case "alias":
				if target, _ := candidate.Meta["aliases"].(string); target != "" {
					if parsed := c.parseFieldType(target); parsed != nil {
						sub := c.substituteFor(candidate, t.Args, parsed)
						if sub == nil {
							return nil, nil, rustTryUnknown, ""
						}
						return c.tryInner(sub, depth+1)
					}
				}
			case "struct", "enum":
				return nil, nil, rustTryNever, ""
			}
		}
	}
	return nil, nil, rustTryUnknown, ""
}

func rustErrorKey(t *rustparams.ProjectionType) string {
	if t == nil {
		return "()"
	}
	return t.Key
}

func (c *rustProjectionChecker) walkTry(oldT, newT *rustparams.ProjectionType, rest []rustProjectionStep, ctx byte) (string, rustProjVerdict) {
	oldInner, oldErr, oldState, oldHead := c.tryInner(oldT, 0)
	newInner, newErr, newState, newHead := c.tryInner(newT, 0)
	if newState == rustTryNever {
		return fmt.Sprintf("? requires a Result or Option, not %s", newT.Key), rustProjMismatch
	}
	if oldState == rustTryNever {
		return fmt.Sprintf("? on the old type %s is unproven", oldT.Key), rustProjUnknown
	}
	if oldState != rustTryKnown || newState != rustTryKnown {
		return fmt.Sprintf("? propagation for %s is unproven", newT.Key), rustProjUnknown
	}
	if oldHead != newHead {
		return fmt.Sprintf("? propagation changed from %s to %s", oldHead, newHead), rustProjUnknown
	}
	if oldHead == "Result" && rustErrorKey(oldErr) != rustErrorKey(newErr) {
		return fmt.Sprintf("? error type changed from %s to %s; From conversion unproven", rustErrorKey(oldErr), rustErrorKey(newErr)), rustProjUnknown
	}
	return c.walk(oldInner, newInner, rest, ctx)
}

func rustFutureOutput(t *rustparams.ProjectionType) *rustparams.ProjectionType {
	t = rustDerefType(t)
	if t == nil {
		return nil
	}
	if t.Item != nil {
		return t.Item
	}
	if inner := rustBoxInner(t); inner != nil {
		return rustFutureOutput(inner)
	}
	if t.Kind == "named" && (t.Head == "Pin" || t.Head == "Box") && len(t.Args) > 0 {
		return rustFutureOutput(t.Args[0])
	}
	return nil
}

func (c *rustProjectionChecker) walkAwait(oldT, newT *rustparams.ProjectionType, rest []rustProjectionStep, ctx byte) (string, rustProjVerdict) {
	oldOut, newOut := rustFutureOutput(oldT), rustFutureOutput(newT)
	switch {
	case oldOut != nil && newOut != nil:
		return c.walk(oldOut, newOut, rest, ctx)
	case oldOut == nil && newOut == nil:
		// Async functions store the output type directly; .await is
		// transparent against both signature types.
		return c.walk(oldT, newT, rest, ctx)
	default:
		return fmt.Sprintf("await output of %s is unproven", newT.Key), rustProjUnknown
	}
}

// typeParamsOf returns a declaration's type parameter names in
// declaration order. indexed is false when the graph does not prove
// the order (older indexes without rust_tparam_index, duplicates, or
// gaps); the names are still returned for mention detection.
func (c *rustProjectionChecker) typeParamsOf(candidate *graph.Node) (names []string, indexed bool) {
	if candidate == nil {
		return nil, true
	}
	type param struct {
		name  string
		index int
		ok    bool
		line  int
		col   int
	}
	var params []param
	seen := map[string]bool{}
	for _, e := range c.g.GetInEdges(candidate.ID) {
		if e.Kind != graph.EdgeMemberOf {
			continue
		}
		pn := c.g.GetNode(e.From)
		if pn == nil || pn.Kind != graph.KindGenericParam || pn.Name == "" || seen[pn.Name] {
			continue
		}
		seen[pn.Name] = true
		idx, ok := rustTparamIndex(pn)
		params = append(params, param{name: pn.Name, index: idx, ok: ok, line: pn.StartLine, col: pn.StartColumn})
	}
	if len(params) == 0 {
		return nil, true
	}
	indexed = true
	used := map[int]bool{}
	for _, p := range params {
		if !p.ok || p.index < 0 || p.index >= len(params) || used[p.index] {
			indexed = false
		}
		used[p.index] = true
	}
	if !indexed {
		// Fall back to declaration spans: generic-param nodes carry
		// their declaring positions, which order strictly unless the
		// index predates column recording (all-zero columns).
		slices.SortFunc(params, func(a, b param) int {
			if a.line != b.line {
				return a.line - b.line
			}
			return a.col - b.col
		})
		strict := true
		for i := 1; i < len(params); i++ {
			if params[i].line < params[i-1].line || params[i].line == params[i-1].line && params[i].col <= params[i-1].col {
				strict = false
			}
		}
		if strict && !(params[0].col == 0 && len(params) > 1 && params[0].line == params[1].line) {
			for i, p := range params {
				params[i].index = i
				params[i].ok = true
			}
			indexed = true
		} else {
			for _, p := range params {
				names = append(names, p.name)
			}
			return names, false
		}
	}
	names = make([]string, len(params))
	for _, p := range params {
		names[p.index] = p.name
	}
	return names, true
}

func rustTparamIndex(node *graph.Node) (int, bool) {
	switch v := node.Meta["rust_tparam_index"].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), v == float64(int(v))
	}
	return 0, false
}

func rustMentionsParam(t *rustparams.ProjectionType, names map[string]bool) bool {
	if t == nil || len(names) == 0 {
		return false
	}
	if t.Kind == "named" && len(t.Args) == 0 && names[t.Head] {
		return true
	}
	for _, arg := range t.Args {
		if rustMentionsParam(arg, names) {
			return true
		}
	}
	for _, elem := range t.Elems {
		if rustMentionsParam(elem, names) {
			return true
		}
	}
	return rustMentionsParam(t.Elem, names) || rustMentionsParam(t.Inner, names) || rustMentionsParam(t.Item, names)
}

func rustStructuralKey(t *rustparams.ProjectionType) string {
	if t == nil {
		return "?"
	}
	var b strings.Builder
	var write func(*rustparams.ProjectionType)
	write = func(x *rustparams.ProjectionType) {
		if x == nil {
			b.WriteString("?")
			return
		}
		switch x.Kind {
		case "named":
			b.WriteString(x.Path)
			if len(x.Args) > 0 {
				b.WriteString("<")
				for i, arg := range x.Args {
					if i > 0 {
						b.WriteString(",")
					}
					write(arg)
				}
				b.WriteString(">")
			}
		case "tuple":
			b.WriteString("(")
			for i, elem := range x.Elems {
				if i > 0 {
					b.WriteString(",")
				}
				write(elem)
			}
			b.WriteString(")")
		case "array":
			b.WriteString("[")
			write(x.Elem)
			b.WriteString(";")
			if x.Len >= 0 {
				b.WriteString(strconv.Itoa(x.Len))
			}
			b.WriteString("]")
		case "slice":
			b.WriteString("[")
			write(x.Elem)
			b.WriteString("]")
		case "ref":
			b.WriteString("&")
			write(x.Inner)
		case "ptr":
			b.WriteString("*const ")
			write(x.Inner)
		case "paren":
			write(x.Inner)
		default:
			b.WriteString(x.Key)
		}
		if x.Item != nil {
			b.WriteString("#")
			write(x.Item)
		}
	}
	write(t)
	return b.String()
}

func rustSubstituteType(t *rustparams.ProjectionType, subst map[string]*rustparams.ProjectionType) (*rustparams.ProjectionType, bool) {
	if t == nil {
		return nil, false
	}
	if t.Kind == "named" && len(t.Args) == 0 && t.Item == nil {
		if rep, ok := subst[t.Head]; ok {
			return rep, true
		}
	}
	out := *t
	if len(out.Args) > 0 {
		out.Args = slices.Clone(out.Args)
	}
	if len(out.Elems) > 0 {
		out.Elems = slices.Clone(out.Elems)
	}
	changed := false
	mapOne := func(child *rustparams.ProjectionType) *rustparams.ProjectionType {
		next, did := rustSubstituteType(child, subst)
		if did {
			changed = true
		}
		return next
	}
	for i, arg := range out.Args {
		out.Args[i] = mapOne(arg)
	}
	for i, elem := range out.Elems {
		out.Elems[i] = mapOne(elem)
	}
	out.Elem = mapOne(out.Elem)
	out.Inner = mapOne(out.Inner)
	out.Item = mapOne(out.Item)
	if changed {
		out.Key = rustStructuralKey(&out)
	}
	return &out, changed
}

// substituteFor replaces a declaration's type parameters in parsed
// with the usage's actual arguments. It returns nil when parsed
// mentions a parameter whose argument (or declared order) is unproven.
func (c *rustProjectionChecker) substituteFor(candidate *graph.Node, args []*rustparams.ProjectionType, parsed *rustparams.ProjectionType) *rustparams.ProjectionType {
	if parsed == nil {
		return nil
	}
	names, indexed := c.typeParamsOf(candidate)
	if len(names) == 0 {
		return parsed
	}
	subst := map[string]*rustparams.ProjectionType{}
	unavailable := map[string]bool{}
	for i, name := range names {
		if indexed && i < len(args) {
			subst[name] = args[i]
		} else {
			unavailable[name] = true
		}
	}
	if rustMentionsParam(parsed, unavailable) {
		return nil
	}
	out, _ := rustSubstituteType(parsed, subst)
	return out
}

func (c *rustProjectionChecker) substituteUsage(usage, parsed *rustparams.ProjectionType) *rustparams.ProjectionType {
	if parsed == nil || usage == nil {
		return parsed
	}
	return c.substituteFor(c.resolveType(usage), usage.Args, parsed)
}

// expandAlias follows alias declarations with substitution applied.
// It returns nil when an alias target mentions a parameter whose
// argument is unproven.
func (c *rustProjectionChecker) expandAlias(t *rustparams.ProjectionType, depth int) *rustparams.ProjectionType {
	if t == nil || depth > 4 || t.Kind != "named" {
		return t
	}
	candidate := c.resolveType(t)
	if candidate == nil {
		return t
	}
	flavor, _ := candidate.Meta["type_flavor"].(string)
	if flavor != "alias" {
		return t
	}
	target, _ := candidate.Meta["aliases"].(string)
	if target == "" {
		return t
	}
	parsed := c.parseFieldType(target)
	if parsed == nil {
		return t
	}
	sub := c.substituteFor(candidate, t.Args, parsed)
	if sub == nil {
		return nil
	}
	return c.expandAlias(sub, depth+1)
}

// fieldsOf resolves a named type to its declared fields (name -> field
// type text) when the graph proves the declaration. resolved=false
// means the graph does not know the type. struct=false with
// resolved=true means a known non-struct (enum).
func (c *rustProjectionChecker) fieldsOf(t *rustparams.ProjectionType, depth int) (map[string]string, bool, bool) {
	if t == nil || depth > 4 || t.Kind != "named" {
		return nil, false, false
	}
	if rustPrimitiveHeads[t.Head] || t.Head == "Vec" || t.Head == "!" {
		return nil, false, false
	}
	if depth == 0 {
		if cached, ok := c.fieldsMemo[t.Key]; ok {
			return cached.fields, cached.resolved, cached.isStruct
		}
	}
	candidate := c.resolveType(t)
	if candidate == nil {
		return nil, false, false
	}
	flavor, _ := candidate.Meta["type_flavor"].(string)
	switch flavor {
	case "alias":
		target, _ := candidate.Meta["aliases"].(string)
		if target == "" {
			return nil, false, false
		}
		parsed := c.parseFieldType(target)
		if parsed == nil {
			return nil, false, false
		}
		sub := c.substituteFor(candidate, t.Args, parsed)
		if sub == nil {
			return nil, false, false
		}
		return c.fieldsOf(sub, depth+1)
	case "enum":
		return map[string]string{}, true, false
	case "struct":
		fields := c.structFields(candidate)
		c.fieldsMemo[t.Key] = rustFieldsResult{fields, true, true}
		return fields, true, true
	}
	// Hand-built or flavorless declarations: field nodes prove a struct.
	fields := c.structFields(candidate)
	if len(fields) > 0 {
		c.fieldsMemo[t.Key] = rustFieldsResult{fields, true, true}
		return fields, true, true
	}
	return nil, false, false
}

func (c *rustProjectionChecker) structFields(candidate *graph.Node) map[string]string {
	fields := map[string]string{}
	for _, e := range c.g.GetInEdges(candidate.ID) {
		if e.Kind != graph.EdgeMemberOf {
			continue
		}
		field := c.g.GetNode(e.From)
		if field == nil || field.Kind != graph.KindField {
			continue
		}
		fieldType, _ := field.Meta["field_type"].(string)
		fields[field.Name] = fieldType
	}
	return fields
}

// resolveType finds the graph declaration a named type refers to. A
// candidate is evidence only when the signature's own spelling singles
// it out: a qualified path or an import expansion matching its module
// path, or a bare name defined at the callee's file root (or its
// module). A lone same-name declaration in an unrelated file or
// module is never borrowed.
func (c *rustProjectionChecker) resolveType(t *rustparams.ProjectionType) *graph.Node {
	key := t.Path + "\x00" + t.Head
	if candidate, ok := c.resolveMemo[key]; ok {
		return candidate
	}
	candidate := c.resolveTypeUncached(t)
	c.resolveMemo[key] = candidate
	return candidate
}

func (c *rustProjectionChecker) resolveTypeUncached(t *rustparams.ProjectionType) *graph.Node {
	segments, qualified := c.wantSegments(t)
	var matches []*graph.Node
	for _, n := range c.g.FindNodesByName(t.Head) {
		if n == nil || n.Kind != graph.KindType {
			continue
		}
		if n.Language != "" && n.Language != "rust" {
			continue
		}
		if c.callee != nil && c.callee.RepoPrefix != "" && n.RepoPrefix != "" && n.RepoPrefix != c.callee.RepoPrefix {
			continue
		}
		if c.qualifies(n, t, segments, qualified) {
			matches = append(matches, n)
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return nil
}

// wantSegments returns the module path evidence for a named type: the
// written path, or its import expansion for a bare name. qualified
// reports whether any path evidence exists at all.
func (c *rustProjectionChecker) wantSegments(t *rustparams.ProjectionType) ([]string, bool) {
	path := t.Path
	if path == "" {
		return []string{t.Head}, false
	}
	qualified := strings.Contains(path, "::")
	if !qualified {
		head, _, _ := strings.Cut(path, "::")
		if expanded := c.imports[head]; expanded != "" {
			path = expanded
			qualified = true
		}
	}
	segments := []string{}
	for _, seg := range strings.Split(strings.TrimPrefix(path, "::"), "::") {
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	if len(segments) > 0 && (segments[0] == "crate" || segments[0] == "self" || segments[0] == "super") {
		segments = segments[1:]
	}
	return segments, qualified
}

func (c *rustProjectionChecker) qualifies(candidate *graph.Node, t *rustparams.ProjectionType, segments []string, qualified bool) bool {
	if qualified {
		return len(segments) > 0 && rustTypeIDHasPathSuffix(candidate.ID, strings.Join(segments, "::"))
	}
	if c.callee == nil || candidate.FilePath == "" || candidate.FilePath != c.callee.FilePath {
		return false
	}
	if candidate.ID == candidate.FilePath+"::"+t.Head {
		return true
	}
	if scope, _ := c.callee.Meta["scope_mod"].(string); scope != "" {
		return candidate.ID == candidate.FilePath+"::"+scope+"::"+t.Head
	}
	return false
}

func rustTypeIDHasPathSuffix(id, want string) bool {
	if want == "" {
		return false
	}
	_, after, found := strings.Cut(id, "::")
	if !found {
		return false
	}
	return after == want || strings.HasSuffix(after, "::"+want)
}
