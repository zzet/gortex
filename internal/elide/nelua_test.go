package elide

import (
	"strings"
	"testing"
)

func TestCompressNelua(t *testing.T) {
	for _, tc := range []struct{ lang, src, stub string }{
		{"nelua", "function View:show() paint() end\nfunction View.hide() reset() end\n", "function View.hide() --[[ 1 lines elided ]] end"},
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
