package semantic

import "testing"

func TestIsLowValueForEnrichment(t *testing.T) {
	userGlobs := []string{"**/generated/**", "*.thrift.go", "legacy/*.c"}
	cases := []struct {
		path string
		want bool
	}{
		// tree-sitter generated parsers + runtime (the dominant clangd cost)
		{"tree-sitter-dart/src/parser.c", true},
		{"tree-sitter-dart/src/scanner.c", true},
		{"tree-sitter-dart/src/tree_sitter/array.h", true},
		{"tree-sitter-dart/src/tree_sitter/parser.h", true},
		{"some/repo/src/parser.h", true},
		// vendored / dependency dirs
		{"vendor/github.com/x/y.go", true},
		{"third_party/proto/x.cc", true},
		{"node_modules/lib/index.js", true},
		{".git/hooks/pre-commit", true},
		{"foo/vendor/bar/x.go", true},
		{"app/node_modules/lib/index.js", true},
		{"svc/third_party/proto/x.cc", true},
		// generated suffixes
		{"api/types.pb.go", true},
		{"gen/service_pb2.py", true},
		{"x_generated.go", true},
		// user globs
		{"src/generated/model.go", true},
		{"rpc/order.thrift.go", true},
		{"legacy/old.c", true},
		// real, hand-written sources — must NOT be excluded
		{"internal/semantic/manager.go", false},
		{"web/src/app/page.tsx", false},
		{"src/myparser.c", false}, // not exactly parser.c
		{"cmd/main.go", false},
		{"myvendor/main.go", false},
		{"vendorized/main.go", false},
		{"", false},
	}
	for _, c := range cases {
		if got := IsLowValueForEnrichment(c.path, userGlobs); got != c.want {
			t.Errorf("IsLowValueForEnrichment(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestEnrichmentGlobstarMatchesWholeSegments(t *testing.T) {
	for _, tc := range []struct {
		glob, file string
		want       bool
	}{
		{"/gen/**", "gen/x.go", true},
		{"gen/**/", "gen/x.go", true},
		{"gen//**", "gen/x.go", true},
		{"./gen/**", "gen/x.go", true},
		{"src/**.ts", "src/app.ts", true},
		{"src/**.ts", "src/sub/app.ts", false},
		{"src/**/*.ts", "src/sub/app.ts", true},
		{"test/**", "test/x.go", true},
		{"test/**", "test/sub/x.go", true},
		{"test/**", "repo/test/x.go", true},
		{"test/**", "repo/latest/x.go", false},
		{"**/foo.go", "src/foo.go", true},
		{"**/foo.go", "src/foo.go.bak", false},
		{"**/foo.go", "src/foo.go/x", false},
		{"test/**", "internal/latest/x.go", false},
		{"test/**", "testing/x.go", false},
		{"**/generated/**", "generated/x.go", true},
		{"**/generated/**", "src/regenerated/x.go", false},
		{"src/**/test?.go", "src/test1.go", true},
		{"src/**/test?.go", "src/sub/test2.go", true},
		{"src/**/test?.go", "src/sub/test12.go", false},
	} {
		if got := IsLowValueForEnrichment(tc.file, []string{tc.glob}); got != tc.want {
			t.Errorf("glob %q for %q = %v, want %v", tc.glob, tc.file, got, tc.want)
		}
	}
}
