package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSwiftExtractor_GenericCallEmitsEdge(t *testing.T) {
	src := []byte(`class Runner {
  func run(obj: Runner) {
    upperPlain()
    lowerGeneric<Int>()
    obj.doThing()
    obj.doThing<Int>()
    let _ = MyType<Int>(x: 1)
  }
}
`)
	res, err := NewSwiftExtractor().Extract("demo.swift", src)
	require.NoError(t, err)
	byLine := genericCallTargets(res)

	assert.Contains(t, byLine[3], "unresolved::upperPlain", "control")
	assert.Contains(t, byLine[4], "unresolved::lowerGeneric",
		"a generic free call reroutes to constructor_expression but is still a call")
	assert.Contains(t, byLine[5], "unresolved::*.doThing", "control")
	assert.Contains(t, byLine[6], "unresolved::*.doThing",
		"the grammar folds the receiver into the constructed type path")
	assert.Contains(t, byLine[7], "unresolved::MyType",
		"a generic initializer is recorded like its non-generic spelling")
}

func TestSwiftExtractor_DottedGenericCallWithArguments(t *testing.T) {
	src := []byte(`func run() {
  Namespace.Box<Int>(value: 1)
  Namespace.Box<Int>(1)
  A.B.Box<Int>(value: 1)
  obj.doThing<Int>(x: 1)
  obj.doThing<Int>()
  lowerGeneric<Int>(x: 1)
  Namespace.Box < Int > (value: makeValue())
  obj.doThing(x: 1)
  obj.a < x && obj.b > (1)
  obj.a > x < (1)
  obj.a < x >
    (1)
}
`)
	res, err := NewSwiftExtractor().Extract("demo.swift", src)
	require.NoError(t, err)
	byLine := genericCallTargets(res)

	for _, line := range []int{2, 3, 4} {
		assert.Equal(t, []string{"unresolved::*.Box"}, byLine[line], "line %d", line)
	}
	assert.Equal(t, []string{"unresolved::*.doThing"}, byLine[5])
	assert.Equal(t, []string{"unresolved::*.doThing"}, byLine[6])
	assert.Equal(t, []string{"unresolved::lowerGeneric"}, byLine[7])
	assert.ElementsMatch(t, []string{"unresolved::*.Box", "unresolved::makeValue"}, byLine[8])
	assert.Equal(t, []string{"unresolved::*.doThing"}, byLine[9])
	assert.Empty(t, byLine[10], "ordinary comparisons")
	assert.Empty(t, byLine[11], "reversed comparison operators")
	assert.Empty(t, byLine[12], "a tuple on the next line is not a call")
}

// Swift's member-call branch was gated to factory chains on the belief that
// the bare-identifier pattern covered ordinary obj.method(). It does not:
// that pattern needs a simple_identifier as a DIRECT child of the call, and
// a member call nests it under a navigation_expression. So every plain
// obj.method() and self.method() emitted nothing.
func TestSwiftExtractor_PlainMemberCallEmitsEdge(t *testing.T) {
	src := []byte(`class Runner {
  func free() {}
  func run(h: Helper) {
    free()
    h.work()
    self.free()
  }
}
`)
	res, err := NewSwiftExtractor().Extract("demo.swift", src)
	require.NoError(t, err)
	byLine := genericCallTargets(res)

	assert.Contains(t, byLine[4], "unresolved::free", "control: a free call always worked")
	assert.Contains(t, byLine[5], "unresolved::*.work",
		"an ordinary member call is a call")
	assert.Contains(t, byLine[6], "unresolved::*.free",
		"a self-qualified call is a call")
}

// The grammar can bind a call's arguments to an operator expression that ends
// in the callee, and reads `copy.x` as the `copy` keyword. Each line is still
// a call of the name after the last dot.
func TestSwiftExtractor_CalleeInsideOperatorEmitsEdge(t *testing.T) {
	src := []byte(`func f() {
  copy.append(x)
  consume.a.b(x)
  check(!children.contains { $0 == 1 })
  path = "/" + route.path.map { $0 }.joined()
  let i = now - lock.withLock { $0 }
  let n = format(.number.notation(.compactName))
  value ?? fallback.map { $0 }
}
`)
	res, err := NewSwiftExtractor().Extract("demo.swift", src)
	require.NoError(t, err)
	byLine := genericCallTargets(res)

	assert.Contains(t, byLine[2], "unresolved::*.append")
	assert.Contains(t, byLine[3], "unresolved::*.b")
	assert.Contains(t, byLine[4], "unresolved::*.contains")
	assert.Contains(t, byLine[5], "unresolved::*.map")
	assert.Contains(t, byLine[6], "unresolved::*.withLock")
	assert.Contains(t, byLine[7], "unresolved::*.notation")
	assert.Contains(t, byLine[8], "unresolved::*.map")
}
