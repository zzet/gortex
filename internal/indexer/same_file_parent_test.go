//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A class extends the class of its own file, also after a save, and its methods override those
// of that class. When the parent leaves the file or comes back, a save links what a new index does.
func TestClassExtendsTheParentInItsFile(t *testing.T) {
	const (
		py     = "class Base:\n    def show(self):\n        return 1\n"
		pySub  = "\n\nclass Second(Base):\n    def show(self):\n        return 2\n"
		ts     = "export class Base {\n  show() { return 1; }\n}\n"
		tsSub  = "export class Second extends Base {\n  show() { return 2; }\n}\n"
		cs     = "namespace App\n{\n    public class Base\n    {\n        public virtual int Show() { return 1; }\n    }\n}\n"
		csSub  = "namespace App\n{\n    public class Second : Base\n    {\n        public override int Show() { return 2; }\n    }\n}\n"
		inFunc = "def make():\n    class Base:\n        def show(self):\n            return 1\n\n    class Second(Base):\n        def show(self):\n            return 2\n\n    return Second\n"
	)
	const (
		pyInside   = "class Outer:\n    class Base:\n        def show(self):\n            return 1\n\n    class Second(Base):\n        def show(self):\n            return 2\n"
		pyOutside  = "class Outer:\n    class Base:\n        def show(self):\n            return 1\n\n\nclass Second(Base):\n    def show(self):\n        return 2\n"
		csNested   = "        public class Base\n        {\n            public virtual int Show() { return 1; }\n        }\n"
		csSecond   = "    public class Second : Base\n    {\n        public override int Show() { return 2; }\n    }\n"
		csInside   = "namespace App\n{\n    public class Outer\n    {\n" + csNested + csSecond + "    }\n}\n"
		csOutside  = "namespace App\n{\n    public class Outer\n    {\n" + csNested + "    }\n" + csSecond + "}\n"
		pyFunction = "def first():\n    class Base:\n        def show(self):\n            return 1\n\n    return Base\n\n\n"
	)
	for _, tc := range []struct {
		name, other, own, base, sub, more, method string
	}{
		{"python", "app/a.py", "app/b.py", py, pySub, "\n\ndef added():\n    return 3\n", "show"},
		{"python, a test file", "app/a.py", "app/test_b.py", py, pySub, "\n\ndef added():\n    return 3\n", "show"},
		{"python, in a function", "app/a.py", "app/b.py", "", inFunc, "\n\ndef added():\n    return 3\n", "show"},
		{"python, in a second function", "app/a.py", "app/b.py", "", pyFunction + inFunc, "\n\ndef added():\n    return 3\n", "show"},
		{"python, in the owner", "app/a.py", "app/b.py", "", pyInside, "\n\ndef added():\n    return 3\n", "show"},
		{"python, beside the owner", "app/a.py", "app/b.py", "", pyOutside, "\n\ndef added():\n    return 3\n", "show"},
		{"csharp, in the owner", "App/A.cs", "App/B.cs", "", csInside, "// added\n", "Show"},
		{"csharp, beside the owner", "App/A.cs", "App/B.cs", "", csOutside, "// added\n", "Show"},
		{"typescript", "src/a.ts", "src/b.ts", ts, tsSub, "export function added() { return 3; }\n", "show"},
		{"typescript, a test file", "src/a.ts", "src/b.test.ts", ts, tsSub, "export function added() { return 3; }\n", "show"},
		{"csharp", "App/A.cs", "Tests/BTests.cs", cs, csSub, "// added\n", "Show"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := map[string]string{".py": py, ".ts": ts, ".cs": cs}[tc.other[strings.LastIndex(tc.other, "."):]]
			r := newLinkRepo(t, map[string]string{tc.other: other, tc.own: tc.base + tc.sub})
			child := "repo/" + tc.own + "::Second"
			check := func(file, step string) {
				t.Helper()
				parent := "repo/" + file + "::Base"
				for kind, pair := range map[graph.EdgeKind][2]string{
					graph.EdgeExtends:   {child, parent},
					graph.EdgeOverrides: {child + "." + tc.method, parent + "." + tc.method},
				} {
					var got []string
					for _, e := range r.store.GetOutEdges(pair[0]) {
						if e.Kind == kind {
							got = append(got, strings.TrimSuffix(e.To, "_L11")) // the show of the second Base
						}
					}
					require.Equalf(t, []string{pair[1]}, got, "%s: %s", step, kind)
				}
				r.requireFresh()
			}
			own := tc.own
			if strings.HasSuffix(tc.name, "beside the owner") {
				own = tc.other // Outer.Base is not what the name Base means there
			}
			check(own, "a new index")
			r.save(map[string]string{tc.own: tc.base + tc.sub + tc.more})
			check(own, "a save of something else")
			if tc.base == "" {
				return
			}
			r.save(map[string]string{tc.own: tc.sub + tc.more})
			check(tc.other, "the parent leaves the file")
			r.save(map[string]string{tc.own: tc.base + tc.sub + tc.more})
			check(tc.own, "the parent comes back")
		})
	}
}

// In Python, the binding that stands last before the subclass decides its
// parent: an import below a local class rebinds the name, and another class
// below that import binds it back (#3509).
func TestPythonParentFollowsLatestBinding(t *testing.T) {
	const (
		other = "class Base:\n    pass\n"
		local = "class Base:\n    pass\n"
		imp   = "\nfrom app2 import Base\n"
		sub   = "\nclass Top(Base):\n    pass\n"
	)
	for _, tc := range []struct {
		name, src, want string
	}{
		{"import after the class", local + imp + sub, "repo/app2.py::Base"},
		{"class, import, class", local + imp + "\n" + local + sub, "repo/app/a.py::Base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLinkRepo(t, map[string]string{
				"app2.py":  other,
				"app/a.py": tc.src,
			})
			var got []string
			for _, e := range r.store.GetOutEdges("repo/app/a.py::Top") {
				if e.Kind == graph.EdgeExtends {
					got = append(got, e.To)
				}
			}
			require.Equal(t, []string{tc.want}, got)
		})
	}
}
