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
