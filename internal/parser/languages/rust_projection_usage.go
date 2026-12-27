package languages

import (
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Projection evidence for one call site: how the returned value is
// projected (field reads f:name, tuple indices t:n, indexing i[:lit],
// derefs *, .await, ? propagation), one chain per line in
// Meta["rust_projection"], each ending ";d" when the enclosing
// statement throws the projected value away or ";u" when it is used.
// Chains reaching a statement through ? additionally stamp
// Meta["rust_projection_propagates"] (the ordinary return-usage label
// is unchanged). Stored bindings are tracked in a single
// pass per function: later reads of a bound name extend that call
// site's chains, and shadowing or reassignment kills the name in its
// scope. Evidence is capped per call site; overflow is stamped
// incomplete (Meta["rust_projection_incomplete"]) rather than dropped
// silently.

type rustCallProjection struct {
	Stamp      string
	Propagates bool
	Incomplete bool
}

const (
	rustProjectionMetaKey       = "rust_projection"
	rustProjectionIncompleteKey = "rust_projection_incomplete"
	rustProjectionPropagatesKey = "rust_projection_propagates"
	rustProjectionChainLimit    = 24
	rustProjectionVisitLimit    = 300000
)

type rustSpanKey struct{ start, end uint32 }

func rustSpanOf(n *sitter.Node) rustSpanKey {
	if n == nil {
		return rustSpanKey{}
	}
	return rustSpanKey{n.StartByte(), n.EndByte()}
}

func encodeRustProjectionChain(steps []string, ctx byte) string {
	return strings.Join(steps, ",") + ";" + string(ctx)
}

func rustProjectionTerminal(top *sitter.Node) byte {
	if top != nil {
		if p := top.Parent(); p != nil && p.Type() == "expression_statement" {
			return 'd'
		}
	}
	return 'u'
}

func rustChildInField(parent *sitter.Node, field string, child *sitter.Node) bool {
	if parent == nil || child == nil {
		return false
	}
	c := parent.ChildByFieldName(field)
	return c != nil && sameSpan(c, child)
}

func rustIsMethodFunction(fieldExpr *sitter.Node) bool {
	p := fieldExpr.Parent()
	// In v.method::<T>() the turbofish wraps the selector, not v.
	if p != nil && p.Type() == "generic_function" {
		fieldExpr, p = p, p.Parent()
	}
	return p != nil && p.Type() == "call_expression" && rustChildInField(p, "function", fieldExpr)
}

func rustAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// rustProjectionChain walks upward from node collecting projection
// steps until a parent consumes the value some other way (a call
// argument, an operator, a binding, a statement). Steps come back in
// source order with the outermost node the chain reached. A field
// that names a method call stops the chain before the field: the
// method's result is not a projection of this value.
func rustProjectionChain(node *sitter.Node, src []byte) ([]string, *sitter.Node) {
	// Walking upward appends steps innermost-first, which is already
	// source order: the first projection applied to the value is the
	// first step encountered.
	var steps []string
	finish := func(cur *sitter.Node) ([]string, *sitter.Node) {
		return steps, cur
	}
	cur := node
	for hops := 0; cur != nil && hops < 32; hops++ {
		parent := cur.Parent()
		if parent == nil {
			break
		}
		switch parent.Type() {
		case "parenthesized_expression", "generic_function", "reference_expression":
			cur = parent
		case "await_expression":
			if !rustChildInField(parent, "argument", cur) {
				first := parent.NamedChild(0)
				if first == nil || !sameSpan(first, cur) {
					return finish(cur)
				}
			}
			steps = append(steps, "await")
			cur = parent
		case "try_expression":
			first := parent.NamedChild(0)
			if first == nil || !sameSpan(first, cur) {
				return finish(cur)
			}
			steps = append(steps, "?")
			cur = parent
		case "field_expression":
			if !rustChildInField(parent, "value", cur) || rustIsMethodFunction(parent) {
				return finish(cur)
			}
			field := parent.ChildByFieldName("field")
			if field == nil && parent.NamedChildCount() > 1 {
				field = parent.NamedChild(1)
			}
			if field == nil {
				return finish(cur)
			}
			text := strings.TrimSpace(field.Content(src))
			switch {
			case text == "await":
				steps = append(steps, "await")
			case rustAllDigits(text):
				steps = append(steps, "t:"+text)
			case text != "":
				steps = append(steps, "f:"+text)
			default:
				return finish(cur)
			}
			cur = parent
		case "index_expression":
			// The Rust grammar gives index_expression unnamed
			// brackets and positional children: named child 0 is
			// the indexed value, named child 1 the index.
			value := parent.ChildByFieldName("value")
			if value == nil {
				value = parent.NamedChild(0)
			}
			if value == nil || !sameSpan(value, cur) {
				return finish(cur)
			}
			step := "i"
			idx := parent.ChildByFieldName("index")
			if idx == nil && parent.NamedChildCount() > 1 {
				idx = parent.NamedChild(1)
			}
			if idx != nil && idx.Type() == "integer_literal" {
				if n, err := strconv.Atoi(strings.TrimSpace(idx.Content(src))); err == nil {
					step = "i:" + strconv.Itoa(n)
				}
			}
			steps = append(steps, step)
			cur = parent
		case "unary_expression":
			op := parent.ChildByFieldName("operator")
			if op == nil || op.Content(src) != "*" || !rustChildInField(parent, "argument", cur) {
				return finish(cur)
			}
			steps = append(steps, "*")
			cur = parent
		default:
			return finish(cur)
		}
	}
	return finish(cur)
}

// rustSimplePatternName unwraps mut/ref patterns to a plain identifier.
func rustSimplePatternName(pattern *sitter.Node, src []byte) (string, bool) {
	for pattern != nil && (pattern.Type() == "mut_pattern" || pattern.Type() == "ref_pattern") {
		pattern = pattern.NamedChild(0)
	}
	if pattern != nil && pattern.Type() == "identifier" {
		return strings.TrimSpace(pattern.Content(src)), true
	}
	return "", false
}

func rustPatternNames(node *sitter.Node, src []byte, out map[string]bool) {
	if node == nil {
		return
	}
	if node.Type() == "identifier" {
		out[strings.TrimSpace(node.Content(src))] = true
		return
	}
	for i := 0; i < int(node.ChildCount()); i++ {
		rustPatternNames(node.Child(i), src, out)
	}
}

// --- single-pass stored-value tracking -------------------------------

type rustProjectionRecord struct {
	steps      []string
	chains     map[string]bool
	propagates bool
	incomplete bool
}

func (r *rustProjectionRecord) addChain(steps []string, ctx byte) {
	if r == nil || len(steps) == 0 {
		return
	}
	encoded := encodeRustProjectionChain(steps, ctx)
	if r.chains[encoded] {
		return
	}
	if len(r.chains) >= rustProjectionChainLimit {
		r.incomplete = true
		return
	}
	if r.chains == nil {
		r.chains = map[string]bool{}
	}
	r.chains[encoded] = true
}

func (r *rustProjectionRecord) evidence() rustCallProjection {
	encoded := make([]string, 0, len(r.chains))
	for chain := range r.chains {
		encoded = append(encoded, chain)
	}
	slices.Sort(encoded)
	return rustCallProjection{
		Stamp:      strings.Join(encoded, "\n"),
		Propagates: r.propagates,
		Incomplete: r.incomplete,
	}
}

type rustTrackedBinding struct {
	rec     *rustProjectionRecord
	steps   []string
	tracked bool
}

type rustProjectionScanner struct {
	src     []byte
	scopes  []map[string]rustTrackedBinding
	byTop   map[rustSpanKey]*rustProjectionRecord // by chain-top span, for binding a let/assignment value
	bySpan  map[rustSpanKey]*rustProjectionRecord
	order   []*rustProjectionRecord
	visits  int
	aborted bool
}

func (s *rustProjectionScanner) pushScope() {
	s.scopes = append(s.scopes, map[string]rustTrackedBinding{})
}

func (s *rustProjectionScanner) popScope() {
	s.scopes = s.scopes[:len(s.scopes)-1]
}

func (s *rustProjectionScanner) lookup(name string) (rustTrackedBinding, bool) {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i][name]; ok {
			return b, true
		}
	}
	return rustTrackedBinding{}, false
}

func (s *rustProjectionScanner) bindCurrent(name string, b rustTrackedBinding) {
	if name == "" || len(s.scopes) == 0 {
		return
	}
	s.scopes[len(s.scopes)-1][name] = b
}

func (s *rustProjectionScanner) bindExisting(name string, b rustTrackedBinding) {
	if name == "" {
		return
	}
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if _, ok := s.scopes[i][name]; ok {
			s.scopes[i][name] = b
			return
		}
	}
	s.bindCurrent(name, b)
}

func (s *rustProjectionScanner) killPatternNames(pattern *sitter.Node) {
	names := map[string]bool{}
	rustPatternNames(pattern, s.src, names)
	for name := range names {
		s.bindCurrent(name, rustTrackedBinding{})
	}
}

// visitCall registers one call_expression under its exact byte span:
// its immediate projection chain, plus the chain-top span a binding
// of its value is recognized by.
func (s *rustProjectionScanner) visitCall(node *sitter.Node) *rustProjectionRecord {
	steps, top := rustProjectionChain(node, s.src)
	rec := &rustProjectionRecord{steps: steps}
	ctx := rustProjectionTerminal(top)
	rec.propagates = ctx == 'd' && slices.Contains(steps, "?")
	rec.addChain(steps, ctx)
	s.order = append(s.order, rec)
	s.byTop[rustSpanOf(top)] = rec
	s.bySpan[rustSpanOf(node)] = rec
	return rec
}

func (s *rustProjectionScanner) recordUse(node *sitter.Node) {
	b, ok := s.lookup(strings.TrimSpace(node.Content(s.src)))
	if !ok || !b.tracked {
		return
	}
	steps, top := rustProjectionChain(node, s.src)
	if len(steps) == 0 {
		return
	}
	full := make([]string, 0, len(b.steps)+len(steps))
	full = append(full, b.steps...)
	full = append(full, steps...)
	b.rec.addChain(full, rustProjectionTerminal(top))
}

// recordTokenTree reads projection chains written as flat macro tokens
// (assert_eq!(v.items[0].title, ..)): identifiers, dots and brackets
// are siblings here, not nested field expressions.
func (s *rustProjectionScanner) recordTokenTree(tree *sitter.Node) {
	text := func(n *sitter.Node) string {
		if n == nil {
			return ""
		}
		return strings.TrimSpace(n.Content(s.src))
	}
	n := int(tree.ChildCount())
	for i := 0; i < n; i++ {
		root := tree.Child(i)
		if root == nil || root.Type() != "identifier" {
			continue
		}
		if i > 0 {
			if prev := text(tree.Child(i - 1)); prev == "." || prev == "::" {
				continue
			}
		}
		b, ok := s.lookup(text(root))
		if !ok || !b.tracked {
			continue
		}
		steps := slices.Clone(b.steps)
		j := i + 1
		for j < n {
			switch text(tree.Child(j)) {
			case ".":
				if j+1 >= n {
					j = n
					break
				}
				// A method (with or without a turbofish) consumes the
				// receiver. Keep any fields leading up to it, not its name.
				if j+2 < n {
					next := tree.Child(j + 2)
					if next.Type() == "::" || next.Type() == "token_tree" && next.Child(0).Type() == "(" {
						j = n
						break
					}
				}
				field := text(tree.Child(j + 1))
				switch {
				case field == "await":
					steps = append(steps, "await")
				case rustAllDigits(field):
					steps = append(steps, "t:"+field)
				case field != "":
					steps = append(steps, "f:"+field)
				default:
					j = n
				}
				j += 2
			case "[":
				step := "i"
				if j+1 < n && tree.Child(j+1).Type() == "integer_literal" {
					if v, err := strconv.Atoi(text(tree.Child(j + 1))); err == nil {
						step = "i:" + strconv.Itoa(v)
					}
				}
				steps = append(steps, step)
				j++
				for j < n && text(tree.Child(j)) != "]" {
					j++
				}
				j++
			case "?":
				steps = append(steps, "?")
				j++
			default:
				j = n
			}
			if j >= n {
				break
			}
		}
		if len(steps) > len(b.steps) {
			b.rec.addChain(steps, 'u')
		}
	}
}

func (s *rustProjectionScanner) bindFromValue(pattern, value *sitter.Node, existing bool) {
	bind := s.bindCurrent
	if existing {
		bind = s.bindExisting
	}
	if rec := s.byTop[rustSpanOf(value)]; rec != nil {
		if name, simple := rustSimplePatternName(pattern, s.src); simple {
			bind(name, rustTrackedBinding{rec: rec, steps: rec.steps, tracked: true})
		}
		return
	}
	if name, simple := rustSimplePatternName(pattern, s.src); simple {
		if id := rustTakeUnparen(value); id != nil && id.Type() == "identifier" {
			if b, ok := s.lookup(strings.TrimSpace(id.Content(s.src))); ok && b.tracked {
				bind(name, rustTrackedBinding{rec: b.rec, steps: slices.Clone(b.steps), tracked: true})
				return
			}
		}
		bind(name, rustTrackedBinding{})
		return
	}
	if existing {
		// Destructuring assignment: every bound name loses its proof.
		names := map[string]bool{}
		rustPatternNames(pattern, s.src, names)
		for name := range names {
			s.bindExisting(name, rustTrackedBinding{})
		}
		return
	}
	s.killPatternNames(pattern)
}

func (s *rustProjectionScanner) walkChildren(node *sitter.Node, skip *sitter.Node) {
	for i := 0; i < int(node.ChildCount()); i++ {
		child := node.Child(i)
		if child == nil || (skip != nil && sameSpan(child, skip)) {
			continue
		}
		s.walk(child)
		if s.aborted {
			return
		}
	}
}

func (s *rustProjectionScanner) walk(node *sitter.Node) {
	if node == nil || s.aborted {
		return
	}
	s.visits++
	if s.visits > rustProjectionVisitLimit {
		s.aborted = true
		return
	}
	switch node.Type() {
	case "function_item":
		// A nested fn item cannot capture outer locals; start clean
		// and restore the outer scopes afterwards.
		saved := s.scopes
		s.scopes = nil
		s.pushScope()
		s.killPatternNames(node.ChildByFieldName("parameters"))
		s.walkChildren(node, node.ChildByFieldName("parameters"))
		s.scopes = saved
		if len(s.scopes) == 0 {
			s.pushScope()
		}
	case "closure_expression":
		s.pushScope()
		s.killPatternNames(node.ChildByFieldName("parameters"))
		s.walkChildren(node, node.ChildByFieldName("parameters"))
		s.popScope()
	case "block":
		s.pushScope()
		s.walkChildren(node, nil)
		s.popScope()
	case "call_expression":
		s.visitCall(node)
		s.walkChildren(node, nil)
	case "let_declaration":
		if value := node.ChildByFieldName("value"); value != nil {
			s.walk(value)
		}
		s.bindFromValue(node.ChildByFieldName("pattern"), node.ChildByFieldName("value"), false)
	case "let_condition":
		if value := node.ChildByFieldName("value"); value != nil {
			s.walk(value)
		}
		// Conservative: the binding's scope extends past this node,
		// so later reads of those names stop attributing.
		s.killPatternNames(node.ChildByFieldName("pattern"))
	case "assignment_expression":
		s.walkAssignment(node)
	case "for_expression":
		if value := node.ChildByFieldName("value"); value != nil {
			s.walk(value)
		}
		s.pushScope()
		s.killPatternNames(node.ChildByFieldName("pattern"))
		if body := node.ChildByFieldName("body"); body != nil {
			s.walk(body)
		}
		s.popScope()
	case "match_arm":
		s.pushScope()
		s.killPatternNames(node.ChildByFieldName("pattern"))
		s.walkChildren(node, node.ChildByFieldName("pattern"))
		s.popScope()
	case "parameter":
		s.killPatternNames(node.ChildByFieldName("pattern"))
	case "token_tree":
		s.recordTokenTree(node)
		s.walkChildren(node, nil)
	case "identifier":
		s.recordUse(node)
	default:
		s.walkChildren(node, nil)
	}
}

func (s *rustProjectionScanner) walkAssignment(node *sitter.Node) {
	left := node.ChildByFieldName("left")
	right := node.ChildByFieldName("right")
	plain := true
	for i := 0; i < int(node.ChildCount()); i++ {
		c := node.Child(i)
		if c != nil && !c.IsNamed() {
			if text := c.Content(s.src); text != "" && text != "=" {
				plain = false
			}
		}
	}
	if !plain {
		s.walkChildren(node, nil)
		return
	}
	if left != nil && left.Type() == "identifier" {
		if right != nil {
			s.walk(right)
		}
		s.bindFromValue(left, right, true)
		return
	}
	if right != nil {
		s.walk(right)
	}
	if left != nil {
		switch left.Type() {
		case "tuple_pattern", "struct_pattern", "slice_pattern", "mut_pattern", "ref_pattern", "or_pattern":
			names := map[string]bool{}
			rustPatternNames(left, s.src, names)
			for name := range names {
				s.bindExisting(name, rustTrackedBinding{})
			}
		default:
			s.walk(left)
		}
	}
}

// applyRustProjections runs the single stored-value pass over the file
// and joins its records onto the deferred calls one-to-one by the
// call expression's exact byte span. Calls the pass never reached
// (visit cap) are marked incomplete instead of silently clean.
func applyRustProjections(calls []rustDeferredCall, root *sitter.Node, src []byte) {
	if root == nil || len(calls) == 0 {
		return
	}
	scanner := &rustProjectionScanner{
		src: src, byTop: map[rustSpanKey]*rustProjectionRecord{}, bySpan: map[rustSpanKey]*rustProjectionRecord{},
	}
	scanner.pushScope()
	scanner.walk(root)
	if scanner.aborted {
		for _, rec := range scanner.order {
			rec.incomplete = true
		}
	}
	for i := range calls {
		c := &calls[i]
		if c.viaMacro != "" || c.isMacro {
			continue
		}
		if rec := scanner.bySpan[rustSpanOf(c.callContext)]; rec != nil {
			c.projection = rec.evidence()
		} else if scanner.aborted {
			c.projection.Incomplete = true
		}
	}
}

func stampRustCallProjection(edge *graph.Edge, projection rustCallProjection) {
	if edge == nil {
		return
	}
	if projection.Stamp == "" && !projection.Propagates && !projection.Incomplete {
		return
	}
	if edge.Meta == nil {
		edge.Meta = map[string]any{}
	}
	if projection.Stamp != "" {
		edge.Meta[rustProjectionMetaKey] = projection.Stamp
	}
	if projection.Incomplete {
		edge.Meta[rustProjectionIncompleteKey] = true
	}
	if projection.Propagates {
		// Propagation is its own evidence key: the ordinary
		// return-usage label stays as classified (a statement-level
		// ? discards the Ok value but propagates the error).
		edge.Meta[rustProjectionPropagatesKey] = true
	}
}
