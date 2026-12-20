package astquery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// registerTempDetector registers d for the duration of t and removes it in
// t.Cleanup under detectorMu so global detector state never leaks across tests.
func registerTempDetector(t *testing.T, d *Detector) {
	t.Helper()
	detectorMu.RLock()
	_, exists := detectorRegistry[d.Name]
	detectorMu.RUnlock()
	require.False(t, exists, "temp detector %q collides with existing detector", d.Name)

	RegisterDetector(d)
	t.Cleanup(func() {
		detectorMu.Lock()
		delete(detectorRegistry, d.Name)
		detectorMu.Unlock()
	})
}

func writeTestTarget(t *testing.T, dir, rel, lang, content string) Target {
	t.Helper()
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	require.NoError(t, os.WriteFile(abs, []byte(content), 0o644))
	return Target{
		AbsPath:   abs,
		GraphPath: rel,
		Language:  lang,
	}
}

func TestRunBundle_ParseBudget(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	goReviewDetectors := []string{
		"go-unchecked-type-assertion",
		"go-inverted-err-check",
		"go-check-then-act-map",
		"go-loop-query-call",
	}

	matchingGo := `package sample

import "errors"

type dbIface interface { Query(string, ...any) (any, error) }

func AllFour(v any, m map[string]int, db dbIface, ids []string) error {
	s := v.(string)
	_ = s
	if _, ok := m["k"]; !ok {
		m["k"] = 1
	}
	for _, id := range ids {
		db.Query("SELECT 1", id)
	}
	err := errors.New("boom")
	if err == nil {
		return err
	}
	return nil
}
`
	cleanGo := `package sample

func Clean(x int) int {
	return x + 1
}
`

	t.Run("4_go_review_rules_matching_parses_once", func(t *testing.T) {
		target := writeTestTarget(t, dir, "matching.go", "go", matchingGo)
		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors:    goReviewDetectors,
			Targets:      []Target{target},
			ExcludeTests: true,
			Concurrency:  2,
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		require.Equal(t, uint64(1), after-before, "4 Go review rules on 1 file must parse exactly once")
		require.Len(t, res, 4)
		for _, dr := range res {
			require.NoError(t, dr.Err)
			assert.Equal(t, 1, dr.Result.FilesWalked, "detector %s", dr.Detector)
			assert.GreaterOrEqual(t, dr.Result.Total, 1, "detector %s should fire", dr.Detector)
		}
	})

	t.Run("4_go_review_rules_zero_match_parses_once", func(t *testing.T) {
		target := writeTestTarget(t, dir, "clean.go", "go", cleanGo)
		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors:    goReviewDetectors,
			Targets:      []Target{target},
			ExcludeTests: true,
			Concurrency:  2,
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		require.Equal(t, uint64(1), after-before, "4 Go review rules on 1 clean file must parse exactly once")
		require.Len(t, res, 4)
		for _, dr := range res {
			require.NoError(t, dr.Err)
			assert.Equal(t, 1, dr.Result.FilesWalked)
			assert.Equal(t, 0, dr.Result.Total)
			assert.Nil(t, dr.Result.Matches)
		}
	})

	t.Run("excluded_test_file_zero_parses", func(t *testing.T) {
		testTarget := writeTestTarget(t, dir, "foo_test.go", "go", matchingGo)
		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors:    goReviewDetectors,
			Targets:      []Target{testTarget},
			ExcludeTests: true,
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		require.Equal(t, uint64(0), after-before, "excluded test file must not be parsed")
		require.Len(t, res, 4)
		for _, dr := range res {
			require.NoError(t, dr.Err)
			assert.Equal(t, 0, dr.Result.FilesWalked)
			assert.Equal(t, 0, dr.Result.Total)
		}
	})

	t.Run("mixed_detector_exclude_tests_parses_once_for_opted_in", func(t *testing.T) {
		exclTrue := "test-budget-excl-true"
		exclFalse := "test-budget-excl-false"
		pat := `((function_declaration name: (identifier) @fn) @match)`
		registerTempDetector(t, &Detector{
			Name:         exclTrue,
			Severity:     "info",
			ExcludeTests: true,
			Languages:    map[string]string{"go": pat},
		})
		registerTempDetector(t, &Detector{
			Name:         exclFalse,
			Severity:     "info",
			ExcludeTests: false,
			Languages:    map[string]string{"go": pat},
		})

		testTarget := writeTestTarget(t, dir, "mixed_test.go", "go", cleanGo)
		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors:    []string{exclTrue, exclFalse},
			Targets:      []Target{testTarget},
			ExcludeTests: false,
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		require.Equal(t, uint64(1), after-before, "test file with 1 opted-in detector must parse once")
		require.Len(t, res, 2)
		assert.Equal(t, 0, res[0].Result.FilesWalked)
		assert.Equal(t, 0, res[0].Result.Total)
		assert.Equal(t, 1, res[1].Result.FilesWalked)
		assert.Equal(t, 1, res[1].Result.Total)
	})

	t.Run("tsx_two_grammars_parse_once_each", func(t *testing.T) {
		tsxSrc := `import cp from "child_process";

export function Widget({ html, cmd }: { html: string; cmd: string }) {
	document.write(html);
	cp.exec(cmd);
	return <div dangerouslySetInnerHTML={{ __html: html }} />;
}
`
		abs := filepath.Join(dir, "Widget.tsx")
		require.NoError(t, os.WriteFile(abs, []byte(tsxSrc), 0o644))
		tsxTargets := []Target{
			{AbsPath: abs, GraphPath: "web/Widget.tsx", Language: "typescript"},
			{AbsPath: abs, GraphPath: "web/Widget.tsx", Language: "tsx"},
		}

		// All 3 detectors span both "typescript" and "tsx" grammars -> 2 parses.
		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors: []string{
				"js-document-write",
				"js-child-process-exec",
				"js-react-dangerously-set-inner-html",
			},
			Targets:      tsxTargets,
			ExcludeTests: true,
			Concurrency:  2,
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		require.Equal(t, uint64(2), after-before, "TSX fixture with typescript+tsx rules must parse once per grammar")
		require.Len(t, res, 3)
		for _, dr := range res {
			require.NoError(t, dr.Err)
			assert.Equal(t, 1, dr.Result.FilesWalked, "detector %s", dr.Detector)
			assert.Equal(t, 1, dr.Result.Total, "detector %s should fire", dr.Detector)
		}

		// Selecting only the two "typescript" detectors skips parsing the "tsx" target -> 1 parse.
		before = parser.ParseCount()
		resTSOnly, err := RunBundle(ctx, BundleOptions{
			Detectors: []string{
				"js-document-write",
				"js-child-process-exec",
			},
			Targets:      tsxTargets,
			ExcludeTests: true,
			Concurrency:  2,
		})
		after = parser.ParseCount()
		require.NoError(t, err)
		require.Equal(t, uint64(1), after-before, "TSX fixture with only typescript rules must parse once")
		require.Len(t, resTSOnly, 2)
		for _, dr := range resTSOnly {
			require.NoError(t, dr.Err)
			assert.Equal(t, 1, dr.Result.FilesWalked)
			assert.Equal(t, 1, dr.Result.Total)
		}
	})
}

func matchSignature(m Match) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s|%d|%d|%d|%d|%s|%s|%s|%s|%s|%q|",
		m.File, m.Line, m.EndLine, m.Column, m.EndCol,
		m.SymbolID, m.SymbolName, m.Detector, m.Severity, m.Language, m.Text)
	if m.Captures == nil {
		sb.WriteString("<nil>")
	} else {
		keys := make([]string, 0, len(m.Captures))
		for k := range m.Captures {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&sb, "%s=%q;", k, m.Captures[k])
		}
	}
	return sb.String()
}

func assertMatchMultisetEqual(t *testing.T, label string, got, want []Match) {
	t.Helper()
	require.Len(t, got, len(want), "%s: length mismatch", label)
	counts := make(map[string]int, len(want))
	for _, m := range want {
		counts[matchSignature(m)]++
	}
	for _, m := range got {
		sig := matchSignature(m)
		counts[sig]--
		if counts[sig] < 0 {
			t.Fatalf("%s: unexpected match %+v", label, m)
		}
	}
	for sig, rem := range counts {
		if rem != 0 {
			t.Fatalf("%s: missing match signature %s (remaining=%d)", label, sig, rem)
		}
	}
}

func assertBundleParityWithOracle(t *testing.T, got, want, untruncated []DetectorResult) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		g, w := got[i], want[i]
		assert.Equal(t, w.Detector, g.Detector)
		assert.Equal(t, w.Err, g.Err)
		assert.Equal(t, w.Result.FilesWalked, g.Result.FilesWalked, "detector %s", w.Detector)
		assert.Equal(t, w.Result.Total, g.Result.Total, "detector %s", w.Detector)
		assert.Equal(t, w.Result.Truncated, g.Result.Truncated, "detector %s", w.Detector)
		require.Len(t, g.Result.Matches, len(w.Result.Matches), "detector %s", w.Detector)

		// Verify monotonic (File, Line) order.
		for j := 1; j < len(g.Result.Matches); j++ {
			prev, cur := g.Result.Matches[j-1], g.Result.Matches[j]
			require.False(t, matchKeyLess(cur.File, cur.Line, prev.File, prev.Line),
				"detector %s: out-of-order matches at %d: (%s,%d) after (%s,%d)",
				w.Detector, j, cur.File, cur.Line, prev.File, prev.Line)
		}

		if !w.Result.Truncated {
			assertMatchMultisetEqual(t, w.Detector, g.Result.Matches, w.Result.Matches)
			continue
		}

		lastW := w.Result.Matches[len(w.Result.Matches)-1]
		lastG := g.Result.Matches[len(g.Result.Matches)-1]
		require.Equal(t, lastW.File, lastG.File, "detector %s cutoff file mismatch", w.Detector)
		require.Equal(t, lastW.Line, lastG.Line, "detector %s cutoff line mismatch", w.Detector)

		var gBefore, wBefore, gAt, wAt []Match
		for _, m := range g.Result.Matches {
			if matchKeyLess(m.File, m.Line, lastW.File, lastW.Line) {
				gBefore = append(gBefore, m)
			} else {
				gAt = append(gAt, m)
			}
		}
		for _, m := range w.Result.Matches {
			if matchKeyLess(m.File, m.Line, lastW.File, lastW.Line) {
				wBefore = append(wBefore, m)
			} else {
				wAt = append(wAt, m)
			}
		}
		assertMatchMultisetEqual(t, w.Detector+" before cutoff", gBefore, wBefore)
		require.Len(t, gAt, len(wAt), "detector %s retained count at cutoff mismatch", w.Detector)

		// Every retained match at lastKey must belong to the full untruncated multiset at lastKey.
		fullAtCounts := make(map[string]int)
		for _, m := range untruncated[i].Result.Matches {
			if m.File == lastW.File && m.Line == lastW.Line {
				fullAtCounts[matchSignature(m)]++
			}
		}
		for _, m := range gAt {
			sig := matchSignature(m)
			fullAtCounts[sig]--
			require.GreaterOrEqual(t, fullAtCounts[sig], 0,
				"detector %s: retained cutoff match not in untruncated multiset: %+v", w.Detector, m)
		}
	}
}

func TestRunBundle_ParityWithRunOracle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Temp detector without @match to test pickAnchor fallback and deterministic
	// tie-break between equal-length sibling captures (@a_rhs vs @z_lhs).
	noMatchDet := "test-parity-no-match-tiebreak"
	registerTempDetector(t, &Detector{
		Name:         noMatchDet,
		Severity:     "info",
		ExcludeTests: true,
		Languages: map[string]string{
			"go": `((binary_expression left: (identifier) @z_lhs operator: "+" right: (identifier) @a_rhs))`,
		},
	})
	// Temp detector with ONLY @match capture to verify Captures == nil.
	matchOnlyDet := "test-parity-match-only"
	registerTempDetector(t, &Detector{
		Name:         matchOnlyDet,
		Severity:     "warning",
		ExcludeTests: true,
		Languages: map[string]string{
			"go": `((defer_statement) @match)`,
		},
	})

	// Deliberately place later targets in slice order with lexicographically
	// earlier GraphPath so heap eviction and sorting are exercised.
	goZ := `package p

import "fmt"

func Late(v any, foo, bar int) {
	fmt.Println("z-1"); fmt.Println("z-2")
	a := v.(string)
	b := v.(int)
	_, _ = a, b
	_ = foo + bar
}
`
	goA := `package p

import "fmt"

func Early(v any, alpha, bravo int) {
	fmt.Println("café日本語-long-payload-for-rune-truncation-test")
	fmt.Println("a-2"); fmt.Println("a-3")
	x := v.(string)
	y := v.(int)
	_, _ = x, y
	defer func() {}()
	_ = alpha + bravo
}
`
	goM := `package p

import "fmt"

func Mid(v any) {
	fmt.Println("m-1")
	fmt.Println("m-2")
	c := v.(string)
	d := v.(int)
	_, _ = c, d
}
`
	goTest := `package p

import "fmt"

func TestSkip(v any) {
	fmt.Println("ignored")
	_ = v.(string)
}
`
	pySrc := `COLUMNS = "id, name"

def run(cursor, user_id, expr):
    cursor.execute(f"SELECT {COLUMNS} FROM users")
    cursor.execute(f"SELECT * FROM users WHERE id = {user_id}")
    return eval(expr)
`
	tsxSrc := `export function View({ raw }: { raw: string }) {
	document.write(raw);
	return <section dangerouslySetInnerHTML={{ __html: raw }} />;
}
`

	tGoZ := writeTestTarget(t, dir, "z_late.go", "go", goZ)
	tGoM := writeTestTarget(t, dir, "m_mid.go", "go", goM)
	tGoA := writeTestTarget(t, dir, "a_early.go", "go", goA)
	tGoTest := writeTestTarget(t, dir, "a_skip_test.go", "go", goTest)
	tPy := writeTestTarget(t, dir, "service.py", "python", pySrc)
	tsxAbs := filepath.Join(dir, "View.tsx")
	require.NoError(t, os.WriteFile(tsxAbs, []byte(tsxSrc), 0o644))
	tTS := Target{AbsPath: tsxAbs, GraphPath: "web/View.tsx", Language: "typescript"}
	tTSX := Target{AbsPath: tsxAbs, GraphPath: "web/View.tsx", Language: "tsx"}

	targets := []Target{tGoZ, tGoM, tGoA, tGoTest, tPy, tTS, tTSX}
	detectors := []string{
		"hygiene-go-fmt-println",
		"go-unchecked-type-assertion",
		noMatchDet,
		matchOnlyDet,
		"py-sqli-execute-fstring",
		"py-eval-use",
		"js-document-write",
		"js-react-dangerously-set-inner-html",
	}

	symLookup := func(graphPath string, line int) (string, string) {
		return fmt.Sprintf("%s::L%d", graphPath, line), fmt.Sprintf("fn_%d", line)
	}

	// Untruncated oracle for validating cutoff tie multisets.
	untruncated, err := runDetectorLoop(ctx, BundleOptions{
		Detectors:    detectors,
		Targets:      targets,
		SymbolLookup: symLookup,
		Limit:        500,
		MaxMatchText: 24,
		ExcludeTests: true,
		Concurrency:  1,
	})
	require.NoError(t, err)

	// Limit=3 forces both hygiene-go-fmt-println (7 hits, including same-line tie on a_early.go line 7)
	// and go-unchecked-type-assertion (6 hits) to exceed their independent limits.
	for _, conc := range []int{1, 4} {
		t.Run(fmt.Sprintf("concurrency_%d_with_ties", conc), func(t *testing.T) {
			opts := BundleOptions{
				Detectors:    detectors,
				Targets:      targets,
				SymbolLookup: symLookup,
				Limit:        3,
				MaxMatchText: 24,
				ExcludeTests: true,
				Concurrency:  conc,
			}
			want, err := runDetectorLoop(ctx, opts)
			require.NoError(t, err)
			got, err := RunBundle(ctx, opts)
			require.NoError(t, err)

			assertBundleParityWithOracle(t, got, want, untruncated)

			// Verify both high-hit detectors actually truncated independently.
			assert.True(t, got[0].Result.Truncated, "hygiene-go-fmt-println must truncate")
			assert.Equal(t, 7, got[0].Result.Total)
			assert.True(t, got[1].Result.Truncated, "go-unchecked-type-assertion must truncate")
			assert.Equal(t, 6, got[1].Result.Total)

			// Verify py-sqli-execute-fstring PostFilter dropped constant f-string and kept non-constant one.
			assert.Equal(t, 1, got[4].Result.Total, "py-sqli-execute-fstring must drop constant interpolation via PostFilter")
			assert.Equal(t, 5, got[4].Result.Matches[0].Line)
			// Verify py-eval-use also fired on the same Python tree.
			assert.Equal(t, 1, got[5].Result.Total)
			assert.Equal(t, 6, got[5].Result.Matches[0].Line)
		})
	}

	// Limit=2 splits the same-line tie on a_early.go line 7 across the cutoff boundary.
	for _, conc := range []int{1, 4} {
		t.Run(fmt.Sprintf("concurrency_%d_split_same_line_tie_cutoff", conc), func(t *testing.T) {
			opts := BundleOptions{
				Detectors:    detectors,
				Targets:      targets,
				SymbolLookup: symLookup,
				Limit:        2,
				MaxMatchText: 24,
				ExcludeTests: true,
				Concurrency:  conc,
			}
			want, err := runDetectorLoop(ctx, opts)
			require.NoError(t, err)
			got, err := RunBundle(ctx, opts)
			require.NoError(t, err)

			assertBundleParityWithOracle(t, got, want, untruncated)
			assert.True(t, got[0].Result.Truncated)
			assert.Equal(t, 7, got[0].Result.Total)
			assert.Len(t, got[0].Result.Matches, 2)
			assert.Equal(t, 6, got[0].Result.Matches[0].Line)
			assert.Equal(t, 7, got[0].Result.Matches[1].Line)
		})
	}

	// Deterministic no-tie-at-cutoff fixture: exact element-for-element equality.
	t.Run("no_tie_at_cutoff_exact_equality", func(t *testing.T) {
		noTieTargets := []Target{tGoZ, tGoM, tGoA}
		opts := BundleOptions{
			Detectors:    []string{"go-unchecked-type-assertion", noMatchDet},
			Targets:      noTieTargets,
			SymbolLookup: symLookup,
			Limit:        3,
			MaxMatchText: 24,
			ExcludeTests: true,
			Concurrency:  4,
		}
		want, err := runDetectorLoop(ctx, opts)
		require.NoError(t, err)
		got, err := RunBundle(ctx, opts)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})

	// Direct golden assertions pinning matchPrepared fields independently of Run.
	t.Run("golden_match_fields", func(t *testing.T) {
		got, err := RunBundle(ctx, BundleOptions{
			Detectors:    []string{"hygiene-go-fmt-println", noMatchDet, matchOnlyDet},
			Targets:      []Target{tGoA},
			SymbolLookup: symLookup,
			Limit:        50,
			MaxMatchText: 23, // lands mid-rune inside '本' (bytes 21..23) to exercise UTF-8 boundary walkback
			ExcludeTests: true,
			Concurrency:  1,
		})
		require.NoError(t, err)
		require.Len(t, got, 3)

		// 1. hygiene-go-fmt-println on line 6: `\tfmt.Println("café日本語-long-payload-for-rune-truncation-test")`
		// Tree-sitter columns are 0-based byte offsets: leading '\t' is col 0, call spans bytes [1, 68).
		m0 := got[0].Result.Matches[0]
		assert.Equal(t, "a_early.go", m0.File)
		assert.Equal(t, 6, m0.Line)
		assert.Equal(t, 6, m0.EndLine)
		assert.Equal(t, 1, m0.Column)
		assert.Equal(t, 68, m0.EndCol)
		assert.Equal(t, "hygiene-go-fmt-println", m0.Detector)
		assert.Equal(t, "info", m0.Severity)
		assert.Equal(t, "go", m0.Language)
		assert.Equal(t, "a_early.go::L6", m0.SymbolID)
		assert.Equal(t, "fn_6", m0.SymbolName)
		assert.True(t, strings.HasSuffix(m0.Text, "…"), "expected rune-safe truncation ellipsis, got %q", m0.Text)
		assert.True(t, utf8.ValidString(m0.Text), "truncated text must be valid UTF-8")
		// Original string starts with `fmt.Println("café日本語...`:
		// bytes 0..15: `fmt.Println("caf` (16 bytes)
		// bytes 16..17: `é` (2 bytes -> 18)
		// bytes 18..20: `日` (3 bytes -> 21)
		// bytes 21..23: `本` (3 bytes -> 24); cutting at 23 walks back to 21.
		assert.Equal(t, `fmt.Println("café日…`, m0.Text)
		assert.Equal(t, map[string]string{"pkg": "fmt", "fn": "Println"}, m0.Captures)
		assert.Equal(t, map[string]LineSpan{"pkg": {Start: 6, End: 6}, "fn": {Start: 6, End: 6}}, m0.CaptureSpans)
		_, hasMatchKey := m0.Captures["match"]
		assert.False(t, hasMatchKey, "@match must not be duplicated into Captures")

		// 2. noMatchDet on line 12: `\t_ = alpha + bravo` — "alpha" (len 5) and "bravo" (len 5) tie;
		// deterministic tie-break selects @a_rhs ("bravo") over @z_lhs ("alpha").
		require.Len(t, got[1].Result.Matches, 1)
		m1 := got[1].Result.Matches[0]
		assert.Equal(t, 12, m1.Line)
		assert.Equal(t, 12, m1.EndLine)
		assert.Equal(t, 13, m1.Column)
		assert.Equal(t, 18, m1.EndCol)
		assert.Equal(t, "bravo", m1.Text)
		assert.Equal(t, map[string]string{"z_lhs": "alpha", "a_rhs": "bravo"}, m1.Captures)

		// 3. matchOnlyDet on line 11: `\tdefer func() {}()` — only @match capture -> Captures == nil.
		require.Len(t, got[2].Result.Matches, 1)
		m2 := got[2].Result.Matches[0]
		assert.Equal(t, 11, m2.Line)
		assert.Equal(t, 11, m2.EndLine)
		assert.Equal(t, 1, m2.Column)
		assert.Equal(t, 18, m2.EndCol)
		assert.Equal(t, "defer func() {}()", m2.Text)
		assert.Nil(t, m2.Captures, "@match-only query must leave Captures nil")
	})
}

func TestRunBundle_EdgeOptionsAndDuplicates(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cleanGo := writeTestTarget(t, dir, "clean.go", "go", "package p\n\nfunc OK() {}\n")
	flaggedGo := writeTestTarget(t, dir, "flagged.go", "go", `package p

import "errors"

func Bad() error {
	err := errors.New("x")
	if err == nil {
		return err
	}
	return nil
}
`)

	t.Run("empty_detectors", func(t *testing.T) {
		res, err := RunBundle(ctx, BundleOptions{Detectors: nil, Targets: []Target{flaggedGo}})
		require.NoError(t, err)
		assert.Nil(t, res)

		res, err = RunBundle(ctx, BundleOptions{Detectors: []string{}, Targets: []Target{flaggedGo}})
		require.NoError(t, err)
		assert.Nil(t, res)
	})

	t.Run("empty_targets_and_defaults", func(t *testing.T) {
		res, err := RunBundle(ctx, BundleOptions{
			Detectors: []string{"go-inverted-err-check"},
			Targets:   nil,
		})
		require.NoError(t, err)
		require.Len(t, res, 1)
		assert.Equal(t, "go-inverted-err-check", res[0].Detector)
		assert.NoError(t, res[0].Err)
		assert.Equal(t, 0, res[0].Result.FilesWalked)
		assert.Nil(t, res[0].Result.Matches)
		assert.Nil(t, res[0].Result.Errors)

		// Default zero Resolver/Limit/MaxMatchText/Concurrency on clean file.
		res, err = RunBundle(ctx, BundleOptions{
			Detectors: []string{"go-inverted-err-check"},
			Targets:   []Target{cleanGo},
		})
		require.NoError(t, err)
		require.Len(t, res, 1)
		assert.NoError(t, res[0].Err)
		assert.Equal(t, 1, res[0].Result.FilesWalked)
		assert.Equal(t, 0, res[0].Result.Total)
		assert.Nil(t, res[0].Result.Matches)
		assert.Nil(t, res[0].Result.Errors)
	})

	t.Run("duplicate_detector_names", func(t *testing.T) {
		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors: []string{"go-inverted-err-check", "go-inverted-err-check"},
			Targets:   []Target{flaggedGo},
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		require.Equal(t, uint64(1), after-before, "duplicate detector names must still parse file once")
		require.Len(t, res, 2)
		assert.NoError(t, res[0].Err)
		assert.NoError(t, res[1].Err)
		assert.Equal(t, 1, res[0].Result.Total)
		assert.Equal(t, res[0].Result, res[1].Result)
	})

	t.Run("nil_resolver_for_language_normal_and_canceled", func(t *testing.T) {
		nilGoResolver := func(lang string) *sitter.Language {
			if lang == "go" {
				return nil
			}
			return DefaultLanguageResolver(lang)
		}

		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors: []string{"go-inverted-err-check"},
			Targets:   []Target{flaggedGo},
			Resolver:  nilGoResolver,
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		require.Equal(t, uint64(0), after-before, "nil language binding must not parse")
		require.Len(t, res, 1)
		assert.NoError(t, res[0].Err)
		assert.Equal(t, 1, res[0].Result.FilesWalked)
		assert.Nil(t, res[0].Result.Matches)
		assert.Nil(t, res[0].Result.Errors)

		// Pre-canceled context with FilesWalked > 0 must report context.Canceled (parity with Run).
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		before = parser.ParseCount()
		res, err = RunBundle(canceledCtx, BundleOptions{
			Detectors: []string{"go-inverted-err-check", "py-eval-use"},
			Targets:   []Target{flaggedGo},
			Resolver:  nilGoResolver,
		})
		after = parser.ParseCount()
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, uint64(0), after-before)
		require.Len(t, res, 2)
		assert.ErrorIs(t, res[0].Err, context.Canceled)
		assert.Equal(t, 1, res[0].Result.FilesWalked)
		// py-eval-use had FilesWalked == 0, matching Run returning (Result{}, nil).
		assert.NoError(t, res[1].Err)
		assert.Equal(t, 0, res[1].Result.FilesWalked)

		// Pre-canceled context with 0 eligible targets across all detectors returns nil error.
		res, err = RunBundle(canceledCtx, BundleOptions{
			Detectors: []string{"py-eval-use"},
			Targets:   []Target{flaggedGo},
			Resolver:  nilGoResolver,
		})
		require.NoError(t, err)
		require.Len(t, res, 1)
		assert.NoError(t, res[0].Err)
		assert.Equal(t, 0, res[0].Result.FilesWalked)
	})
}

func TestRunBundle_FailureIsolation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	flaggedGo := writeTestTarget(t, dir, "ok.go", "go", `package p

import "errors"

func Bad() error {
	err := errors.New("x")
	if err == nil {
		return err
	}
	return nil
}
`)

	t.Run("invalid_unknown_and_empty_detectors_do_not_suppress_peers", func(t *testing.T) {
		badDet := "test-invalid-pattern-detector"
		registerTempDetector(t, &Detector{
			Name:         badDet,
			Severity:     "error",
			ExcludeTests: true,
			Languages: map[string]string{
				"go": `(not_a_real_go_node_kind_xyz) @match`,
			},
		})

		res, err := RunBundle(ctx, BundleOptions{
			Detectors: []string{"", "unknown-detector-xyz", badDet, "go-inverted-err-check"},
			Targets:   []Target{flaggedGo},
		})
		require.NoError(t, err)
		require.Len(t, res, 4)

		assert.ErrorIs(t, res[0].Err, errNoQuery)
		assert.Equal(t, 0, res[0].Result.FilesWalked)

		assert.Error(t, res[1].Err)
		assert.Contains(t, res[1].Err.Error(), "unknown detector")
		assert.Equal(t, 0, res[1].Result.FilesWalked)

		assert.Error(t, res[2].Err)
		assert.Contains(t, res[2].Err.Error(), "invalid pattern")
		assert.Equal(t, 0, res[2].Result.FilesWalked)

		assert.NoError(t, res[3].Err)
		assert.Equal(t, 1, res[3].Result.FilesWalked)
		assert.Equal(t, 1, res[3].Result.Total)
	})

	t.Run("unreadable_refused_targets_zero_parses_and_error_cap", func(t *testing.T) {
		// 1. Out-of-root Confine refusal.
		confinedTarget := Target{
			AbsPath:   flaggedGo.AbsPath,
			GraphPath: "err_confine.go",
			Language:  "go",
			Confine: func(string) error {
				return errors.New("path escapes repository root")
			},
		}
		// 2. Missing file.
		missingTarget := Target{
			AbsPath:   filepath.Join(dir, "missing.go"),
			GraphPath: "err_missing.go",
			Language:  "go",
		}
		// 3. Directory path.
		subDir := filepath.Join(dir, "adir")
		require.NoError(t, os.MkdirAll(subDir, 0o755))
		dirTarget := Target{
			AbsPath:   subDir,
			GraphPath: "err_dir.go",
			Language:  "go",
		}
		// 4. Oversized file (> 4 MiB).
		bigPath := filepath.Join(dir, "oversized.go")
		require.NoError(t, os.WriteFile(bigPath, bytes.Repeat([]byte("a"), defaultMaxFileSize+1), 0o644))
		bigTarget := Target{
			AbsPath:   bigPath,
			GraphPath: "err_oversized.go",
			Language:  "go",
		}
		// 5. Binary NUL content.
		binPath := filepath.Join(dir, "binary.go")
		require.NoError(t, os.WriteFile(binPath, []byte("package p\n\x00func Bad() {}\n"), 0o644))
		binTarget := Target{
			AbsPath:   binPath,
			GraphPath: "err_binary.go",
			Language:  "go",
		}
		// 6. UTF-16 BOM content.
		utf16Path := filepath.Join(dir, "utf16.go")
		require.NoError(t, os.WriteFile(utf16Path, []byte{0xFF, 0xFE, 'p', 0, 'a', 0, 'c', 0, 'k', 0}, 0o644))
		utf16Target := Target{
			AbsPath:   utf16Path,
			GraphPath: "err_utf16.go",
			Language:  "go",
		}

		badTargets := []Target{confinedTarget, missingTarget, dirTarget, bigTarget, binTarget, utf16Target}

		// Verify each individual failure mode reports an error with 0 parses and 0 findings.
		for _, bt := range badTargets {
			before := parser.ParseCount()
			res, err := RunBundle(ctx, BundleOptions{
				Detectors:   []string{"go-inverted-err-check", "py-eval-use"},
				Targets:     []Target{bt},
				Concurrency: 1,
			})
			after := parser.ParseCount()
			require.NoError(t, err)
			assert.Equal(t, uint64(0), after-before, "target %s must incur 0 parses", bt.GraphPath)
			require.Len(t, res, 2)
			assert.Equal(t, 0, res[0].Result.Total, "target %s must yield 0 findings", bt.GraphPath)
			assert.Len(t, res[0].Result.Errors, 1, "target %s must record 1 error on eligible Go detector", bt.GraphPath)
			assert.Nil(t, res[1].Result.Errors, "target %s must record 0 errors on ineligible Python detector", bt.GraphPath)
		}

		// With 6 failing targets and Concurrency: 2, eligible Go detector caps Errors at exactly 2.
		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors:   []string{"go-inverted-err-check", "py-eval-use"},
			Targets:     badTargets,
			Concurrency: 2,
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		assert.Equal(t, uint64(0), after-before)
		require.Len(t, res, 2)
		assert.Equal(t, 0, res[0].Result.Total)
		assert.Equal(t, len(badTargets), res[0].Result.FilesWalked)
		assert.Len(t, res[0].Result.Errors, 2, "Errors must be capped at opts.Concurrency")
		assert.Equal(t, 0, res[1].Result.FilesWalked)
		assert.Nil(t, res[1].Result.Errors)
	})

	t.Run("cancellation_pre_between_targets_and_between_queries", func(t *testing.T) {
		// (a) Pre-canceled ctx: 0 parses.
		preCtx, preCancel := context.WithCancel(ctx)
		preCancel()
		before := parser.ParseCount()
		res, err := RunBundle(preCtx, BundleOptions{
			Detectors:   []string{"go-inverted-err-check"},
			Targets:     []Target{flaggedGo},
			Concurrency: 2,
		})
		after := parser.ParseCount()
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, uint64(0), after-before)
		require.Len(t, res, 1)
		assert.ErrorIs(t, res[0].Err, context.Canceled)

		// (b) Mid-scan cancellation between targets via Confine hook under Concurrency: 4.
		midCtx, midCancel := context.WithCancel(ctx)
		defer midCancel()
		var confineCalls atomic.Int32
		var cancelOnce sync.Once
		manyTargets := make([]Target, 32)
		for i := range manyTargets {
			manyTargets[i] = writeTestTarget(t, dir, fmt.Sprintf("cancel_%02d.go", i), "go", "package p\n\nfunc F() {}\n")
			manyTargets[i].Confine = func(string) error {
				if confineCalls.Add(1) >= 2 {
					cancelOnce.Do(midCancel)
				}
				return nil
			}
		}
		before = parser.ParseCount()
		res, err = RunBundle(midCtx, BundleOptions{
			Detectors:   []string{"go-inverted-err-check"},
			Targets:     manyTargets,
			Concurrency: 4,
		})
		after = parser.ParseCount()
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, res, 1)
		assert.ErrorIs(t, res[0].Err, context.Canceled)
		assert.Less(t, after-before, uint64(len(manyTargets)), "mid-scan cancel should skip remaining targets")

		// (c) Mid-scan cancellation between queries on 1 target (Concurrency: 1).
		qCtx, qCancel := context.WithCancel(ctx)
		defer qCancel()
		var calls1, calls2 atomic.Int32
		d1 := "test-cancel-between-q1"
		d2 := "test-cancel-between-q2"
		pat := `((function_declaration name: (identifier) @fn) @match)`
		registerTempDetector(t, &Detector{
			Name:         d1,
			Severity:     "info",
			ExcludeTests: true,
			Languages:    map[string]string{"go": pat},
			PostFilter: func(parser.QueryResult, []byte) bool {
				calls1.Add(1)
				qCancel()
				return true
			},
		})
		registerTempDetector(t, &Detector{
			Name:         d2,
			Severity:     "info",
			ExcludeTests: true,
			Languages:    map[string]string{"go": pat},
			PostFilter: func(parser.QueryResult, []byte) bool {
				calls2.Add(1)
				return true
			},
		})
		before = parser.ParseCount()
		res, err = RunBundle(qCtx, BundleOptions{
			Detectors:   []string{d1, d2},
			Targets:     []Target{flaggedGo},
			Concurrency: 1,
		})
		after = parser.ParseCount()
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, uint64(1), after-before)
		assert.GreaterOrEqual(t, calls1.Load(), int32(1))
		assert.Equal(t, int32(0), calls2.Load(), "second detector must not run after first cancels ctx")
		require.Len(t, res, 2)
		assert.ErrorIs(t, res[0].Err, context.Canceled)
		assert.ErrorIs(t, res[1].Err, context.Canceled)
	})

	t.Run("cross_request_freshness", func(t *testing.T) {
		freshPath := filepath.Join(dir, "fresh.go")
		cleanSrc := "package p\n\nimport \"errors\"\n\nfunc Check() error {\n\terr := errors.New(\"x\")\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n"
		buggySrc := "package p\n\nimport \"errors\"\n\nfunc Check() error {\n\terr := errors.New(\"x\")\n\tif err == nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n"
		target := Target{AbsPath: freshPath, GraphPath: "fresh.go", Language: "go"}

		require.NoError(t, os.WriteFile(freshPath, []byte(cleanSrc), 0o644))
		res1, err := RunBundle(ctx, BundleOptions{
			Detectors: []string{"go-inverted-err-check"},
			Targets:   []Target{target},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, res1[0].Result.Total)

		require.NoError(t, os.WriteFile(freshPath, []byte(buggySrc), 0o644))
		res2, err := RunBundle(ctx, BundleOptions{
			Detectors: []string{"go-inverted-err-check"},
			Targets:   []Target{target},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, res2[0].Result.Total)

		require.NoError(t, os.WriteFile(freshPath, []byte(cleanSrc), 0o644))
		res3, err := RunBundle(ctx, BundleOptions{
			Detectors: []string{"go-inverted-err-check"},
			Targets:   []Target{target},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, res3[0].Result.Total)
	})
}

func TestRunBundle_HighMatchBoundedRetention(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	ascTargets := make([]Target, 20)
	for i := 0; i < 20; i++ {
		src := makeHighMatchGoFile("bounded", i, 120, i == 5 || i == 15)
		ascTargets[i] = writeTestTarget(t, dir, fmt.Sprintf("f_%02d.go", i), "go", src)
	}
	revTargets := make([]Target, len(ascTargets))
	for i := range ascTargets {
		revTargets[i] = ascTargets[len(ascTargets)-1-i]
	}

	detectors := []string{"hygiene-go-fmt-println", "go-inverted-err-check"}
	oracle, err := runDetectorLoop(ctx, BundleOptions{
		Detectors:    detectors,
		Targets:      ascTargets,
		Limit:        10,
		ExcludeTests: true,
		Concurrency:  4,
	})
	require.NoError(t, err)
	require.Equal(t, 2400, oracle[0].Result.Total)
	require.True(t, oracle[0].Result.Truncated)
	require.Len(t, oracle[0].Result.Matches, 10)
	require.Equal(t, 2, oracle[1].Result.Total)
	require.False(t, oracle[1].Result.Truncated)

	for _, tc := range []struct {
		name    string
		targets []Target
	}{
		{"ascending_cutoff_fast_drop", ascTargets},
		{"reversed_heap_eviction", revTargets},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RunBundle(ctx, BundleOptions{
				Detectors:    detectors,
				Targets:      tc.targets,
				Limit:        10,
				ExcludeTests: true,
				Concurrency:  4,
			})
			require.NoError(t, err)
			require.Len(t, got, 2)

			assert.Equal(t, 2400, got[0].Result.Total)
			assert.True(t, got[0].Result.Truncated)
			assert.Equal(t, oracle[0].Result.Matches, got[0].Result.Matches)

			assert.Equal(t, 2, got[1].Result.Total)
			assert.False(t, got[1].Result.Truncated)
			assert.Equal(t, oracle[1].Result.Matches, got[1].Result.Matches)
		})
	}
}

func TestRunBundle_BoundaryConditions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	t.Run("readBoundedFile_exact_cap_and_empty", func(t *testing.T) {
		// Exact defaultMaxFileSize (4 MiB): must succeed and report the planted finding.
		prefix := "package p\n\nimport \"errors\"\n\nfunc F() error {\n\terr := errors.New(\"x\")\n\tif err == nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n//"
		exactBytes := make([]byte, defaultMaxFileSize)
		copy(exactBytes, prefix)
		for i := len(prefix); i < len(exactBytes)-1; i++ {
			exactBytes[i] = 'a'
		}
		exactBytes[len(exactBytes)-1] = '\n'
		exactPath := filepath.Join(dir, "exact_4mib.go")
		require.NoError(t, os.WriteFile(exactPath, exactBytes, 0o644))

		// 0-byte empty file: must succeed with 0 errors and 0 findings.
		emptyPath := filepath.Join(dir, "empty.go")
		require.NoError(t, os.WriteFile(emptyPath, nil, 0o644))

		targets := []Target{
			{AbsPath: exactPath, GraphPath: "exact_4mib.go", Language: "go"},
			{AbsPath: emptyPath, GraphPath: "empty.go", Language: "go"},
		}
		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors:   []string{"go-inverted-err-check"},
			Targets:     targets,
			Concurrency: 2,
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		assert.Equal(t, uint64(2), after-before)
		require.Len(t, res, 1)
		require.NoError(t, res[0].Err)
		assert.Nil(t, res[0].Result.Errors)
		assert.Equal(t, 2, res[0].Result.FilesWalked)
		require.Equal(t, 1, res[0].Result.Total)
		assert.Equal(t, "exact_4mib.go", res[0].Result.Matches[0].File)
		assert.Equal(t, 7, res[0].Result.Matches[0].Line)
	})

	t.Run("limit_one_ascending_and_reversed", func(t *testing.T) {
		asc := make([]Target, 6)
		for i := 0; i < 6; i++ {
			src := makeHighMatchGoFile("limone", i, 15, false)
			asc[i] = writeTestTarget(t, dir, fmt.Sprintf("lim1_%02d.go", i), "go", src)
		}
		rev := make([]Target, len(asc))
		for i := range asc {
			rev[i] = asc[len(asc)-1-i]
		}

		oracle, err := runDetectorLoop(ctx, BundleOptions{
			Detectors:    []string{"hygiene-go-fmt-println"},
			Targets:      asc,
			Limit:        1,
			ExcludeTests: true,
			Concurrency:  4,
		})
		require.NoError(t, err)
		require.Equal(t, 90, oracle[0].Result.Total)
		require.True(t, oracle[0].Result.Truncated)
		require.Len(t, oracle[0].Result.Matches, 1)

		for _, tc := range []struct {
			name    string
			targets []Target
		}{
			{"ascending", asc},
			{"reversed", rev},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := RunBundle(ctx, BundleOptions{
					Detectors:    []string{"hygiene-go-fmt-println"},
					Targets:      tc.targets,
					Limit:        1,
					ExcludeTests: true,
					Concurrency:  4,
				})
				require.NoError(t, err)
				require.Len(t, got, 1)
				require.NoError(t, got[0].Err)
				assert.Equal(t, 90, got[0].Result.Total)
				assert.True(t, got[0].Result.Truncated)
				assert.Equal(t, oracle[0].Result.Matches, got[0].Result.Matches)
			})
		}
	})

	t.Run("multilang_partial_compile_cleanup", func(t *testing.T) {
		partialDet := "test-partial-compile-multilang"
		registerTempDetector(t, &Detector{
			Name:         partialDet,
			Severity:     "warning",
			ExcludeTests: true,
			Languages: map[string]string{
				"go":     `((function_declaration name: (identifier) @fn) @match)`,
				"python": `((invalid_syntax_node_that_fails`,
			},
		})
		goTarget := writeTestTarget(t, dir, "partial.go", "go", "package p\n\nimport \"errors\"\n\nfunc F() error {\n\terr := errors.New(\"x\")\n\tif err == nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n")
		pyTarget := writeTestTarget(t, dir, "partial.py", "python", "eval(user_input)\n")

		res, err := RunBundle(ctx, BundleOptions{
			Detectors:   []string{partialDet, "go-inverted-err-check", "py-eval-use"},
			Targets:     []Target{goTarget, pyTarget},
			Concurrency: 2,
		})
		require.NoError(t, err)
		require.Len(t, res, 3)

		assert.Error(t, res[0].Err, "partially-valid multi-lang detector must fail cleanly")
		assert.Equal(t, 0, res[0].Result.FilesWalked)
		assert.Nil(t, res[0].Result.Matches)

		require.NoError(t, res[1].Err)
		assert.Equal(t, 1, res[1].Result.Total)
		require.NoError(t, res[2].Err)
		assert.Equal(t, 1, res[2].Result.Total)
	})
}

func TestRunBundle_InMemorySourceParseErrorsAndUncappedErrorPaths(t *testing.T) {
	ctx := t.Context()

	t.Run("single_parse_in_memory_and_non_nil_empty_source", func(t *testing.T) {
		reviewDets := DetectorsByCategory(CategoryReview)
		names := make([]string, len(reviewDets))
		for i, d := range reviewDets {
			names[i] = d.Name
		}
		src := []byte("package p\n\nfunc F(v any) string {\n\ts := v.(string)\n\treturn s\n}\n")
		before := parser.ParseCount()
		res, err := RunBundle(ctx, BundleOptions{
			Detectors: names,
			Targets: []Target{
				{
					AbsPath:   "/inmem/a.go",
					GraphPath: "\x00t:0",
					Language:  "go",
					Source:    src,
				},
				{
					AbsPath:   "/inmem/empty.go",
					GraphPath: "\x00t:1",
					Language:  "go",
					Source:    []byte{},
				},
			},
			ExcludeTests: true,
			Concurrency:  1,
		})
		after := parser.ParseCount()
		require.NoError(t, err)
		assert.Equal(t, uint64(2), after-before, "each Go in-memory target parses exactly once across all review detectors")

		var found bool
		for _, dr := range res {
			require.NoError(t, dr.Err)
			assert.Empty(t, dr.Result.ErrorPaths)
			assert.Empty(t, dr.Result.ParseErrors)
			for _, m := range dr.Result.Matches {
				if m.Detector == "go-unchecked-type-assertion" && m.File == "\x00t:0" {
					found = true
				}
			}
		}
		assert.True(t, found)
	})

	t.Run("uncapped_error_paths_and_parse_errors_with_capped_errors", func(t *testing.T) {
		broken := []byte("package p\nfunc F(v any) {\n\ts := v.(string)\n\tfunc ???\n}\n")
		targets := []Target{
			{AbsPath: "/e4.go", GraphPath: "e4.go", Language: "go", Source: []byte{0, 1}},
			{AbsPath: "/e1.go", GraphPath: "e1.go", Language: "go", Source: []byte{0, 2}},
			{AbsPath: "/e3.go", GraphPath: "e3.go", Language: "go", Source: []byte{0, 3}},
			{AbsPath: "/e2.go", GraphPath: "e2.go", Language: "go", Source: []byte{0, 4}},
			{AbsPath: "/broken.go", GraphPath: "broken.go", Language: "go", Source: broken},
		}
		res, err := RunBundle(ctx, BundleOptions{
			Detectors:   []string{"go-unchecked-type-assertion", "go-inverted-err-check"},
			Targets:     targets,
			Concurrency: 2,
		})
		require.NoError(t, err)
		require.Len(t, res, 2)
		for _, dr := range res {
			require.NoError(t, dr.Err)
			assert.Len(t, dr.Result.Errors, 2, "Errors must remain capped at Concurrency")
			assert.Equal(t, []string{"e1.go", "e2.go", "e3.go", "e4.go"}, dr.Result.ErrorPaths, "ErrorPaths must be uncapped and sorted")
			assert.Equal(t, []string{"broken.go"}, dr.Result.ParseErrors, "ParseErrors must record syntax-broken targets")
		}
		assert.NotEmpty(t, res[0].Result.Matches, "recovered matches on syntax-broken target must still surface")
	})
}
