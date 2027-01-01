//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/indexer/source"
)

// The ref-view fixture: one real repository whose main branch is the indexed
// corpus, plus a branch, a tag and a remote-tracking ref that nobody has ever
// checked out — and a working tree deliberately left dirty, which is what the
// defining test needs to prove is invisible.
//
// Everything under it is real: a real git repository, a real index of its main
// branch, catalog rows written through the catalog's own API, and the
// production ref-view manager behind every selection.

// TestRefViewServesTheCommittedTreeNotTheWorkingCopy is the defining
// semantic: the branch's committed bytes answer, and the uncommitted edit
// sitting at the same path in the checkout is invisible.
func TestRefViewServesTheCommittedTreeNotTheWorkingCopy(t *testing.T) {
	stack := newRefStack(t)
	stack.dirty(t, "edit.go", "package repo\n\nfunc Dirty() {}\n")

	res, err := stack.readFile(t, refSelector("git_ref", "refs/heads/feature"), "repo/edit.go")
	if err != nil {
		t.Fatalf("read through the ref view: %v", err)
	}
	obj := refResultObject(t, res)
	content := refResultString(t, obj, "content")
	if !strings.Contains(content, "func New()") {
		t.Errorf("the branch's committed content is missing:\n%s", content)
	}
	if strings.Contains(content, "Dirty") {
		t.Errorf("the uncommitted working-copy edit leaked into a committed view:\n%s", content)
	}
	if strings.Contains(content, "func Old()") {
		t.Errorf("the base corpus's content answered instead of the branch's:\n%s", content)
	}

	// The control: the same read with no view still reads the working copy,
	// so the difference above is the view and nothing else.
	plain, err := stack.readFile(t, nil, "repo/edit.go")
	if err != nil {
		t.Fatalf("read the working copy: %v", err)
	}
	if content := refResultString(t, refResultObject(t, plain), "content"); !strings.Contains(content, "Dirty") {
		t.Errorf("the working-copy read did not see the uncommitted edit:\n%s", content)
	}
}

// TestRefViewFileReadCarriesTheViewIdentity pins the location a file read
// reports under a view with no working copy: the view's own URI, and no path
// rooted in a checkout.
func TestRefViewFileReadCarriesTheViewIdentity(t *testing.T) {
	stack := newRefStack(t)
	res, err := stack.readFile(t, refSelector("git_ref", "refs/heads/feature"), "repo/added.go")
	if err != nil {
		t.Fatalf("read through the ref view: %v", err)
	}
	obj := refResultObject(t, res)

	uri := refResultString(t, obj, "view_uri")
	if !strings.HasPrefix(uri, graphview.ViewFileScheme+"://") {
		t.Fatalf("view_uri = %q, want a %s:// identity", uri, graphview.ViewFileScheme)
	}
	if !strings.HasSuffix(uri, "/repo/added.go") {
		t.Errorf("view_uri = %q, want it to end at the repo-relative path", uri)
	}
	if served := refResultString(t, obj, "served_from"); served != "view" {
		t.Errorf("served_from = %q, want \"view\"", served)
	}
	for _, key := range []string{"path", "resolved_path", "view_uri"} {
		if value := refResultString(t, obj, key); strings.Contains(value, stack.repo) {
			t.Errorf("%s = %q leaks the checkout root %q", key, value, stack.repo)
		}
	}

	rider := resultFreshness(t, res)
	if rider["exact"] != true {
		t.Errorf("an answer from the requested tree is not marked exact: %+v", rider)
	}
	if got := rider["resolved_commit"]; got != stack.featureCommit {
		t.Errorf("resolved_commit = %v, want %s", got, stack.featureCommit)
	}
	if got := rider["resolved_tree"]; got != stack.featureTree {
		t.Errorf("resolved_tree = %v, want %s", got, stack.featureTree)
	}
	if got := rider["resolved_ref"]; got != "refs/heads/feature" {
		t.Errorf("resolved_ref = %v, want refs/heads/feature", got)
	}
	if rider["view_fingerprint"] == nil {
		t.Error("the rider names no view fingerprint, so the file URI has no authority to resolve against")
	}
}

// TestRefViewSelectorsAgreeOnOneTree pins that a branch, a tag on the same
// commit, a remote-tracking ref, and the commit id itself all serve the same
// content.
func TestRefViewSelectorsAgreeOnOneTree(t *testing.T) {
	stack := newRefStack(t)
	stack.dirty(t, "edit.go", "package repo\n\nfunc Dirty() {}\n")

	for _, tc := range []struct {
		name     string
		selector map[string]any
		wantRef  string
	}{
		{"branch", refSelector("git_ref", "refs/heads/feature"), "refs/heads/feature"},
		{"tag", refSelector("git_ref", "refs/tags/v1"), "refs/tags/v1"},
		{"remote branch", refSelector("git_ref", "refs/remotes/origin/feature"), "refs/remotes/origin/feature"},
		{"commit", refSelector("commit", stack.featureCommit), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := stack.readFile(t, tc.selector, "repo/edit.go")
			if err != nil {
				t.Fatalf("read through the %s view: %v", tc.name, err)
			}
			content := refResultString(t, refResultObject(t, res), "content")
			if !strings.Contains(content, "func New()") || strings.Contains(content, "Dirty") {
				t.Errorf("the %s selector did not serve the committed tree:\n%s", tc.name, content)
			}
			rider := resultFreshness(t, res)
			if got := rider["resolved_tree"]; got != stack.featureTree {
				t.Errorf("resolved_tree = %v, want %s", got, stack.featureTree)
			}
			if got, _ := rider["resolved_ref"].(string); got != tc.wantRef {
				t.Errorf("resolved_ref = %q, want %q", got, tc.wantRef)
			}
		})
	}
}

// TestRefViewGraphServesTheBranchSymbols pins the other half of the answer:
// the composed reader carries the branch's symbols, not main's.
func TestRefViewGraphServesTheBranchSymbols(t *testing.T) {
	stack := newRefStack(t)
	var (
		names      map[string]bool
		candidates int
		hasContent bool
	)
	_, err := stack.call(t, "get_symbol", refSelector("git_ref", "refs/heads/feature"), nil,
		func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			names = map[string]bool{}
			for _, file := range []string{"repo/edit.go", "repo/added.go", "repo/keep.go"} {
				if sg := stack.srv.engineFor(ctx).GetFileSymbols(file); sg != nil {
					for _, n := range sg.Nodes {
						if n != nil {
							names[n.Name] = true
						}
					}
				}
			}
			// Search cannot read through the composed reader — every corpus is
			// per generation — so the stack has to be bound as corpora too, or
			// search would answer about the base corpus alone.
			view := requestViewFromContext(ctx)
			candidates = len(view.candidateLayers())
			_, hasContent = stack.srv.contentSearcherFor(ctx)
			return mcplib.NewToolResultText(`{"ok":true}`), nil
		})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if candidates != 1 {
		t.Errorf("the search stack has %d layers, want the ref generation", candidates)
	}
	if !hasContent {
		t.Error("content search found no corpus for the ref view")
	}
	for _, want := range []string{"New", "Fresh", "Keeper"} {
		if !names[want] {
			t.Errorf("the branch symbol %q is not visible through the view: %v", want, names)
		}
	}
	if names["Old"] {
		t.Errorf("the corpus symbol the branch replaced is still visible: %v", names)
	}
}

// TestRefViewRefusesWrites pins the read-only rule. A ref view has no working
// copy, so a write issued while reading one could only land somewhere else.
func TestRefViewRefusesWrites(t *testing.T) {
	stack := newRefStack(t)
	for _, tool := range []string{"edit_file", "write_file", "rename_symbol", "batch_edit"} {
		t.Run(tool, func(t *testing.T) {
			var args map[string]any
			if tool == "batch_edit" {
				args = map[string]any{"edits": worktreeBatchChanges("New")}
			}
			res, err := stack.call(t, tool, refSelector("git_ref", "refs/heads/feature"), args,
				func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
					return mcplib.NewToolResultText(`{"wrote":true}`), nil
				})
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			text := viewResultText(t, res)
			if !strings.Contains(text, graphview.CodeViewReadOnly) {
				t.Fatalf("%s was not refused with %s: %s", tool, graphview.CodeViewReadOnly, text)
			}
			if strings.Contains(text, `"wrote"`) {
				t.Fatalf("%s reached its handler under a read-only view", tool)
			}
		})
	}
}

// TestRefViewResolutionFailuresSurfaceVerbatim pins the two resolution answers
// a caller can act on. Both codes travel to the client unchanged.
func TestRefViewResolutionFailuresSurfaceVerbatim(t *testing.T) {
	stack := newRefStack(t)
	treeOID := refGit(t, stack.repo, "rev-parse", "refs/heads/feature^{tree}")
	refGit(t, stack.repo, "update-ref", "refs/tags/treeish", treeOID)

	for _, tc := range []struct {
		name     string
		selector map[string]any
		want     string
	}{
		{"absent branch", refSelector("git_ref", "refs/heads/never"), graphview.CodeRefNotAvailableLocally},
		{"absent commit", refSelector("commit", strings.Repeat("a", 40)), graphview.CodeRefNotAvailableLocally},
		{"tag on a tree", refSelector("git_ref", "refs/tags/treeish"), graphview.CodeRefNotCommit},
		{"commit id naming a tree", refSelector("commit", treeOID), graphview.CodeRefNotCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := stack.readFile(t, tc.selector, "repo/edit.go")
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			if text := viewResultText(t, res); !strings.Contains(text, tc.want) {
				t.Fatalf("want %s, got: %s", tc.want, text)
			}
		})
	}
}

// TestRefViewSaturatedWriterAnswersViewBuilding pins what a selection says
// when the store's writer is busy with somebody else's build.
//
// A ref view is served by a build, and a build holds the store's mutation gate
// for as long as its transactions run. A selection that needed the writer for
// its own bookkeeping used to queue there and answer nothing until the tool
// deadline expired, which tells a caller neither what happened nor what to do.
// The typed answer is view_building with the retry interval: the same thing a
// build of this very view would have said, and the one a client can act on.
func TestRefViewSaturatedWriterAnswersViewBuilding(t *testing.T) {
	stack := newRefStack(t)

	release, err := stack.store.HoldWriteGate(context.Background())
	if err != nil {
		t.Fatalf("HoldWriteGate: %v", err)
	}
	defer release()

	res, err := stack.readFile(t, refSelector("git_ref", "refs/heads/feature"), "repo/edit.go")
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	text := viewResultText(t, res)
	if !strings.Contains(text, graphview.CodeViewBuilding) {
		t.Fatalf("want %s while the writer is saturated, got: %s", graphview.CodeViewBuilding, text)
	}

	// The saturation was the whole of it: with the gate free the same request
	// builds the view and serves the committed bytes.
	release()
	if _, err := stack.readFile(t, refSelector("git_ref", "refs/heads/feature"), "repo/edit.go"); err != nil {
		t.Fatalf("call once the writer freed up: %v", err)
	}
}

// refProducerStates reads one generation's producer declarations by name.
func refProducerStates(t *testing.T, stack *refStack, generationID int64) map[string]store_sqlite.ProducerState {
	t.Helper()
	rows, err := stack.store.AtGeneration(generationID).ProducerStates()
	if err != nil {
		t.Fatalf("read producer states: %v", err)
	}
	out := make(map[string]store_sqlite.ProducerState, len(rows))
	for _, row := range rows {
		out[row.Producer] = row.State
	}
	return out
}

// TestRefViewPrunedObjectWithdrawsTheSourceCapability pins the withdrawal: a
// read that finds the blob gone answers source_object_missing, the view stops
// claiming it can serve bytes, and everything the generation already holds
// keeps answering.
func TestRefViewPrunedObjectWithdrawsTheSourceCapability(t *testing.T) {
	stack := newRefStack(t)
	if _, err := stack.readFile(t, refSelector("git_ref", "refs/heads/feature"), "repo/edit.go"); err != nil {
		t.Fatalf("warm the view: %v", err)
	}
	generationID := stack.refViewGeneration(t)
	before := refProducerStates(t, stack, generationID)

	blob := refGit(t, stack.repo, "rev-parse", "refs/heads/feature:edit.go")
	loose := filepath.Join(stack.repo, ".git", "objects", blob[:2], blob[2:])
	if err := os.Remove(loose); err != nil {
		t.Skipf("the fixture blob is not a loose object: %v", err)
	}

	res, err := stack.readFile(t, refSelector("git_ref", "refs/heads/feature"), "repo/edit.go")
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if text := viewResultText(t, res); !strings.Contains(text, graphview.CodeSourceObjectMissing) {
		t.Fatalf("want %s, got: %s", graphview.CodeSourceObjectMissing, text)
	}

	// The withdrawal moves exactly one producer. Comparing against what the
	// build declared is what makes that a claim about the withdrawal rather
	// than about which states a ref view happens to be born in.
	after := refProducerStates(t, stack, generationID)
	if after[string(graphview.CapSourceSnapshot)] != store_sqlite.ProducerStateUnavailable {
		t.Fatalf("the source snapshot capability was not withdrawn: %+v", after)
	}
	for producer, state := range after {
		if producer == string(graphview.CapSourceSnapshot) {
			continue
		}
		if state != before[producer] {
			t.Errorf("the withdrawal disturbed %s: %s -> %s", producer, before[producer], state)
		}
	}

	// The graph half still answers out of rows the generation already holds.
	var found bool
	if _, err := stack.call(t, "get_symbol", refSelector("git_ref", "refs/heads/feature"), nil,
		func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			sg := stack.srv.engineFor(ctx).GetFileSymbols("repo/added.go")
			found = sg != nil && len(sg.Nodes) > 0
			return mcplib.NewToolResultText(`{"ok":true}`), nil
		}); err != nil {
		t.Fatalf("call: %v", err)
	}
	if !found {
		t.Error("the graph stopped answering after a source withdrawal")
	}
}

func TestRefViewSourceProbeCoalescesAndExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p refSourceProbes
		var calls atomic.Int32
		release := make(chan struct{})
		probe := func() error {
			calls.Add(1)
			<-release
			return source.ErrObjectMissing
		}
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- p.check(t.Context(), 7, "first", probe) }()
		}
		synctest.Wait()
		close(release)
		for range 2 {
			require.ErrorIs(t, <-results, source.ErrObjectMissing)
		}
		require.EqualValues(t, 1, calls.Load())
		available := func() error { return nil }
		require.ErrorIs(t, p.check(t.Context(), 7, "first", available), source.ErrObjectMissing)
		require.NoError(t, p.check(t.Context(), 7, "new withdrawal", available))
		require.NoError(t, p.check(t.Context(), 8, "first", available))
		time.Sleep(2 * time.Second) // virtual clock
		require.NoError(t, p.check(t.Context(), 7, "first", available))
	})
}

func TestRefViewSharedSourceRecoversOnlyAfterAllBlobsReturn(t *testing.T) {
	stack := newRefStack(t)
	ctx := t.Context()
	catalog := stack.store.Catalog()
	const snapshot = string(graphview.CapSourceSnapshot)
	// A committed base, not mutable generation zero, permits alias sharing.
	base, err := catalog.CreateViewGeneration(ctx, store_sqlite.ViewGeneration{
		OwnerKind: "dedicated_graph", GraphID: stack.graphID, CheckoutID: refTestCheckout,
		GenerationKind: "dedicated", TreeOID: refGit(t, stack.repo, "rev-parse", "HEAD^{tree}"),
		State: store_sqlite.ViewGenerationBuilding, CreatedAt: 102,
	})
	require.NoError(t, err)
	require.NoError(t, stack.store.AtGeneration(base).SetProducerState(store_sqlite.ProducerCompleteness{
		Producer: snapshot, State: store_sqlite.ProducerStateComplete,
	}))
	require.NoError(t, catalog.PublishViewGeneration(ctx, base, 103))
	graph, found, err := catalog.GetDedicatedGraph(ctx, stack.graphID)
	require.NoError(t, err)
	require.True(t, found)
	graph.ActiveGenerationID = base
	require.NoError(t, catalog.UpsertDedicatedGraph(ctx, graph))

	const branch = "refs/heads/feature"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, branch)
	stack.awaitRefViewReady(t, graphview.SelectorCommit, stack.featureCommit)
	aliases, err := catalog.ListRefViews(ctx, stack.graphID)
	require.NoError(t, err)
	require.Len(t, aliases, 2)
	id := aliases[0].ActiveGenerationID
	require.Positive(t, id)
	require.Equal(t, id, aliases[1].ActiveGenerationID)

	commit := refSelector("commit", stack.featureCommit)
	strictRead := func() *mcplib.CallToolResult {
		t.Helper()
		res, err := stack.call(t, "read_file", commit, map[string]any{
			"path": "repo/edit.go", requireCompleteArgName: true,
		}, stack.srv.handleReadFile)
		require.NoError(t, err)
		return res
	}
	prune := func(path string) func() {
		t.Helper()
		blob := refGit(t, stack.repo, "rev-parse", branch+":"+path)
		loose := filepath.Join(stack.repo, ".git", "objects", blob[:2], blob[2:])
		require.NoError(t, os.Rename(loose, loose+".pruned"))
		return func() { require.NoError(t, os.Rename(loose+".pruned", loose)) }
	}
	restoreEdit := prune("edit.go")
	res, err := stack.readFile(t, refSelector("git_ref", branch), "repo/edit.go")
	require.NoError(t, err)
	require.Contains(t, viewResultText(t, res), graphview.CodeSourceObjectMissing)
	require.Contains(t, viewResultText(t, strictRead()), graphview.CodeCapabilityUnavailable)
	restoreAdded := prune("added.go")
	restoreEdit()
	// Force a new guard: this must check the other missing object, not
	// simply reuse the denial from edit.go.
	require.NoError(t, catalog.WithdrawRefSource(ctx, id))
	require.Contains(t, viewResultText(t, strictRead()), graphview.CodeCapabilityUnavailable)

	graphRead := func() {
		t.Helper()
		res, err := stack.call(t, "find_files", commit, map[string]any{
			"query": "added.go", requireCompleteArgName: true,
		}, stack.srv.handleFindFiles)
		require.NoError(t, err)
		require.Contains(t, viewResultText(t, res), "repo/added.go")
		require.Equal(t, store_sqlite.ProducerStateUnavailable, refProducerStates(t, stack, id)[snapshot])
	}
	graphRead()
	restoreAdded()
	graphRead()
	require.Eventually(t, func() bool { return !strictRead().IsError }, 5*time.Second, 100*time.Millisecond)
	require.Contains(t, refResultString(t, refResultObject(t, strictRead()), "content"), "func New()")
	require.Equal(t, store_sqlite.ProducerStateComplete, refProducerStates(t, stack, id)[snapshot])

	// A concurrent withdrawal of the base still denies the composed view.
	require.NoError(t, catalog.WithdrawRefSource(ctx, id))
	require.NoError(t, catalog.WithdrawProducer(ctx, base, snapshot, "base unavailable"))
	require.Contains(t, viewResultText(t, strictRead()), graphview.CodeCapabilityUnavailable)
	require.Equal(t, store_sqlite.ProducerStateUnavailable, refProducerStates(t, stack, base)[snapshot])
	require.Equal(t, store_sqlite.ProducerStateComplete, refProducerStates(t, stack, id)[snapshot])
	require.Contains(t, viewResultText(t, strictRead()), graphview.CodeCapabilityUnavailable)
}

func TestRefViewSourceRecoveryGuardsNewerOrUnrelatedFailures(t *testing.T) {
	stack := newRefStack(t)
	ctx := t.Context()
	catalog := stack.store.Catalog()
	stack.awaitRefViewReady(t, graphview.SelectorCommit, stack.featureCommit)
	id := stack.refViewGeneration(t)
	require.NoError(t, catalog.WithdrawRefSource(ctx, id))
	guard, err := catalog.RefSourceWithdrawal(ctx, id, stack.featureTree)
	require.NoError(t, err)
	require.NoError(t, catalog.WithdrawRefSource(ctx, id))
	require.ErrorIs(t, catalog.RestoreRefSource(ctx, id, guard), store_sqlite.ErrCatalogStaleGuard)

	commit := refSelector("commit", stack.featureCommit)
	read := func() *mcplib.CallToolResult {
		t.Helper()
		res, err := stack.call(t, "read_file", commit, map[string]any{
			"path": "repo/edit.go", requiredCapabilitiesArgName: string(graphview.CapSourceSnapshot),
		}, stack.srv.handleReadFile)
		require.NoError(t, err)
		return res
	}
	require.Contains(t, viewResultText(t, read()), "func New()")
	require.NoError(t, catalog.WithdrawProducer(ctx, id, string(graphview.CapSourceSnapshot), "independent failure"))
	require.ErrorIs(t, catalog.WithdrawRefSource(ctx, id), store_sqlite.ErrCatalogStaleGuard)
	require.Contains(t, viewResultText(t, read()), graphview.CodeCapabilityUnavailable)
}

// TestRefViewEditingContextCompressesTheCommittedFile pins the whole-file read
// the compress_bodies path makes under a view with no working copy: the bytes
// come out of the pinned tree and are labelled with the view they came from,
// and a pruned blob answers source_object_missing like every other read
// surface rather than degrading to the structural sections in silence.
func TestRefViewEditingContextCompressesTheCommittedFile(t *testing.T) {
	stack := newRefStack(t)
	stack.dirty(t, "edit.go", "package repo\n\nfunc Dirty() {}\n")

	args := func() map[string]any {
		return map[string]any{"path": "repo/edit.go", "compress_bodies": true}
	}
	res, err := stack.call(t, "get_editing_context", refSelector("git_ref", "refs/heads/feature"),
		args(), stack.srv.handleGetEditingContext)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	obj := refResultObject(t, res)
	compressed := refResultString(t, obj, "source_compressed")
	if compressed == "" {
		t.Fatalf("no compressed source came back: %v", obj)
	}
	if !strings.Contains(compressed, "func New()") {
		t.Errorf("the branch's committed content is missing:\n%s", compressed)
	}
	if strings.Contains(compressed, "Dirty") {
		t.Errorf("the uncommitted working-copy edit leaked into a committed view:\n%s", compressed)
	}
	if served := refResultString(t, obj, "served_from"); served != "view" {
		t.Errorf("served_from = %q, want the view", served)
	}
	if uri := refResultString(t, obj, "view_uri"); !strings.HasPrefix(uri, graphview.ViewFileScheme+"://") {
		t.Errorf("view_uri = %q, want the view's own identity", uri)
	}

	blob := refGit(t, stack.repo, "rev-parse", "refs/heads/feature:edit.go")
	loose := filepath.Join(stack.repo, ".git", "objects", blob[:2], blob[2:])
	if err := os.Remove(loose); err != nil {
		t.Skipf("the fixture blob is not a loose object: %v", err)
	}

	pruned, err := stack.call(t, "get_editing_context", refSelector("git_ref", "refs/heads/feature"),
		args(), stack.srv.handleGetEditingContext)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	text := viewResultText(t, pruned)
	if !strings.Contains(text, graphview.CodeSourceObjectMissing) {
		t.Fatalf("want %s, got: %s", graphview.CodeSourceObjectMissing, text)
	}
	// A degraded payload carrying the structural sections would contain the
	// same words in an omission note, so the refusal itself is the assertion.
	if !pruned.IsError {
		t.Fatalf("the pruned blob answered with a payload rather than a refusal: %s", text)
	}
}

// TestRefViewBuildingServesTheOlderGenerationAsAFallback pins the rider shape
// of a selection whose payload is still being produced: the older generation
// may answer, but only labelled inexact and naming the build to wait on.
func TestRefViewBuildingServesTheOlderGenerationAsAFallback(t *testing.T) {
	stack := newRefStack(t)
	if _, err := stack.readFile(t, refSelector("git_ref", "refs/heads/feature"), "repo/edit.go"); err != nil {
		t.Fatalf("publish the first generation: %v", err)
	}

	ctx := context.Background()
	dedicated, found, err := stack.store.Catalog().GetDedicatedGraph(ctx, stack.graphID)
	if err != nil || !found {
		t.Fatalf("read the dedicated graph: found=%v err=%v", found, err)
	}
	views, err := stack.store.Catalog().ListRefViews(ctx, stack.graphID)
	if err != nil || len(views) != 1 {
		t.Fatalf("list ref views: %d rows, err=%v", len(views), err)
	}

	selector, err := graphview.ParseSelector("git_ref", stack.graphID, "", "refs/heads/feature")
	if err != nil {
		t.Fatalf("ParseSelector: %v", err)
	}
	rider := graphview.NewViewRider(selector)
	view, err := stack.srv.refViewBuilding(ctx, dedicated, indexer.RefViewResult{
		RefViewID:  views[0].RefViewID,
		State:      store_sqlite.RefViewBuilding,
		BuildToken: "build-token-1",
		Progress: &indexer.RefViewBuildProgress{
			Phase: indexer.RefViewBuildQueued, Place: 3, Since: time.Unix(1767225600, 0),
		},
	}, rider)
	if err != nil {
		t.Fatalf("refViewBuilding: %v", err)
	}
	defer view.close()

	if view.rider.Exact {
		t.Error("a generation built for a tree the selector has left is marked exact")
	}
	if !strings.Contains(view.rider.FallbackReason, graphview.CodeViewBuilding) ||
		!strings.Contains(view.rider.FallbackReason, "build-token-1") {
		t.Errorf("fallback_reason = %q, want it to name the build behind %s",
			view.rider.FallbackReason, graphview.CodeViewBuilding)
	}
	if view.rider.BuildToken != "build-token-1" {
		t.Errorf("build_token = %q, want the build to poll", view.rider.BuildToken)
	}
	if view.rider.RetryAfter <= 0 {
		t.Error("a building answer carries no retry hint")
	}
	const progress = "build-token-1 (number 3 in the build queue, waiting since 2026-01-01T00:00:00Z)"
	if !strings.Contains(view.rider.FallbackReason, progress) {
		t.Errorf("fallback_reason = %q, want it to say %q", view.rider.FallbackReason, progress)
	}
	fields := viewRiderFields(view)
	if fields["build_phase"] != "queued" || fields["build_place"] != 3 || fields["build_since"] != "2026-01-01T00:00:00Z" {
		t.Errorf("the rider does not say what the build waits for: %v", fields)
	}
	if view.reader == nil {
		t.Error("the labelled fallback served nothing at all")
	}
}

// TestRefViewNeedsAnUnambiguousGraph pins that the server never picks a
// repository for a caller that reaches several: the same branch name in two
// repositories is two different answers.
func TestRefViewNeedsAnUnambiguousGraph(t *testing.T) {
	stack := newRefStack(t)
	res, err := stack.call(t, "read_file",
		map[string]any{"kind": "git_ref", "value": "refs/heads/feature", "graph_id": "graph-nonexistent"},
		map[string]any{"path": "repo/edit.go"}, stack.srv.handleReadFile)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if text := viewResultText(t, res); !strings.Contains(text, graphview.CodeInvalidViewSelector) {
		t.Fatalf("want %s, got: %s", graphview.CodeInvalidViewSelector, text)
	}
}

// TestRefViewRefusesAnAbsolutePath pins that a path naming a location in a
// working copy is refused rather than resolved against one this view is not.
func TestRefViewRefusesAnAbsolutePath(t *testing.T) {
	stack := newRefStack(t)
	res, err := stack.readFile(t, refSelector("git_ref", "refs/heads/feature"),
		filepath.Join(stack.repo, "edit.go"))
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if text := viewResultText(t, res); !strings.Contains(text, "absolute path") {
		t.Fatalf("an absolute path was not refused: %s", text)
	}
}

// TestRefViewSymbolSourceReadsTheCommittedTree pins the second file-content
// surface: a symbol's lines come out of the view's tree, not out of whatever
// the checkout holds at that path.
func TestRefViewSymbolSourceReadsTheCommittedTree(t *testing.T) {
	stack := newRefStack(t)
	stack.dirty(t, "added.go", "package repo\n\nfunc Dirty() {}\n")

	var symbolID string
	if _, err := stack.call(t, "get_symbol_source", refSelector("git_ref", "refs/heads/feature"), nil,
		func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			if sg := stack.srv.engineFor(ctx).GetFileSymbols("repo/added.go"); sg != nil {
				for _, n := range sg.Nodes {
					if n != nil && n.Name == "Fresh" {
						symbolID = n.ID
					}
				}
			}
			return mcplib.NewToolResultText(`{"ok":true}`), nil
		}); err != nil {
		t.Fatalf("locate the branch symbol: %v", err)
	}
	if symbolID == "" {
		t.Fatal("the branch symbol is not in the composed graph")
	}

	res, err := stack.call(t, "get_symbol_source", refSelector("git_ref", "refs/heads/feature"),
		map[string]any{"id": symbolID}, stack.srv.handleGetSymbolSource)
	if err != nil {
		t.Fatalf("get_symbol_source: %v", err)
	}
	obj := refResultObject(t, res)
	if source := refResultString(t, obj, "source"); !strings.Contains(source, "func Fresh()") ||
		strings.Contains(source, "Dirty") {
		t.Errorf("the symbol source did not come from the committed tree:\n%s", source)
	}
	if uri := refResultString(t, obj, "view_uri"); !strings.HasPrefix(uri, graphview.ViewFileScheme+"://") {
		t.Errorf("view_uri = %q, want a %s:// identity", uri, graphview.ViewFileScheme)
	}
}
