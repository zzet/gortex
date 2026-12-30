package tstypes

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// Every call of a chain keeps the calls its receiver is made of. In a long
// chain that has to stop, or the facts grow with the square of the length.
func TestReceiverChainLength(t *testing.T) {
	for _, tc := range []struct {
		spec             *LangSpec
		file, head, call string
		tail             string
	}{
		{KotlinSpec(), "a.kt", "class B { fun a(): B = this }\nfun f(b: B) { b", ".a()", " }\n"},
		{PHPSpec(), "a.php", "<?php\nclass B { function a(): B { return $this; } }\nfunction f(B $b) { $b", "->a()", "; }\n"},
	} {
		t.Run(tc.spec.Languages[0], func(t *testing.T) {
			for _, calls := range []int{90, 101, 3000} {
				path := filepath.Join(t.TempDir(), tc.file)
				if err := os.WriteFile(path, []byte(tc.head+strings.Repeat(tc.call, calls)+tc.tail), 0o644); err != nil {
					t.Fatal(err)
				}
				facts, err := analyzeFile(tc.spec, fileRef{node: &graph.Node{FilePath: tc.file}, absPath: path})
				if err != nil {
					t.Fatal(err)
				}
				kept, want := 0, 0
				for i := range facts.calls {
					for f := &facts.calls[i]; f != nil; f = f.recvChain {
						kept++
					}
				}
				for i := range calls {
					if i <= maxReceiverChain {
						want += i + 1
					}
				}
				if got := min(calls, maxReceiverChain+1); len(facts.calls) != got || kept != want {
					t.Errorf("%d calls: %d of them have a known receiver and keep %d facts, want %d and %d", calls, len(facts.calls), kept, got, want)
				}
			}
		})
	}
}

// The last call of a chain is linked by the type of its receiver. Behind the
// limit the type counts as unknown, and the call isn't linked by a guess.
func TestReceiverChainLinks(t *testing.T) {
	for calls, linked := range map[int]bool{90: true, maxReceiverChain: true, maxReceiverChain + 1: false, 300: false} {
		g, dir := buildFixture(t, map[string]string{
			"B.kt":     "class B {\n    fun a(): B = this\n    fun last() {}\n}\n",
			"Other.kt": "class Other {\n    fun last() {}\n}\n",
			"Run.kt":   "fun run(b: B) {\n    b" + strings.Repeat(".a()", calls) + ".last()\n}\n",
		})
		if _, err := NewProvider(KotlinSpec(), zap.NewNop()).Enrich(g, dir); err != nil {
			t.Fatal(err)
		}
		run, found := nodeByNameKind(t, g, "run", graph.KindFunction), false
		for _, e := range callEdgesNamed(g, run.ID, "last") {
			switch n := g.GetNode(e.To); {
			case n == nil || strings.Contains(e.To, "unresolved"):
			case strings.Contains(e.To, "B.last"):
				found = true
			default:
				t.Errorf("%d calls: linked to %s", calls, e.To)
			}
		}
		if found != linked {
			t.Errorf("%d calls before the last one: linked %v, want %v", calls, found, linked)
		}
	}
}
