package astquery

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
)

func TestRun_InMemorySourceAndUncappedErrorsAndParseErrors(t *testing.T) {
	t.Run("non_nil_empty_source_never_reads_disk_or_confine", func(t *testing.T) {
		confineCalled := false
		res, err := Run(t.Context(), Options{
			Detector: "go-unchecked-type-assertion",
			Targets: []Target{{
				AbsPath:   filepath.Join(t.TempDir(), "does-not-exist.go"),
				GraphPath: "empty.go",
				Language:  "go",
				Source:    []byte{},
				Confine: func(string) error {
					confineCalled = true
					return nil
				},
			}},
		})
		require.NoError(t, err)
		assert.False(t, confineCalled)
		assert.Equal(t, 1, res.FilesWalked)
		assert.Empty(t, res.Errors)
		assert.Empty(t, res.ErrorPaths)
		assert.Empty(t, res.ParseErrors)
		assert.Empty(t, res.Matches)
	})

	t.Run("oversized_in_memory_source_rejected_with_error_path", func(t *testing.T) {
		huge := bytes.Repeat([]byte("a"), DefaultMaxFileSize+1)
		res, err := Run(t.Context(), Options{
			Detector: "go-unchecked-type-assertion",
			Targets: []Target{{
				AbsPath:   "/big.go",
				GraphPath: "big.go",
				Language:  "go",
				Source:    huge,
			}},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"big.go"}, res.ErrorPaths)
		assert.Len(t, res.Errors, 1)
	})

	t.Run("syntax_error_reported_in_parse_errors_while_preserving_matches", func(t *testing.T) {
		broken := []byte("package p\n\nfunc F(v any) {\n\ts := v.(string)\n\t_ = s\n\tfunc ??? broken\n}\n")
		res, err := Run(t.Context(), Options{
			Detector: "go-unchecked-type-assertion",
			Targets: []Target{{
				AbsPath:   "/broken.go",
				GraphPath: "broken.go",
				Language:  "go",
				Source:    broken,
			}},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"broken.go"}, res.ParseErrors)
		assert.Empty(t, res.ErrorPaths)
		assert.NotEmpty(t, res.Matches, "recovered matches must still be surfaced")

		// RunOnSource propagates ParseErrors and ErrorPaths too.
		resSrc, err := RunOnSource(t.Context(), Options{Detector: "go-unchecked-type-assertion"}, "broken.go", "go", broken)
		require.NoError(t, err)
		assert.Equal(t, []string{"broken.go"}, resSrc.ParseErrors)
		assert.Empty(t, resSrc.ErrorPaths)

		resBin, err := RunOnSource(t.Context(), Options{Detector: "go-unchecked-type-assertion"}, "bin.go", "go", []byte{0, 1, 2, 3})
		require.NoError(t, err)
		assert.Equal(t, []string{"bin.go"}, resBin.ErrorPaths)
		assert.Len(t, resBin.Errors, 1)
	})

	t.Run("uncapped_error_paths_while_errors_remain_capped", func(t *testing.T) {
		targets := []Target{
			{AbsPath: "/c.go", GraphPath: "c.go", Language: "go", Source: []byte{0, 1}},
			{AbsPath: "/a.go", GraphPath: "a.go", Language: "go", Source: []byte{0, 2}},
			{AbsPath: "/b.go", GraphPath: "b.go", Language: "go", Source: []byte{0, 3}},
			{AbsPath: "/d.go", GraphPath: "d.go", Language: "go", Source: []byte{0, 4}},
		}
		res, err := Run(t.Context(), Options{
			Detector:    "go-unchecked-type-assertion",
			Targets:     targets,
			Concurrency: 2,
		})
		require.NoError(t, err)
		assert.Len(t, res.Errors, 2, "Errors stays capped at Concurrency")
		assert.Equal(t, []string{"a.go", "b.go", "c.go", "d.go"}, res.ErrorPaths, "ErrorPaths is uncapped and sorted")
	})

	t.Run("single_target_inline_fast_path_honors_pre_cancel", func(t *testing.T) {
		preCtx, cancel := context.WithCancel(t.Context())
		cancel()
		before := parser.ParseCount()
		res, err := Run(preCtx, Options{
			Detector: "go-unchecked-type-assertion",
			Targets: []Target{{
				AbsPath:   "/a.go",
				GraphPath: "a.go",
				Language:  "go",
				Source:    []byte("package p\nfunc F(v any) { _ = v.(string) }\n"),
			}},
		})
		after := parser.ParseCount()
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, res.FilesWalked)
		assert.Equal(t, uint64(0), after-before)
		assert.Empty(t, res.Errors)
		assert.Empty(t, res.ErrorPaths)
	})

	t.Run("readBoundedFile_rejects_directory_non_regular", func(t *testing.T) {
		dir := t.TempDir()
		_, err := readBoundedFile(dir, DefaultMaxFileSize)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "directory")
		// Regular file succeeds.
		f := filepath.Join(dir, "ok.go")
		require.NoError(t, os.WriteFile(f, []byte("package p\n"), 0o644))
		b, err := readBoundedFile(f, DefaultMaxFileSize)
		require.NoError(t, err)
		assert.Equal(t, []byte("package p\n"), b)
	})
}

func TestRunRetainsRepeatedCaptureSpans(t *testing.T) {
	const source = "package p\nfunc f() {\n first()\n second()\n}\n"
	res, err := RunOnSource(t.Context(), Options{Pattern: `
		(block
			(statement_list
				. (expression_statement (call_expression function: (identifier) @callee))
				. (expression_statement (call_expression function: (identifier) @callee))
				.)) @match
	`}, "example.go", "go", []byte(source))
	require.NoError(t, err)
	require.Len(t, res.Matches, 1)
	match := res.Matches[0]
	assert.Equal(t, map[string]string{"callee": "second"}, match.Captures)
	assert.ElementsMatch(t, []LineSpan{{Start: 2, End: 5}, {Start: 3, End: 3}, {Start: 4, End: 4}}, match.CaptureSpans)

	wire, err := json.Marshal(match)
	require.NoError(t, err)
	var projected Match
	require.NoError(t, json.Unmarshal(wire, &projected))
	assert.Equal(t, match.Captures, projected.Captures)
	assert.Empty(t, projected.CaptureSpans)
}
