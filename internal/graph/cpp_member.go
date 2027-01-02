package graph

import (
	"slices"
	"strings"
)

// CppMemberCallMeta marks a member call in C++ whose target is spelled without the `*.`. Of two
// calls like `v.size()` and `span.size()` on one line, the second one is, as they would be the same
// link otherwise until they are resolved.
const CppMemberCallMeta = "cpp_member_call"

// CppMember is a step from an object in C++ to the next one: a data member, an element of it as
// `list[]`, or a method as `key()` for what it returns, and the operator behind it. `pair:first`
// is a part of a pair, `map{}:second` that of a map's entry in a loop, and `(*list)[]` an element
// of what list points to.
type CppMember struct {
	Name  string
	Arrow bool
}

func (m CppMember) String() string {
	if m.Arrow {
		return m.Name + "->"
	}
	return m.Name + "."
}

// ParseCppMember reads what String writes.
func ParseCppMember(s string) CppMember {
	if name, ok := strings.CutSuffix(s, "->"); ok {
		return CppMember{name, true}
	}
	return CppMember{strings.TrimSuffix(s, "."), false}
}

// Behind the element of a container: what these methods of it return.
var cppElementMethods = []string{"front()", "back()", "top()", "at()"}

// with returns next, a member of what m leads to, as a part of m: `list.front()` is `list[]`.
func (m CppMember) with(next CppMember) (CppMember, bool) {
	name := m.Name
	if m.Arrow {
		name = "(*" + name + ")"
	}
	if next.Name == "first" || next.Name == "second" {
		return CppMember{name + ":" + next.Name, next.Arrow}, true
	}
	for _, method := range cppElementMethods {
		if rest, ok := strings.CutPrefix(next.Name, method); ok {
			return CppMember{name + "[]" + rest, next.Arrow}, true
		}
	}
	return CppMember{}, false
}

// CppStep is a way to read the first Taken members of a path as one.
type CppStep struct {
	CppMember
	Taken int
}

// CppSteps returns the ways to read the start of a path, the longest first. Only the declaration of
// the first member can tell which one is meant: a class may have a front() of its own.
func CppSteps(path []CppMember) []CppStep {
	steps := make([]CppStep, 0, 2)
	for i, m := range path {
		if i > 0 {
			joined, ok := steps[len(steps)-1].with(m)
			if !ok {
				break
			}
			m = joined
		}
		steps = append(steps, CppStep{m, i + 1})
	}
	slices.Reverse(steps)
	if !strings.Contains(path[0].Name, "{}") {
		return steps
	}
	// Only a map has another entry in a loop than its element.
	var both []CppStep
	for _, s := range steps {
		both = append(both, s, CppStep{CppMember{strings.ReplaceAll(s.Name, "{}", "[]"), s.Arrow}, s.Taken})
	}
	return both
}
