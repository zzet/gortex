//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/platform"
)

func physicalPathEdit(path, old, replacement string) map[string]any {
	return map[string]any{"op": "edit_file", "path": path, "old_string": old, "new_string": replacement}
}

func previewPhysicalPaths(t *testing.T, f *realCheckoutMutationFixture, id string, changes []any, conflicts int) []any {
	t.Helper()
	args := worktreeBatchArgs(changes, id)
	args["dry_run"], args["commit_evidence"] = true, batchHandoffV2
	result := f.facade(t, f.worktree, "edit", args)
	payload := lifecycleResultPayload(t, result)
	require.Equal(t, true, payload["dry_run"])
	require.EqualValues(t, conflicts, payload["conflicts"], "%+v", payload)
	if result.Meta != nil {
		require.NotContains(t, result.Meta.AdditionalFields, batchHandoffMeta)
	}
	plan := payload["plan"].([]any)
	require.Len(t, plan, len(changes))
	return plan
}

func TestPhysicalBatchPreviewConfinement(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	defer freezePhysicalBatchRoute(t, f, "active")()
	sibling := filepath.Join(filepath.Dir(f.worktree), "sibling")
	checkoutMutationGit(t, f.primary, "worktree", "add", "--detach", sibling)
	nested := filepath.Join(f.worktree, "inner")
	require.NoError(t, os.MkdirAll(filepath.Join(nested, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "inner.go"), []byte(primitiveWorktreeSource), 0o600))
	edit := filepath.Join(f.worktree, "edit.go")
	require.NoError(t, os.Link(edit, filepath.Join(f.worktree, "alias.go")))
	before, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Positive(t, before.DirtyGenerationID)

	const id = "path-preview"
	changes := worktreeBatchChanges("New")
	previewPhysicalPaths(t, f, id, changes, 0)
	previewPhysicalPaths(t, f, id, []any{physicalPathEdit(edit, "missing needle", "ignored")}, 0)
	checkLast := func(t *testing.T, target, reason string) {
		t.Helper()
		plan := previewPhysicalPaths(t, f, id, []any{changes[1], physicalPathEdit(target, "New", "Changed")}, 1)
		for _, raw := range plan {
			item := raw.(map[string]any)
			if item["path"] == "repo/caller.go" {
				require.Equal(t, "planned", item["status"])
			} else {
				require.Contains(t, item["status"], "failed: ")
				require.Contains(t, item["status"], reason)
			}
		}
	}
	checkLast(t, filepath.Join(f.primary, "edit.go"), errPathEscape.Error())
	checkLast(t, filepath.Join(sibling, "edit.go"), errPathEscape.Error())
	checkLast(t, "repo/../repo/edit.go", errPathEscape.Error())
	checkLast(t, "repo/.git", "Git metadata")
	checkLast(t, "repo/inner/inner.go", "nested checkout")
	t.Run("redirects", func(t *testing.T) {
		physicalBatchSymlink(t, edit, filepath.Join(f.worktree, "leaf.go"))
		physicalBatchSymlink(t, nested, filepath.Join(f.worktree, "parent"))
		physicalBatchSymlink(t, edit, filepath.Join(f.primary, "back.go"))
		checkLast(t, "repo/leaf.go", "link")
		checkLast(t, "repo/parent/inner.go", "link")
		checkLast(t, filepath.Join(f.primary, "back.go"), errPathEscape.Error())
	})

	aliases := []any{changes[0], physicalPathEdit("repo/alias.go", "New", "Other")}
	for _, item := range previewPhysicalPaths(t, f, id, aliases, 2) {
		require.Contains(t, item.(map[string]any)["status"], "name the same file")
	}
	caseVariants := []any{physicalPathEdit("repo/a.txt", "a", "b"), physicalPathEdit("repo/A.txt", "b", "c")}
	for _, item := range previewPhysicalPaths(t, f, id, caseVariants, 2) {
		require.Contains(t, item.(map[string]any)["status"], "differ only by case")
	}
	after, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, before, after)
	f.srv.batchTransactions.Range(func(key, _ any) bool {
		t.Errorf("preview registered transaction %v", key)
		return true
	})
	f.srv.mutationReceipts.Range(func(key, _ any) bool {
		t.Errorf("preview registered ticket %v", key)
		return true
	})
	require.NoDirExists(t, batchTransactionRoot())
	for _, parent := range []string{f.worktree, f.primary, sibling, nested} {
		requireNoPhysicalStages(t, parent)
	}
	requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
	requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)

	// A successful preview confers no authority over the bytes later found.
	drift := "package repo\n\nfunc Drift() {}\n"
	require.NoError(t, os.WriteFile(edit, []byte(drift), 0o600))
	result := lifecycleResultPayload(t, f.facade(t, f.worktree, "edit", worktreeBatchArgs(changes, id)))
	require.Equal(t, "unchanged", result["disk_status"])
	require.Contains(t, result["error"], "old_string not found")
	result = lifecycleResultPayload(t, f.facade(t, f.worktree, "edit", worktreeBatchArgs(aliases, "distinct-alias")))
	require.Equal(t, "unchanged", result["disk_status"])
	require.Contains(t, result["error"], "name the same file")
	requireWorktreeBatchFile(t, f.worktree, "edit.go", drift, 0o600)
	requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)
}

func TestPhysicalBatchWorktreeAlias(t *testing.T) {
	for _, tc := range []struct {
		name     string
		shadowed bool
	}{{"alias", false}, {"real directory", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			defer freezePhysicalBatchRoute(t, f, "cold")()
			alias := filepath.Base(f.worktree)
			want := "edit.go"
			if tc.shadowed {
				want = alias + "/edit.go"
				require.NoError(t, os.Mkdir(filepath.Join(f.worktree, alias), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(f.worktree, want), []byte(primitiveWorktreeSource), 0o600))
			}
			cwd := filepath.Dir(f.worktree)
			call := func(preview bool) map[string]any {
				args := worktreeBatchArgs([]any{physicalPathEdit(alias+"/edit.go", "New", "Changed")}, "alias-edit")
				args["view"] = map[string]any{"kind": "worktree", "checkout_id": f.checkoutID}
				args["dry_run"] = preview
				return lifecycleResultPayload(t, f.facade(t, cwd, "edit", args))
			}
			preview := call(true)
			require.EqualValues(t, 0, preview["conflicts"])
			require.Equal(t, "repo/"+want, preview["plan"].([]any)[0].(map[string]any)["path"])
			written := call(false)
			require.Equal(t, "committed", written["disk_status"], "%+v", written)
			requireWorktreeBatchFile(t, f.worktree, want, "package repo\n\nfunc Changed() {}\n", 0o600)
			requireWorktreeBatchFile(t, f.primary, "edit.go", "package repo\n\nfunc Old() {}\n", 0o600)
			if tc.shadowed {
				requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
			}
		})
	}
}

func TestPhysicalBatchBarePaths(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	other := wsRepo(t, "other", "checkout-mutations", "Foreign")
	require.NoError(t, os.WriteFile(filepath.Join(other, "edit.go"), []byte(primitiveWorktreeSource), 0o600))
	_, err := f.srv.multiIndexer.TrackRepoCtx(t.Context(), config.RepoEntry{Path: other, Name: "other", Workspace: "checkout-mutations"})
	require.NoError(t, err)
	defer freezePhysicalBatchRoute(t, f, "cold")()
	ctx, _ := physicalBatchSelection(t, f)
	allowed, bound := f.srv.sessionWorkspaceRepoSet(ctx)
	require.True(t, bound)
	require.Equal(t, map[string]bool{"repo": true, "other": true}, allowed)

	checkBarePathRefusal(t, f, "edit.go", "multiple tracked repos")
	checkBarePathRefusal(t, f, "main.go", "outside selected working copy")
	checkBarePathRefusal(t, f, "other/main.go", "outside selected working copy")
	checkBarePathRefusal(t, f, "missing.go", "no match")
	previewPhysicalPaths(t, f, "bare-preview", []any{physicalPathEdit("repo/edit.go", "New", "Changed")}, 0)

	for _, which := range []string{"foreign", "selected"} {
		for _, kind := range []string{"parent", "leaf"} {
			t.Run(which+"/"+kind, func(t *testing.T) {
				testPhysicalBatchBareLink(t, f, other, which, kind)
			})
		}
	}
	_, found := f.srv.batchTransactions.Load("bare-preview")
	require.False(t, found)
	require.NoDirExists(t, batchTransactionDir("bare-preview"))
	requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
	unique := []any{physicalPathEdit("caller.go", "CallerNew", "BareCaller")}
	plan := previewPhysicalPaths(t, f, "unique", unique, 0)
	require.Equal(t, "repo/caller.go", plan[0].(map[string]any)["path"])
	written := f.facade(t, f.worktree, "edit", worktreeBatchArgs(unique, "unique"))
	require.Equal(t, "committed", lifecycleResultPayload(t, written)["disk_status"])
	requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc BareCaller() { New() }\n", 0o640)
}

func checkBarePathRefusal(t *testing.T, f *realCheckoutMutationFixture, path, reason string) {
	t.Helper()
	items := []any{physicalPathEdit(path, "New", "Changed")}
	plan := previewPhysicalPaths(t, f, "bare-preview", items, 1)
	require.Contains(t, plan[0].(map[string]any)["status"], reason)
}

func testPhysicalBatchBareLink(t *testing.T, f *realCheckoutMutationFixture, other, which, kind string) {
	unsafe, safe := other, f.worktree
	if which == "selected" {
		unsafe, safe = safe, unsafe
	}
	base := which + "-" + kind
	rel := filepath.Join(base, "entry", "item.txt")
	for _, root := range []string{unsafe, safe} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, base), 0o755))
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(safe, rel)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(safe, rel), []byte("New"), 0o600))
	external := t.TempDir()
	target := filepath.Join(external, "item.txt")
	require.NoError(t, os.WriteFile(target, []byte("New"), 0o600))
	link, destination := rel, target
	if kind == "parent" {
		link, destination = filepath.Dir(rel), external
	} else {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(unsafe, rel)), 0o755))
	}
	physicalBatchSymlink(t, destination, filepath.Join(unsafe, link))
	root, err := os.OpenRoot(unsafe)
	require.NoError(t, err)
	defer root.Close()
	for _, state := range []string{"existing", "dangling"} {
		if state == "dangling" {
			require.NoError(t, os.Remove(target))
			if kind == "parent" {
				require.NoError(t, os.Remove(external))
			}
		}
		// Record actual rooted probes. Even a final Lstat of item.txt
		// would traverse the linked entry directory before refusing.
		var probes []string
		_, err := walkPhysicalBatchCandidate(unsafe, rel, func(name string) (os.FileInfo, error) {
			probes = append(probes, name)
			return root.Lstat(name)
		})
		require.ErrorIs(t, err, errPathEscape)
		want := []string{base, filepath.Dir(rel)}
		if kind == "leaf" {
			want = append(want, rel)
		}
		require.Equal(t, want, probes)
		checkBarePathRefusal(t, f, filepath.ToSlash(rel), "contains a link")
		changes := []any{physicalPathEdit("repo/edit.go", "New", "Wrong"), physicalPathEdit(filepath.ToSlash(rel), "New", "Wrong")}
		args := worktreeBatchArgs(changes, base+"-"+state)
		refused := lifecycleResultPayload(t, f.facade(t, f.worktree, "edit", args))
		require.Equal(t, "unchanged", refused["disk_status"])
		require.Contains(t, refused["error"], "contains a link")
		requireWorktreeBatchFile(t, safe, rel, "New", 0o600)
		if state == "existing" {
			requireWorktreeBatchFile(t, external, "item.txt", "New", 0o600)
		}
	}
}

func TestPhysicalBatchSameTarget(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	open := freezePhysicalBatchRoute(t, f, "cold")
	defer open()
	const id = "same-path"
	changes := []any{
		physicalPathEdit("repo/edit.go", "New", "Middle"),
		physicalPathEdit("repo/./edit.go", "Middle", "Final"),
	}
	// Both public preview rows have the same normalized name. Inspect the
	// actual indexed hunks as well, or reversing their order goes unnoticed.
	ctx, control := physicalBatchSelection(t, f)
	view, err := openPhysicalSourceView(control.Selector, control, true, true)
	require.NoError(t, err)
	edits, err := parseBatchEdits(changes)
	require.NoError(t, err)
	plans := f.srv.planBatchTransaction(withRequestView(ctx, view), edits, true)
	view.close()
	require.Len(t, plans, 2)
	for i, plan := range plans {
		require.Empty(t, plan.err)
		require.Equal(t, i, plan.idx)
		require.Equal(t, changes[i].(map[string]any)["path"], plan.edit.Path)
		require.Equal(t, "repo/edit.go", plan.file)
		require.Equal(t, filepath.Join(f.worktree, "edit.go"), plan.absPath)
	}
	for _, item := range previewPhysicalPaths(t, f, id, changes, 0) {
		require.Equal(t, "repo/edit.go", item.(map[string]any)["path"])
	}

	var installs atomic.Int32
	events := &batchDurabilityOps{physicalStep: func(step, _ string) {
		if step == "replaced" {
			installs.Add(1)
		}
	}}
	f.srv.batchDurabilityOverride = events
	args := worktreeBatchArgs(changes, id)
	args["commit_evidence"] = batchHandoffV2
	result := f.facade(t, f.worktree, "edit", args)
	payload := lifecycleResultPayload(t, result)
	require.Equal(t, "committed", payload["disk_status"])
	require.Equal(t, "pending", payload["graph_status"])
	require.EqualValues(t, 1, installs.Load())
	require.Len(t, payload["results"], 2)
	for _, item := range payload["results"].([]any) {
		row := item.(map[string]any)
		require.Equal(t, "repo/edit.go", row["path"])
		require.Equal(t, "applied", row["status"])
	}
	receipt, journal, found, err := readBatchJournal(id)
	require.NoError(t, err)
	require.True(t, found)
	require.NotNil(t, journal)
	require.Len(t, journal.Entries, 1)
	require.Len(t, receipt.Files, 1)
	require.Equal(t, "repo/edit.go", receipt.Files[0].RelativePath)
	require.NotEmpty(t, receipt.Files[0].ReindexReceipt)
	require.Len(t, receipt.Results, 2)
	for _, item := range receipt.Results {
		require.Equal(t, receipt.Files[0].RelativePath, item.FilePath)
	}
	const final = "package repo\n\nfunc Final() {}\n"
	requireWorktreeBatchFile(t, f.worktree, "edit.go", final, 0o600)
	requireWorktreeBatchFile(t, f.primary, "edit.go", "package repo\n\nfunc Old() {}\n", 0o600)
	evidence := result.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	offset := strings.Index(primitiveWorktreeSource, "New")
	require.Equal(t, []batchHandoffFile{{
		Path: filepath.Join(f.worktree, "edit.go"), Pre: digestBatchBytes([]byte(primitiveWorktreeSource)), Post: digestBatchBytes([]byte(final)),
		Replacements: []batchReplacement{
			{EditIndex: 0, Offset: offset, InsertedBytes: len("Middle")},
			{EditIndex: 1, Offset: offset, InsertedBytes: len("Final")},
		},
	}}, evidence.Files)

	open()
	awaitWorktreeBatch(t, f, f.worktree, f.worktree, result)
	fresh := restartPhysicalBatch(t, f)
	fresh.srv.batchDurabilityOverride = events
	changed := []any{changes[0], physicalPathEdit("repo/edit.go", "Middle", "Final")}
	before, err := platform.ReadFile(batchManifestPath(id))
	require.NoError(t, err)
	previewPhysicalPaths(t, fresh, id, changed, 0)
	_, registered := fresh.srv.batchTransactions.Load(id)
	require.False(t, registered)
	after, err := platform.ReadFile(batchManifestPath(id))
	require.NoError(t, err)
	require.Equal(t, before, after)
	conflict := fresh.facade(t, fresh.worktree, "edit", worktreeBatchArgs(changed, id))
	require.True(t, conflict.IsError)
	require.Contains(t, viewResultText(t, conflict), "different edit payload")
	args = worktreeBatchArgs(changes, id)
	args["commit_evidence"] = batchHandoffV2
	replay := fresh.facade(t, fresh.worktree, "edit", args)
	require.Equal(t, "committed", lifecycleResultPayload(t, replay)["disk_status"])
	if replay.Meta != nil {
		require.NotContains(t, replay.Meta.AdditionalFields, batchHandoffMeta)
	}
	require.EqualValues(t, 1, installs.Load())
	requireWorktreeBatchFile(t, f.worktree, "edit.go", final, 0o600)
}

func TestPhysicalBatchEmptyText(t *testing.T) {
	for _, authority := range []string{"physical", "routed"} {
		t.Run(authority, func(t *testing.T) {
			t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
			tool := "edit"
			t.Setenv("GORTEX_TOOLS", "facade-v1")
			if authority == "physical" {
				tool = "batch_edit"
				t.Setenv("GORTEX_TOOLS", "full")
			}
			call := func(id string, items []any) map[string]any {
				if authority == "physical" {
					return map[string]any{"edits": items, "transaction_id": id, "commit_evidence": batchHandoffV2}
				}
				args := worktreeBatchArgs(items, id)
				args["commit_evidence"] = batchHandoffV2
				args["optional_capabilities"] = []any{"graph.syntax"}
				return args
			}
			cases := []struct {
				name, before, old, replacement, after string
				offsets                               []int
			}{
				{"[empty].txt", "", "", "-", "-", []int{0}},
				{"pair{a}.txt", "ab", "", "-", "-a-b-", []int{0, 2, 4}},
				{"remove.txt", "ab", "a", "", "b", []int{0}},
			}
			// The routed writer verifies its entire admitted dirty snapshot at
			// Prepare. Seed the targets before publishing that snapshot.
			f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(_ *indexer.CheckoutLifecycle, root string) {
				for _, tc := range cases {
					require.NoError(t, os.WriteFile(filepath.Join(root, tc.name), []byte(tc.before), 0o600))
				}
			})
			defer freezePhysicalBatchRoute(t, f, "active")()
			var changes []any
			for _, tc := range cases {
				changes = append(changes, physicalPathEdit("repo/"+tc.name, tc.old, tc.replacement))
			}
			// Null and absent fields are not the explicit empty strings below.
			for _, field := range []string{"old_string", "new_string"} {
				for _, form := range []string{"missing", "null"} {
					bad := physicalPathEdit("repo/remove.txt", "a", "-")
					if form == "missing" {
						delete(bad, field)
					} else {
						bad[field] = nil
					}
					id := form + "-" + field
					invalid := f.facade(t, f.worktree, tool, call(id, []any{bad}))
					require.True(t, invalid.IsError)
					require.Contains(t, viewResultText(t, invalid), field)
					require.NoDirExists(t, batchTransactionDir(id))
				}
			}
			refused := f.facade(t, f.worktree, tool, call("ambiguous-empty", changes[1:2]))
			failure := lifecycleResultPayload(t, refused)
			require.Equal(t, "unchanged", failure["disk_status"])
			require.Contains(t, failure["error"], "old_string matches 3 locations")
			if refused.Meta != nil {
				require.NotContains(t, refused.Meta.AdditionalFields, batchHandoffMeta)
			}
			requireWorktreeBatchFile(t, f.worktree, cases[1].name, "ab", 0o600)

			changes[1].(map[string]any)["replace_all"] = true
			result := f.facade(t, f.worktree, tool, call("empty-text", changes))
			payload := lifecycleResultPayload(t, result)
			require.Equal(t, "committed", payload["disk_status"], "%+v", payload)
			receipt, journal, found, err := readBatchJournal("empty-text")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, authority == "physical", journal != nil)
			require.Equal(t, f.checkoutID, receipt.CheckoutID)
			require.Len(t, receipt.Results, len(cases))
			evidence := result.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
			require.Len(t, evidence.Files, len(cases))
			for i, tc := range cases {
				requireWorktreeBatchFile(t, f.worktree, tc.name, tc.after, 0o600)
				require.Equal(t, "repo/"+tc.name, receipt.Results[i].FilePath)
				require.Equal(t, "applied", receipt.Results[i].Status)
				want := batchHandoffFile{
					Path: filepath.Join(f.worktree, tc.name), Pre: digestBatchBytes([]byte(tc.before)), Post: digestBatchBytes([]byte(tc.after)),
				}
				for _, offset := range tc.offsets {
					want.Replacements = append(want.Replacements, batchReplacement{EditIndex: i, Offset: offset, InsertedBytes: len(tc.replacement)})
				}
				require.Contains(t, evidence.Files, want)
			}
		})
	}
}
