package elide

import (
	"strings"
	"testing"
)

func TestCompressImba(t *testing.T) {
	for _, tc := range []struct{ lang, src, stub string }{
		{"imba", "tag my-view\n\tdef show\n\t\tpaint()\n\tdef hide\n\t\treset()\n", "def hide # 1 lines elided"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			got, err := CompressStringWith(tc.src, tc.lang, Options{Keep: KeepNames([]string{"show"})})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got, "paint()") || strings.Contains(got, "reset()") || !strings.Contains(got, tc.stub) {
				t.Fatalf("incorrect selective compression: %q", got)
			}
		})
	}
}

func TestCompressImbaDoFunction(t *testing.T) {
	src := "const f = do(x, y)\n    first(x)\n    last(y)\nconst keep = do(z)\n    kept(z)\n"
	got, err := CompressStringWith(src, "imba", Options{Keep: KeepNames([]string{"keep"})})
	if err != nil {
		t.Fatal(err)
	}
	if got != "const f = do(x, y) # 2 lines elided\nconst keep = do(z)\n    kept(z)\n" {
		t.Fatalf("incorrect Imba body boundaries: %q", got)
	}
}

func TestSalienceTruncateImba(t *testing.T) {
	src := "def run\n" + strings.Repeat("    step()\n", 22) + "def tail\n    finish()\n"
	got, changed, err := SalienceTruncate([]byte(src), "imba", 8)
	if err != nil || !changed || !strings.Contains(string(got), "#") || strings.Contains(string(got), "//") || !strings.Contains(string(got), "def tail") {
		t.Fatalf("expected Imba line comments, got %q, err %v", got, err)
	}
}
