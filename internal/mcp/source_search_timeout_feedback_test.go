//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

func setupSourceSearchWalkCancellationFixture(t *testing.T) (*Server, string) {
	t.Helper()
	srv, root := setupTestServer(t)
	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.go"),
		[]byte("package a\n// needle alpha\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "deep", "b.go"),
		[]byte("package b\n// needle beta\n"), 0o644))
	return srv, root
}

func TestSourceSearchTimeoutScanCancellationDuringGroupedWalk(t *testing.T) {
	t.Run("verified prefix after cancel during ancestor lookup", func(t *testing.T) {
		srv, root := setupSourceSearchWalkCancellationFixture(t)
		var controls sourceSearchPhaseControls
		var opened []*os.Root
		var rootHandle *os.Root
		cancelled := false
		ctx := withSourceSearchPhaseHook(sourceSearchTextContext(root), func(c sourceSearchPhaseControls) {
			controls = c
		})
		ctx = withSourceSearchRootHook(ctx, func(reader *sourceSearchRoot) {
			rootHandle = reader.text.handle
			originalOpen := reader.text.openRoot
			reader.text.openRoot = func(parent *os.Root, name string) (*os.Root, error) {
				child, err := originalOpen(parent, name)
				if err == nil {
					opened = append(opened, child)
				}
				return child, err
			}
			originalLstat := reader.text.lstat
			reader.text.lstat = func(parent *os.Root, name string) (os.FileInfo, error) {
				info, err := originalLstat(parent, name)
				if err == nil && name == "deep" && !cancelled {
					cancelled = true
					require.NotNil(t, controls.CancelScan)
					controls.CancelScan()
				}
				return info, err
			}
		})
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(1), got["count"])
		match := got["matches"].([]any)[0].(map[string]any)
		require.Equal(t, "a.go", match["path"])
		require.Equal(t, false, got["count_is_exact"])
		require.Contains(t, got["partial_note"], "verified prefix")
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
		require.Equal(t, true, evidence["verified"])
		require.Equal(t, float64(1), evidence["files_scanned"])
		require.True(t, cancelled)
		require.NotNil(t, rootHandle)
		_, statErr := rootHandle.Stat(".")
		require.Error(t, statErr, "root handle must be closed")
		for _, handle := range opened {
			_, statErr = handle.Stat(".")
			require.Error(t, statErr, "borrowed ancestor descriptor must be closed")
		}
	})

	t.Run("cancel plus directory replacement invalidates attempt", func(t *testing.T) {
		srv, root := setupSourceSearchWalkCancellationFixture(t)
		var controls sourceSearchPhaseControls
		var opened []*os.Root
		var rootHandle *os.Root
		cancelled := false
		ctx := withSourceSearchPhaseHook(sourceSearchTextContext(root), func(c sourceSearchPhaseControls) {
			controls = c
		})
		ctx = withSourceSearchRootHook(ctx, func(reader *sourceSearchRoot) {
			rootHandle = reader.text.handle
			originalOpen := reader.text.openRoot
			reader.text.openRoot = func(parent *os.Root, name string) (*os.Root, error) {
				child, err := originalOpen(parent, name)
				if err != nil {
					return child, err
				}
				opened = append(opened, child)
				if name == "deep" && !cancelled {
					cancelled = true
					require.NotNil(t, controls.CancelScan)
					controls.CancelScan()
					deep := filepath.Join(root, "deep")
					require.NoError(t, os.Rename(deep, filepath.Join(t.TempDir(), "deep-old")))
					require.NoError(t, os.Mkdir(deep, 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(deep, "b.go"),
						[]byte("package b\n// needle beta\n"), 0o644))
				}
				return child, err
			}
		})
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(0), got["count"], "a replaced directory must invalidate the earlier match")
		require.Equal(t, false, got["count_is_exact"])
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
		require.Equal(t, false, evidence["verified"])
		require.Equal(t, float64(0), evidence["files_scanned"])
		require.True(t, cancelled)
		require.NotNil(t, rootHandle)
		_, statErr := rootHandle.Stat(".")
		require.Error(t, statErr, "root handle must be closed")
		for _, handle := range opened {
			_, statErr = handle.Stat(".")
			require.Error(t, statErr, "borrowed ancestor descriptor must be closed")
		}
	})
}

func sourceSearchRedactionFixture(t *testing.T) (*Server, string, context.Context) {
	t.Helper()
	srv, root := setupTestServer(t)
	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".env"), []byte(
		"DB_PASSWORD=EnvSecretValue123\n"+
			"FIRST_SECRET=HiddenSecret123\n"+
			"PLAIN=visible_marker\n"), 0o600))
	return srv, root, sourceSearchTextContext(root)
}

func TestSourceSearchTimeoutRedactionRegexRestored(t *testing.T) {
	srv, _, ctx := sourceSearchRedactionFixture(t)
	callJSON := func(args map[string]any) map[string]any {
		t.Helper()
		args["format"] = "json"
		res, err := callSourceSearchText(t, srv, ctx, args)
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		return resultJSON(t, res)
	}

	cases := []struct {
		name   string
		query  string
		regexp bool
		count  float64
		line   float64
		text   string
	}{
		{"literal key", "DB_PASSWORD", false, 1, 1, "DB_PASSWORD=«redacted»"},
		{"literal exact secret", "EnvSecretValue123", false, 0, 0, ""},
		{"literal secret prefix", "EnvSecretValue", false, 0, 0, ""},
		{"literal wrong prefix", "EnvSecretValue124", false, 0, 0, ""},
		{"literal redacted", "redacted", false, 0, 0, ""},
		{"literal placeholder", "«redacted»", false, 0, 0, ""},
		{"regex prefix", "DB_PASSWORD=.*", true, 1, 1, "DB_PASSWORD=«redacted»"},
		{"regex full", "^DB_PASSWORD=.+$", true, 1, 1, "DB_PASSWORD=«redacted»"},
		{"regex benign key on credential line", "^FIRST_SECRET=", true, 1, 2, "FIRST_SECRET=«redacted»"},
		{"regex right guess", "DB_PASSWORD=Env[S]", true, 0, 0, ""},
		{"regex wrong guess", "DB_PASSWORD=Env[X]", true, 0, 0, ""},
		{"regex visible matter", "visible_marker", true, 1, 3, "PLAIN=visible_marker"},
		{"regex alternation visible", "DB_PASSWORD|EnvSecretValue999", true, 1, 1, "DB_PASSWORD=«redacted»"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := callJSON(map[string]any{"query": tc.query, "regexp": tc.regexp})
			require.Equal(t, tc.count, got["count"], "result = %v", got)
			evidence := got["source_evidence"].(map[string]any)
			require.Equal(t, "complete", evidence["coverage"], "result = %v", got)
			require.Equal(t, true, evidence["corpus_complete"])
			require.NotContains(t, got, "partial_note")
			if tc.count == 1 {
				match := got["matches"].([]any)[0].(map[string]any)
				require.Equal(t, ".env", match["path"])
				require.Equal(t, tc.line, match["line"])
				require.Equal(t, tc.text, match["text"])
			}
		})
	}

	right := callJSON(map[string]any{"query": "EnvSecretValue123|PLAIN=visible_marker", "regexp": true})
	wrong := callJSON(map[string]any{"query": "EnvSecretValue999|PLAIN=visible_marker", "regexp": true})
	require.Equal(t, stripQueryJSON(t, wrong), stripQueryJSON(t, right), "right and wrong secret guesses must agree")
	require.Equal(t, float64(1), right["count"])
	require.Equal(t, 3.0, right["matches"].([]any)[0].(map[string]any)["line"])

	limited := callJSON(map[string]any{"query": "HiddenSecret|visible_marker", "regexp": true, "limit": 1})
	require.Equal(t, float64(1), limited["count"])
	match := limited["matches"].([]any)[0].(map[string]any)
	require.Equal(t, 3.0, match["line"], "a later visible match must fill the page")
	require.Equal(t, "PLAIN=visible_marker", match["text"])
	require.Equal(t, true, limited["_truncated_by_limit"])
	require.Equal(t, false, limited["count_is_exact"])

	partialSrv, partialRoot := setupTestServer(t)
	require.NoError(t, os.Remove(filepath.Join(partialRoot, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(partialRoot, "a.env"),
		[]byte("DB_PASSWORD=EnvSecretValue123\nPLAIN=visible_marker\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(partialRoot, "z.go"),
		[]byte("package z\n// ordinary\n"), 0o644))
	partialCtx := withSourceSearchHook(sourceSearchTextContext(partialRoot), func(stage sourceSearchStage, target string) error {
		if stage == sourceSearchStageBeforeScanFile && target == "z.go" {
			return errSourceSearchCutoff
		}
		return nil
	})
	res, err := callSourceSearchText(t, partialSrv, partialCtx, map[string]any{"query": "DB_PASSWORD=.*", "regexp": true, "format": "json"})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	got := resultJSON(t, res)
	require.Equal(t, float64(1), got["count"])
	require.Equal(t, "DB_PASSWORD=«redacted»", got["matches"].([]any)[0].(map[string]any)["text"])
	require.Equal(t, false, got["count_is_exact"])
	evidence := got["source_evidence"].(map[string]any)
	require.Equal(t, "partial", evidence["coverage"])
	require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
	require.Equal(t, true, evidence["verified"])
	require.Equal(t, float64(1), evidence["files_scanned"])

	t.Run("multiline credentials with CRLF", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		require.NoError(t, os.WriteFile(filepath.Join(root, "config.yaml"), []byte(
			"password: |\r\n  MultiSecretOne\r\n  MultiSecretTwo\r\nnote: visible_marker\r\n"), 0o600))
		ctx := sourceSearchTextContext(root)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{
			"query": "^note: visible_marker$", "regexp": true, "format": "json",
		})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(1), got["count"])
		match := got["matches"].([]any)[0].(map[string]any)
		require.Equal(t, 4.0, match["line"])
		require.Equal(t, "note: visible_marker", match["text"])
		require.Equal(t, "complete", got["source_evidence"].(map[string]any)["coverage"])

		for _, query := range []string{"MultiSecretOne", "MultiSecret"} {
			res, err = callSourceSearchText(t, srv, ctx, map[string]any{
				"query": query, "regexp": query == "MultiSecret", "format": "json",
			})
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			require.Equal(t, float64(0), resultJSON(t, res)["count"], "secret %q must stay withheld", query)
		}
	})

	t.Run("canonical pending-file regex", func(t *testing.T) {
		srv, root := setupTestServer(t)
		path := filepath.Join(root, ".env")
		require.NoError(t, os.WriteFile(path, []byte("DB_PASSWORD=EnvSecretValue123\n"), 0o600))
		files := []pendingTextFile{{abs: path, path: ".env", relative: ".env", indexer: srv.indexer}}
		rows, _, err := srv.scanPendingTextFiles(context.Background(), files, "DB_PASSWORD=.*", regexp.MustCompile("DB_PASSWORD=.*"), 10, &sourceTextUsage{})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "DB_PASSWORD=«redacted»", rows[0].Text)
	})
}

func sourceSearchCaseVariantPath(path string) (string, bool) {
	dir := filepath.Dir(path)
	for {
		base := filepath.Base(dir)
		alt := strings.ToUpper(base)
		if alt == base {
			alt = strings.ToLower(base)
		}
		if alt != base && alt != "." && alt != string(filepath.Separator) {
			suffix, err := filepath.Rel(dir, path)
			if err == nil && suffix != "." && !strings.HasPrefix(suffix, "..") {
				return filepath.Join(filepath.Dir(dir), alt, suffix), true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func setupSourceSearchStrictAliasFixture(t *testing.T) (srv *Server, root, sibling, outside string) {
	t.Helper()
	srv, root = setupTestServer(t)
	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	sibling, ok := sourceSearchCaseVariantPath(root)
	if !ok {
		t.Skip("cannot form a case variant of the fixture root")
	}
	// Only create the variant tree when the filesystem keeps it distinct.
	if _, err := os.Stat(sibling); err == nil {
		t.Skip("case variant already resolves to an existing path (case-insensitive filesystem)")
	}
	require.NoError(t, os.MkdirAll(sibling, 0o755))
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(sibling)) })
	rootInfo, err := os.Stat(root)
	require.NoError(t, err)
	siblingInfo, err := os.Stat(sibling)
	require.NoError(t, err)
	if os.SameFile(rootInfo, siblingInfo) {
		t.Skip("filesystem is case-insensitive")
	}
	outside = filepath.Join(sibling, "outside.go")
	require.NoError(t, os.WriteFile(outside,
		[]byte("package outside\n// CASE_ALIAS_MARKER\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "shared.go"),
		[]byte("package shared\n// CASE_ALIAS_MARKER\n"), 0o644))
	return srv, root, sibling, outside
}

func TestSourceSearchTimeoutStrictAliasContainment(t *testing.T) {
	t.Run("case-different sibling retarget before provisional read", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows lookup is case-insensitive")
		}
		srv, root, _, outside := setupSourceSearchStrictAliasFixture(t)
		link := filepath.Join(root, "link.go")
		if err := os.Symlink("shared.go", link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeProvisionalRead && target == "link.go" {
				require.NoError(t, os.Remove(link))
				require.NoError(t, os.Symlink(outside, link))
			}
			return nil
		})
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "CASE_ALIAS_MARKER", "format": "json"})
		require.NoError(t, err)
		require.True(t, res.IsError, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "escapes selected checkout")
	})

	t.Run("retarget between provisional read and verification", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		shared := filepath.Join(root, "shared.go")
		require.NoError(t, os.WriteFile(shared,
			[]byte("package shared\n// RETARGET_MARKER\n"), 0o644))
		outside := filepath.Join(t.TempDir(), "outside.go")
		require.NoError(t, os.WriteFile(outside,
			[]byte("package outside\n// RETARGET_MARKER\n"), 0o644))
		link := filepath.Join(root, "link.go")
		if err := os.Symlink("shared.go", link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		mutated := false
		ctx := withSourceSearchHook(sourceSearchTextContext(root), func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeVerifyRead && target == "link.go" && !mutated {
				mutated = true
				require.NoError(t, os.Remove(link))
				require.NoError(t, os.Symlink(outside, link))
			}
			return nil
		})
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "RETARGET_MARKER", "format": "json"})
		require.NoError(t, err)
		require.True(t, mutated)
		require.True(t, res.IsError, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "escapes selected checkout")
		require.NotContains(t, viewResultText(t, res), "RETARGET_MARKER")
	})

	t.Run("root reached through symlink alias", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("covered by Windows junction test")
		}
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		require.NoError(t, os.WriteFile(filepath.Join(root, "alias.go"),
			[]byte("package alias\n// ALIAS_ROOT_MARKER\n"), 0o644))
		aliasRoot := filepath.Join(t.TempDir(), "root-alias")
		if err := os.Symlink(root, aliasRoot); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		res, err := callSourceSearchText(t, srv, sourceSearchTextContext(aliasRoot),
			map[string]any{"query": "ALIAS_ROOT_MARKER", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		require.Equal(t, []string{"alias.go"}, searchTextMatchPaths(t, res))
	})

	// Direct predicate check independent of the host filesystem's case rules.
	if runtime.GOOS != "windows" {
		canonical := filepath.Join(string(filepath.Separator), "Vol", "Repo")
		other := filepath.Join(string(filepath.Separator), "Vol", "repo", "child")
		require.False(t, sourceSearchAliasWithinRoot(canonical, other))
		require.True(t, sourceSearchAliasWithinRoot(canonical, filepath.Join(canonical, "child")))
	}
}

func normalizeScopeSearchJSON(t *testing.T, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	payload := resultJSON(t, res)
	delete(payload, "query")
	if freshness, ok := payload["freshness"].(map[string]any); ok {
		delete(freshness, "waited_ms")
	}
	return payload
}

func TestSourceSearchTimeoutGrantScopeIsolation(t *testing.T) {
	newFixture := func(t *testing.T, savedScope bool) (*viewStack, string) {
		t.Helper()
		stack := newViewStackWithSibling(t)
		routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
		dir := filepath.Join(stack.worktreeRoot, "docs")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "probe.go"),
			[]byte("package probe\n// scope probe marker\n"), 0o644))
		stack.srv.freshnessWaiter = &fakeFreshnessWaiter{answer: func(int, string, string) (*indexer.CheckoutRefreshTicket, error) {
			t.Fatal("source search freshness metadata must not wait for graph publication")
			return nil, nil
		}}
		if savedScope {
			stack.srv.scopesOnce.Do(func() { stack.srv.scopes = &scopeStore{byName: map[string]SavedScope{}} })
			require.NoError(t, stack.srv.scopes.put(SavedScope{Name: "docs-only", Repos: []string{"repo"}, Paths: []string{"docs"}}))
		}
		grantPath := filepath.Join(t.TempDir(), "scope-grant.md")
		require.NoError(t, os.WriteFile(grantPath, []byte("scope probe marker grant\n"), 0o600))
		return stack, grantPath
	}
	setGrant := func(t *testing.T, stack *viewStack, entryPath string, grant config.FileGrant) {
		t.Helper()
		repos := stack.srv.configManager.Global().ReposSnapshot()
		found := false
		for i := range repos {
			if filepath.Clean(repos[i].Path) == filepath.Clean(entryPath) {
				repos[i].FileGrants = []config.FileGrant{grant}
				found = true
			}
		}
		require.True(t, found, "fixture repo %s not configured", entryPath)
		stack.srv.configManager.Global().ReplaceRepos(repos)
	}
	runSearch := func(t *testing.T, stack *viewStack, extra map[string]any, deadline string) *mcplib.CallToolResult {
		t.Helper()
		args := map[string]any{
			"query": "scope probe marker", "format": "json",
			requireFreshArgName: true, waitDeadlineArgName: deadline,
		}
		for k, v := range extra {
			args[k] = v
		}
		res, err := callStackSearchTextWithHook(t, stack, args, nil)
		require.NoError(t, err)
		return res
	}
	checkScenario := func(t *testing.T, entry func(*viewStack) string, extra map[string]any, savedScope bool) {
		t.Helper()
		stack, grantPath := newFixture(t, savedScope)
		grant, err := config.InspectFileGrant(grantPath)
		require.NoError(t, err)
		// Keep the explicit deadline below the tool's transport ceiling so
		// freshness reports the same fixed timestamp on both calls instead of
		// a per-call clamped instant that can cross a second boundary.
		deadline := time.Now().Add(30 * time.Second).UTC().Format(time.RFC3339Nano)
		for _, strict := range []bool{false, true} {
			args := map[string]any{}
			for k, v := range extra {
				args[k] = v
			}
			if strict {
				args[requireExactArgName] = true
			}
			baseline := runSearch(t, stack, args, deadline)
			require.False(t, baseline.IsError, viewResultText(t, baseline))
			baseJSON := normalizeScopeSearchJSON(t, baseline)
			require.Equal(t, float64(1), baseJSON["count"])
			require.NotContains(t, baseJSON, "grant_evidence")
			require.NotContains(t, baseJSON, "partial_note")
			freshness, ok := baseJSON["freshness"].(map[string]any)
			require.True(t, ok, "response metadata must carry freshness: %v", baseJSON)
			require.Equal(t, false, freshness["complete"])
			require.Equal(t, false, freshness["fresh"])
			require.Equal(t, "graph_pending", freshness["fresh_reason"])

			if entry != nil {
				setGrant(t, stack, entry(stack), grant)
			}
			configured := runSearch(t, stack, args, deadline)
			require.False(t, configured.IsError, viewResultText(t, configured))
			configJSON := normalizeScopeSearchJSON(t, configured)
			require.Equal(t, baseJSON, configJSON, "out-of-scope grants must not change rows or metadata (strict=%v)", strict)
		}
	}
	t.Run("no configured grants", func(t *testing.T) {
		checkScenario(t, nil, nil, false)
	})
	t.Run("grants belonging to another repository", func(t *testing.T) {
		checkScenario(t, func(stack *viewStack) string { return stack.siblingRoot }, map[string]any{"repo": "repo"}, false)
	})
	t.Run("grants outside session workspace", func(t *testing.T) {
		checkScenario(t, func(stack *viewStack) string { return stack.otherRoot }, nil, false)
	})
	t.Run("grants excluded by saved scope", func(t *testing.T) {
		checkScenario(t, func(stack *viewStack) string { return stack.repoRoot }, map[string]any{"scope": "docs-only"}, true)
	})
	t.Run("grants excluded by path filter", func(t *testing.T) {
		checkScenario(t, func(stack *viewStack) string { return stack.repoRoot }, map[string]any{"path": "docs"}, false)
	})
}

type armedPhaseContext struct {
	context.Context
	armed     atomic.Bool
	remaining atomic.Int32
}

func (c *armedPhaseContext) Err() error {
	if !c.armed.Load() {
		return c.Context.Err()
	}
	if c.remaining.Add(-1) >= 0 {
		return c.Context.Err()
	}
	return context.DeadlineExceeded
}

type gatedExpiredContext struct {
	context.Context
	expired atomic.Bool
}

func (c *gatedExpiredContext) Err() error {
	if c.expired.Load() {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

func TestSourceSearchTimeoutGrantAccountingAndErrorPrecedence(t *testing.T) {
	t.Run("mid-file interruption does not count scanned", func(t *testing.T) {
		server, repo := setupTestServer(t)
		body := strings.Repeat("ordinary grant line\n", 600) + "grant needle final\n"
		configureTimeoutGrants(t, server, repo, body)
		parent := withRequestView(context.Background(), sourceGrantView(repo))
		var phase *armedPhaseContext
		parent = withSourceSearchHook(parent, func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeGrantRead {
				phase.remaining.Store(3)
				phase.armed.Store(true)
			}
			return nil
		})
		phase = &armedPhaseContext{Context: parent}
		usage := sourceTextUsage{}
		outcome, err := server.grantTextMatchesPhase(parent, phase, true,
			makeReq("search_text", map[string]any{"query": "grant needle"}),
			ResolvedScope{}, nil, "grant needle", false, 10, &usage)
		require.NoError(t, err)
		require.True(t, outcome.interrupted)
		require.Equal(t, "deadline_exceeded", outcome.partialReason)
		require.Empty(t, outcome.matches)
		require.Zero(t, outcome.scanned)
		require.Zero(t, usage.scanned, "an interrupted file must not count as scanned")
		require.Equal(t, 1, usage.files, "resource accounting stays independent")
		require.Positive(t, usage.bytes)
	})

	t.Run("budget failure survives simultaneous deadline expiry", func(t *testing.T) {
		server, repo := setupTestServer(t)
		configureTimeoutGrants(t, server, repo, strings.Repeat("grant needle bytes ", 4))
		parent := withRequestView(context.Background(), sourceGrantView(repo))
		phase := &gatedExpiredContext{Context: parent}
		parent = withSourceSearchHook(parent, func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeGrantRead {
				phase.expired.Store(true)
			}
			return nil
		})
		phase.Context = parent
		usage := sourceTextUsage{bytes: sourceSearchMaxBytes - 10}
		outcome, err := server.grantTextMatchesPhase(parent, phase, true,
			makeReq("search_text", map[string]any{"query": "grant needle"}),
			ResolvedScope{}, nil, "grant needle", false, 10, &usage)
		require.ErrorIs(t, err, indexer.ErrSourceSearchBudget)
		require.False(t, outcome.interrupted)
		require.Zero(t, outcome.scanned)
	})

	t.Run("discovery interruption before eligibility does not claim a grant", func(t *testing.T) {
		server, repo := setupTestServer(t)
		other := t.TempDir()
		grantPath := filepath.Join(t.TempDir(), "outside-grant.md")
		require.NoError(t, os.WriteFile(grantPath, []byte("grant needle remote\n"), 0o600))
		grant, err := config.InspectFileGrant(grantPath)
		require.NoError(t, err)
		configureTestFileGrants(t, server, other, "other", []config.FileGrant{grant})
		parent := withRequestView(context.Background(), sourceGrantView(repo))
		phase := &armedPhaseContext{Context: parent}
		phase.remaining.Store(2)
		phase.armed.Store(true)
		usage := sourceTextUsage{}
		outcome, err := server.grantTextMatchesPhase(parent, phase, true,
			makeReq("search_text", map[string]any{"query": "grant needle"}),
			ResolvedScope{}, nil, "grant needle", false, 10, &usage)
		require.NoError(t, err)
		require.True(t, outcome.interrupted)
		require.False(t, outcome.sawGrant)
		require.Equal(t, "deadline_exceeded", outcome.partialReason)
		require.Empty(t, outcome.matches)
		require.Zero(t, outcome.scanned)
		require.Zero(t, usage.files)
	})
}
