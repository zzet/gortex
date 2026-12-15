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

func TestCompressNeluaBoundFunctions(t *testing.T) {
	src := `local tick = function() step() end
local hide, -- name
      keep = function() hideCall() end, -- initializer
             function() keepCall() end
M.show = function() showCall() end
accept(function() anonymousCall() end)
`
	got, err := CompressStringWith(src, "nelua", Options{Keep: KeepNames([]string{"tick", "keep", "show"})})
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{"step()", "keepCall()", "showCall()"} {
		if !strings.Contains(got, call) {
			t.Errorf("missing %s in %q", call, got)
		}
	}
	for _, call := range []string{"hideCall()", "anonymousCall()"} {
		if strings.Contains(got, call) {
			t.Errorf("unexpected %s in %q", call, got)
		}
	}
}

func TestSalienceTruncateNelua(t *testing.T) {
	src := "local function run()\n" + strings.Repeat("    step()\n", 20) + "end\n"
	got, changed, err := SalienceTruncate([]byte(src), "nelua", 8)
	if err != nil || !changed || !strings.Contains(string(got), "--") || strings.Contains(string(got), "//") || !strings.Contains(string(got), "end") {
		t.Fatalf("expected Nelua line comments, got %q, err %v", got, err)
	}
}
