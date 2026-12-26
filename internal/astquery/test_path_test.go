package astquery

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsTestPath_RepoRelative(t *testing.T) {
	for path, want := range map[string]bool{
		"main.go":                    false,
		"cmd/app/main.go":            false,
		"contest/sub/a.go":           false,
		"main_test.go":               true,
		"tests/sub/a.py":             true,
		"test/sub/a.go":              true,
		"spec/sub/a.rb":              true,
		"web/tests/sub/a.ts":         true,
		"__tests__/a.ts":             true,
		"src/test/java/FooTest.java": true,
		"pkg/foo.spec.ts":            true,
		"test_x.py":                  true,
		"app/x_spec.rb":              true,
		"/srv/app/tests/x/a.go":      true,
	} {
		assert.Equal(t, want, IsTestPath(path), path)
	}
}

// Only folders inside the repository make a file a test.
func TestExcludeTests_UsesPathInsideRepository(t *testing.T) {
	const src = "package x\n\nfunc F(v any) string {\n\ts := v.(string)\n\treturn s\n}\n"
	const detector = "go-unchecked-type-assertion"
	for _, c := range []struct {
		name, abs, rel, graphPath string
		walked                    int
	}{
		{"checkout below tests", "/srv/tests/app/main.go", "main.go", "main.go", 1},
		{"repository named tests", "/srv/tests/pkg/main.go", "pkg/main.go", "tests/pkg/main.go", 1},
		{"tests folder in the repository", "/srv/app/tests/sub/a.go", "tests/sub/a.go", "tests/sub/a.go", 0},
		// Covers the compatibility fallback to the absolute path, not the behaviour we want.
		{"no relative path", "/srv/tests/app/main.go", "", "main.go", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			targets := []Target{{AbsPath: c.abs, RelPath: c.rel, GraphPath: c.graphPath, Language: "go", Source: []byte(src)}}

			byDetector, err := Run(context.Background(), Options{Detector: detector, ExcludeTests: true, Targets: targets})
			require.NoError(t, err)
			assert.Equal(t, c.walked, byDetector.Total, "detector")

			byPattern, err := Run(context.Background(), Options{
				Pattern: "(function_declaration) @match", Language: "go", ExcludeTests: true, Targets: targets,
			})
			require.NoError(t, err)
			assert.Equal(t, c.walked, byPattern.Total, "pattern")

			bundle, err := RunBundle(context.Background(), BundleOptions{Detectors: []string{detector}, ExcludeTests: true, Targets: targets})
			require.NoError(t, err)
			require.Len(t, bundle, 1)
			assert.Equal(t, c.walked, bundle[0].Result.Total, "bundle")
		})
	}
}
