package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// pendingTargetLanguage is one language's fixture for a symbol edit that
// names a declaration only the pending bytes of its file hold.
type pendingTargetLanguage struct {
	name      string
	file      string
	extractor func() parser.Extractor
	// source renders the file with the first declaration named first and
	// returning value.
	source func(first string, value int) string
	// decl renders the first declaration alone, as old_source / new_source.
	decl func(name string, value int) string
}

var pendingTargetLanguages = []pendingTargetLanguage{
	{
		name: "go", file: "main.go",
		extractor: func() parser.Extractor { return languages.NewGoExtractor() },
		source: func(first string, value int) string {
			return "package p\n\nfunc " + first + "() int { return " + itoa(value) + " }\n\nfunc Sibling() int { return 0 }\n"
		},
		decl: func(name string, value int) string { return "func " + name + "() int { return " + itoa(value) + " }" },
	},
	{
		name: "typescript", file: "main.ts",
		extractor: func() parser.Extractor { return languages.NewTypeScriptExtractor() },
		source: func(first string, value int) string {
			return "export function " + first + "(): number {\n  return " + itoa(value) + ";\n}\n\nexport function Sibling(): number {\n  return 0;\n}\n"
		},
		decl: func(name string, value int) string {
			return "export function " + name + "(): number {\n  return " + itoa(value) + ";\n}"
		},
	},
	{
		name: "python", file: "main.py",
		extractor: func() parser.Extractor { return languages.NewPythonExtractor() },
		source: func(first string, value int) string {
			return "def " + first + "():\n    return " + itoa(value) + "\n\n\ndef Sibling():\n    return 0\n"
		},
		decl: func(name string, value int) string { return "def " + name + "():\n    return " + itoa(value) },
	},
}

// pendingTargetServer indexes one committed fixture file and returns a
// session whose edits acknowledge at disk commit, before the graph publishes.
func pendingTargetServer(t *testing.T, lang pendingTargetLanguage, files map[string]string) (*Server, *store_sqlite.Store, string, context.Context) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	require.NoError(t, os.Mkdir(root, 0700))
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0600))
	}
	checkoutMutationGit(t, root, "init", "-q")
	checkoutMutationGit(t, root, "add", ".")
	checkoutMutationGit(t, root, "commit", "-q", "-m", "pending target baseline")
	store, err := store_sqlite.Open(filepath.Join(base, "edit.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	s, _ := freshnessLifecycleTrackedServer(t, store, root, 5, lang.extractor())
	s.editAckMode = config.EditAckLocal
	ctx, cancel := context.WithTimeout(freshnessLifecycleSession(t, s), 20*time.Second)
	t.Cleanup(cancel)
	return s, store, root, ctx
}

// requirePendingSymbolOutcome accepts a successful edit or the typed,
// retryable refusal that names a still-pending receipt and wrote nothing.
func requirePendingSymbolOutcome(t *testing.T, res *mcplib.CallToolResult, path, before, after string) {
	t.Helper()
	disk, err := os.ReadFile(path)
	require.NoError(t, err)
	if res.IsError {
		var refusal StructuredError
		require.NoError(t, json.Unmarshal([]byte(resultText(res)), &refusal),
			"a symbol that is on disk got an untyped refusal while its file was pending: %s", resultText(res))
		require.Equal(t, ErrCodeSymbolEditPending, refusal.ErrorCode)
		require.True(t, refusal.Retriable)
		require.NotEmpty(t, refusal.Data["reindex_receipt"])
		require.Equal(t, before, string(disk), "a retryable refusal must not write")
		return
	}
	require.Equal(t, "applied", resultJSON(t, res)["status"])
	require.Equal(t, after, string(disk))
}

// Two symbol edits on one file, the second sent while the first one's graph
// publication is held: the second names a declaration that only the pending
// bytes hold, so the graph has no row for it yet.
func TestRegisteredEditSymbolTargetsDeclarationOnlyPendingBytesHold(t *testing.T) {
	for _, lang := range pendingTargetLanguages {
		t.Run(lang.name, func(t *testing.T) { editSymbolTargetsPendingDeclaration(t, lang, true) })
		// Without a projection the current bytes cannot be read from the
		// graph side at all; the pending receipt still types the refusal.
		t.Run(lang.name+"/no projection", func(t *testing.T) {
			previous := pendingFileProjections
			pendingFileProjections = newPendingProjections()
			pendingFileProjections.enabled = false
			t.Cleanup(func() { pendingFileProjections = previous })
			editSymbolTargetsPendingDeclaration(t, lang, false)
		})
	}
}

// With projected is true the pending projection of the current bytes
// resolves the declaration, so the edit must apply.
func editSymbolTargetsPendingDeclaration(t *testing.T, lang pendingTargetLanguage, projected bool) {
	before := lang.source("Original", 1)
	s, store, root, ctx := pendingTargetServer(t, lang, map[string]string{lang.file: before})
	path := filepath.Join(root, lang.file)
	graphPath := "repo/" + lang.file
	require.NotNil(t, store.GetNode(graphPath+"::Original"))

	release, err := store.HoldWriteGate(ctx)
	require.NoError(t, err)
	defer release()

	first := freshnessLifecycleCall(t, s, ctx, 10, "edit_symbol", map[string]any{
		"id": graphPath + "::Original", "old_source": lang.decl("Original", 1), "new_source": lang.decl("Renamed", 2), "format": "json",
	})
	require.Equal(t, "committed", first["disk_status"])
	require.Equal(t, "pending", first["graph_status"])
	require.Nil(t, store.GetNode(graphPath+"::Renamed"), "the renamed declaration must not be published yet")
	renamed := lang.source("Renamed", 2)

	second, err := externalVersionRegisteredCall(s, ctx, 11, "edit_symbol", map[string]any{
		"id": graphPath + "::Renamed", "old_source": lang.decl("Renamed", 2), "new_source": lang.decl("Renamed", 3), "format": "json",
	})
	require.NoError(t, err)
	requirePendingSymbolOutcome(t, second, path, renamed, lang.source("Renamed", 3))
	if projected {
		require.False(t, second.IsError, "the pending projection holds the declaration: %s", resultText(second))
	}
}

// A move that names the declaration where an earlier, still-publishing move
// put it: the graph still lists it in its old file.
func TestRegisteredMoveSymbolTargetsDeclarationOnlyPendingBytesHold(t *testing.T) {
	lang := pendingTargetLanguages[0]
	s, store, root, ctx := pendingTargetServer(t, lang, map[string]string{
		"a.go": "package p\n\nfunc Mover() int { return 1 }\n\nfunc Stay() int { return 0 }\n",
		"b.go": "package p\n\nfunc Other() int { return 0 }\n",
	})
	require.NotNil(t, store.GetNode("repo/a.go::Mover"))

	release, err := store.HoldWriteGate(ctx)
	require.NoError(t, err)
	defer release()

	first := freshnessLifecycleCall(t, s, ctx, 10, "move_symbol", map[string]any{
		"id": "repo/a.go::Mover", "target_file": "repo/b.go", "format": "json",
	})
	require.Equal(t, true, first["same_package"])
	require.Nil(t, store.GetNode("repo/b.go::Mover"), "the moved declaration must not be published yet")
	movedB, err := os.ReadFile(filepath.Join(root, "b.go"))
	require.NoError(t, err)
	require.Contains(t, string(movedB), "func Mover() int { return 1 }")

	back, err := externalVersionRegisteredCall(s, ctx, 11, "move_symbol", map[string]any{
		"id": "repo/b.go::Mover", "target_file": "repo/a.go", "format": "json",
	})
	require.NoError(t, err)
	diskA, err := os.ReadFile(filepath.Join(root, "a.go"))
	require.NoError(t, err)
	diskB, err := os.ReadFile(filepath.Join(root, "b.go"))
	require.NoError(t, err)
	require.False(t, back.IsError, "the pending projection holds the moved declaration: %s", resultText(back))
	require.Contains(t, string(diskA), "func Mover() int { return 1 }")
	require.NotContains(t, string(diskB), "func Mover()")
}

// symbolEditAttempts sends one symbol-targeted edit until it applies. A
// typed retryable refusal is retried; any other refusal is returned as err.
// It does not fail the test itself, so it can run off the test goroutine.
func symbolEditAttempts(s *Server, ctx context.Context, ids *atomic.Int64, tool string, args map[string]any) (first time.Duration, refusals int, err error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		started := time.Now()
		res, callErr := externalVersionRegisteredCall(s, ctx, int(ids.Add(1)), tool, args)
		if first == 0 {
			first = time.Since(started)
		}
		if callErr != nil {
			return first, refusals, callErr
		}
		if !res.IsError {
			return first, refusals, nil
		}
		var refusal StructuredError
		if json.Unmarshal([]byte(resultText(res)), &refusal) != nil || refusal.ErrorCode != ErrCodeSymbolEditPending || !refusal.Retriable {
			return first, refusals, fmt.Errorf("%s %v got a refusal that is not the typed retryable one: %s", tool, args["id"], resultText(res))
		}
		if time.Now().After(deadline) {
			return first, refusals, fmt.Errorf("%s %v kept refusing: %s", tool, args["id"], resultText(res))
		}
		refusals++
		time.Sleep(5 * time.Millisecond)
	}
}

func logEditLatencies(t *testing.T, label string, latencies []time.Duration, refusals int) {
	t.Helper()
	slices.Sort(latencies)
	at := func(q float64) time.Duration { return latencies[int(q*float64(len(latencies)-1))] }
	t.Logf("%s: edits=%d refusals=%d first-attempt p50=%v p95=%v max=%v",
		label, len(latencies), refusals, at(0.5), at(0.95), latencies[len(latencies)-1])
}

// One hundred symbol edits per language on one file, in overlapping pairs:
// each pair renames the declaration the previous pair created while a second
// edit of an unchanged sibling races it. Each pair starts as soon as the
// previous one is acknowledged, inside its publication window, and no edit
// may get an untyped not-found or ambiguity refusal.
func TestSymbolEditsOverlappingSameFilePublicationNeverUntyped(t *testing.T) {
	for _, lang := range pendingTargetLanguages {
		t.Run(lang.name, func(t *testing.T) {
			s, _, root, ctx := pendingTargetServer(t, lang, map[string]string{lang.file: lang.source("Chain0", 0)})
			graphPath := "repo/" + lang.file
			var ids atomic.Int64
			ids.Store(100)
			var (
				latencies []time.Duration
				refusals  int
			)
			for i := range 50 {
				type outcome struct {
					took    time.Duration
					refused int
					err     error
				}
				sibling := make(chan outcome, 1)
				go func() {
					var out outcome
					out.took, out.refused, out.err = symbolEditAttempts(s, ctx, &ids, "edit_symbol", map[string]any{
						"id": graphPath + "::Sibling", "old_source": "return " + itoa(i), "new_source": "return " + itoa(i+1), "format": "json",
					})
					sibling <- out
				}()
				took, refused, err := symbolEditAttempts(s, ctx, &ids, "edit_symbol", map[string]any{
					"id":         graphPath + "::Chain" + itoa(i),
					"old_source": "Chain" + itoa(i) + "()", "new_source": "Chain" + itoa(i+1) + "()", "format": "json",
				})
				other := <-sibling
				require.NoError(t, err, "edit %d", 2*i)
				require.NoError(t, other.err, "edit %d", 2*i+1)
				latencies = append(latencies, took, other.took)
				refusals += refused + other.refused
			}
			disk, err := os.ReadFile(filepath.Join(root, lang.file))
			require.NoError(t, err)
			require.Contains(t, string(disk), "Chain50()")
			require.Contains(t, string(disk), "return 50")
			logEditLatencies(t, lang.name+" edit_symbol", latencies, refusals)
		})
	}
	t.Run("go move_symbol", func(t *testing.T) {
		s, _, root, ctx := pendingTargetServer(t, pendingTargetLanguages[0], map[string]string{
			"a.go": "package p\n\nfunc Mover() int { return 1 }\n\nfunc Stay() int { return 0 }\n",
			"b.go": "package p\n\nfunc Other() int { return 0 }\n",
		})
		var ids atomic.Int64
		ids.Store(100)
		var (
			latencies []time.Duration
			refusals  int
		)
		from, to := "a.go", "b.go"
		for range 100 {
			took, refused, err := symbolEditAttempts(s, ctx, &ids, "move_symbol", map[string]any{
				"id": "repo/" + from + "::Mover", "target_file": "repo/" + to, "format": "json",
			})
			require.NoError(t, err)
			latencies = append(latencies, took)
			refusals += refused
			from, to = to, from
		}
		disk, err := os.ReadFile(filepath.Join(root, from))
		require.NoError(t, err)
		require.Contains(t, string(disk), "func Mover() int { return 1 }")
		logEditLatencies(t, "go move_symbol", latencies, refusals)
	})
}
