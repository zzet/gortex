package graph

// MetaDecoratedFromLine is set on a function or method whose reported range
// starts at its def/fn line while decorators or attributes sit above it
// (Python, TypeScript, Rust). It holds the 1-based line of the first one, so
// a site on a decorator line (`@app.get("/x")`, `@Get()`, `#[get("/")]`) can
// be attributed to the function it decorates.
const MetaDecoratedFromLine = "decorated_from_line"

// DecoratedFromLine returns n's MetaDecoratedFromLine, or 0 when unset. It
// accepts any numeric type Meta may carry (int from extraction and from the
// SQLite store's normalised reload; int64 or float64 from other decoders).
func DecoratedFromLine(n *Node) int {
	if n == nil || n.Meta == nil {
		return 0
	}
	switch v := n.Meta[MetaDecoratedFromLine].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}
