//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func runVueFixtureGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, out)
}

func writeVueFixtureFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(content), 0o644))
	}
}

func callFacadeJSON(t *testing.T, srv *Server, ctx context.Context, id int, tool string, args map[string]any) map[string]any {
	t.Helper()
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": args,
		},
	})
	require.NoError(t, err)
	reply := srv.MCPServer().HandleMessage(ctx, frame)
	require.NotNil(t, reply)
	raw, err := json.Marshal(reply)
	require.NoError(t, err)
	var envelope struct {
		Error  any                   `json:"error"`
		Result *mcpgo.CallToolResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &envelope))
	require.Nil(t, envelope.Error)
	require.NotNil(t, envelope.Result)
	require.False(t, envelope.Result.IsError, toolResultText(envelope.Result))
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(envelope.Result)), &payload))
	return payload
}

func TestVueSFCProjectionImpactPiniaTestsAndUntrackedDetect(t *testing.T) {
	baseDir := t.TempDir()
	repoRoot := filepath.Join(baseDir, "frontend")
	companionRoot := filepath.Join(baseDir, "shared-lib")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	require.NoError(t, os.MkdirAll(companionRoot, 0o755))

	const paymentVueInitial = `<template>
  <section class="payment-page">
    <h1>Payment Methods</h1>
  </section>
</template>

<script setup lang="ts">
const accountStore = useAccountStore();

useLazyAsyncData("account-payments", async () => {
  await accountStore.fetchPaymentList();
});

function toEdit(id: string): string {
  return "/account/payment/" + id;
}
</script>
`
	const paymentSpec = `import { describe, it } from "vitest";
import PaymentPage from "~/pages/payment/index.vue";

function renderWithI18n(component: unknown) {
  return component;
}

describe("PaymentPage", () => {
  it("mounts default-imported SFC", () => {
    renderWithI18n(PaymentPage);
  });
});
`
	const accountStoreInitial = `import { defineStore } from "pinia";

export const useAccountStore = defineStore("account", {
  actions: {
    async fetchPaymentList() {
      return [];
    },
    async fetchAddresses() {
      return [];
    },
    async uncalledMockOnly() {
      return false;
    },
  },
});
`
	const accountSpecInitial = `import { beforeEach, describe, it, vi } from "vitest";
import { useAccountStore } from "~/stores/account";

describe("account store", () => {
  let accountStore: ReturnType<typeof useAccountStore>;

  beforeEach(() => {
    accountStore = useAccountStore();
  });

  it("fetches payment list via beforeEach binding", async () => {
    await accountStore.fetchPaymentList();
  });

  it("fetches addresses via direct chained getter", async () => {
    await useAccountStore().fetchAddresses();
  });

  it("does not count typed mock calls as real store coverage", () => {
    const mock: Pick<ReturnType<typeof useAccountStore>, "uncalledMockOnly"> = {
      uncalledMockOnly: vi.fn(),
    };
    mock.uncalledMockOnly();
  });
});
`

	// Intentionally omit tsconfig.json / .nuxt/tsconfig.json so Nuxt `~/` alias
	// resolution exercises cachedFindVueNodesByNameInRepo.
	writeVueFixtureFiles(t, repoRoot, map[string]string{
		"package.json":                          `{"name":"vue-frontend","private":true}` + "\n",
		"app/pages/payment/index.vue":           paymentVueInitial,
		"app/pages/payment/tests/index.spec.ts": paymentSpec,
		"app/stores/account.ts":                 accountStoreInitial,
		"app/stores/tests/account.spec.ts":      accountSpecInitial,
	})
	writeVueFixtureFiles(t, companionRoot, map[string]string{
		"index.ts": "export function formatCurrency(v: number): string { return String(v); }\n",
	})

	runVueFixtureGit(t, repoRoot, "init")
	runVueFixtureGit(t, repoRoot, "config", "user.name", "Gortex Test")
	runVueFixtureGit(t, repoRoot, "config", "user.email", "test@gortex.invalid")
	runVueFixtureGit(t, repoRoot, "add", ".")
	runVueFixtureGit(t, repoRoot, "commit", "-m", "baseline")

	dbPath := filepath.Join(baseDir, "graph.db")
	store, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	cm, err := config.NewConfigManager(filepath.Join(baseDir, "global-config.yaml"))
	require.NoError(t, err)
	mi := indexer.NewMultiIndexer(store, testRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	trackRes, err := mi.TrackRepo(config.RepoEntry{Path: repoRoot, Name: "frontend", Workspace: "ws"})
	require.NoError(t, err)
	require.NotNil(t, trackRes)
	prefix := trackRes.RepoPrefix
	require.Equal(t, "frontend", prefix)

	_, err = mi.TrackRepo(config.RepoEntry{Path: companionRoot, Name: "shared", Workspace: "ws"})
	require.NoError(t, err)
	mi.RunGlobalResolve()

	srv := NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:  mi,
		ConfigManager: cm,
	})
	srv.RunAnalysis()

	ctx := WithSessionCWD(WithSessionID(context.Background(), "vue_sfc_e2e"), repoRoot)
	initFrame := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"vue-e2e","version":"1.0"}}}`)
	require.NotNil(t, srv.MCPServer().HandleMessage(ctx, initFrame))

	// 1. Gap 1A: Editing a .vue SFC builds an admitted projection without language_not_projected.
	vueAbs := filepath.Join(repoRoot, "app", "pages", "payment", "index.vue")
	vueGraphPath := prefix + "/app/pages/payment/index.vue"
	updatedVueBytes := []byte(strings.Replace(paymentVueInitial, `"/account/payment/"`, `"/account/payments/"`, 1))
	mutCtx, releaseMut, err := acquireMutationPath(ctx, vueAbs)
	require.NoError(t, err)
	prepared, verdict := srv.prepareAcknowledgedProjection(mutCtx, vueGraphPath, vueAbs, []byte(paymentVueInitial), updatedVueBytes)
	releaseMut()
	require.NotNil(t, prepared)
	require.Empty(t, prepared.refusal, "expected admitted .vue projection, got refusal=%q", prepared.refusal)
	require.NotNil(t, prepared.entry)
	require.False(t, verdict.Blocked)

	// 2. Gap 1B: change(operation:"impact") on both the .vue file and component symbol discovers index.spec.ts.
	wantVueSpec := prefix + "/app/pages/payment/tests/index.spec.ts"
	impactByFile := callFacadeJSON(t, srv, ctx, 2, "change", map[string]any{
		"operation": "impact",
		"target":    map[string]any{"file": "app/pages/payment/index.vue"},
		"output":    map[string]any{"format": "json"},
	})
	require.Contains(t, toStringSlice(impactByFile["test_files"]), wantVueSpec, "file-targeted impact=%v", impactByFile)

	impactBySymbol := callFacadeJSON(t, srv, ctx, 3, "change", map[string]any{
		"operation": "impact",
		"target":    map[string]any{"symbol": vueGraphPath + "::index"},
		"output":    map[string]any{"format": "json"},
	})
	require.Contains(t, toStringSlice(impactBySymbol["test_files"]), wantVueSpec, "symbol-targeted impact=%v", impactBySymbol)

	// 3. Gap 2B: Pinia store action coverage across cold index, spec body edit, and store line-shift + new-action edit.
	findActionID := func(action string) string {
		for _, n := range store.GetFileNodes(prefix + "/app/stores/account.ts") {
			if n != nil && n.Meta != nil && n.Meta["store_factory"] == "useAccountStore" {
				member, _ := n.Meta["store_member"].(string)
				if member == action || n.Name == action || strings.HasSuffix(n.Name, "."+action) {
					return n.ID
				}
			}
		}
		t.Fatalf("store action %q not found in %s/app/stores/account.ts", action, prefix)
		return ""
	}
	wantStoreSpec := prefix + "/app/stores/tests/account.spec.ts"
	assertPiniaTestCoverage := func(callID int, coveredActions []string, uncoveredActions []string) {
		t.Helper()
		var ids []string
		actionIDByName := map[string]string{}
		for _, a := range append(append([]string(nil), coveredActions...), uncoveredActions...) {
			id := findActionID(a)
			actionIDByName[a] = id
			ids = append(ids, id)
		}
		resp := callFacadeJSON(t, srv, ctx, callID, "change", map[string]any{
			"operation": "tests",
			"target":    map[string]any{"symbols": ids},
			"output":    map[string]any{"format": "json"},
		})
		var targetFiles []string
		if targets, ok := resp["test_targets"].([]any); ok {
			for _, item := range targets {
				if m, ok := item.(map[string]any); ok {
					if f, _ := m["file"].(string); f != "" {
						targetFiles = append(targetFiles, f)
					}
				}
			}
		}
		require.Contains(t, targetFiles, wantStoreSpec, "change.tests targets=%v", resp)
		uncovered := toStringSlice(resp["uncovered"])
		for _, a := range coveredActions {
			require.NotContains(t, uncovered, actionIDByName[a], "action %s should be covered: %v", a, resp)
		}
		for _, a := range uncoveredActions {
			require.Contains(t, uncovered, actionIDByName[a], "typed-mock-only action %s must remain uncovered: %v", a, resp)
		}
	}

	// 3a. Cold index verification.
	assertPiniaTestCoverage(4, []string{"fetchPaymentList", "fetchAddresses"}, []string{"uncalledMockOnly"})

	// 3b. Incremental body edit on account.spec.ts (adds call to a future action `syncProfile` and keeps existing calls).
	accountSpecEdited := strings.Replace(
		accountSpecInitial,
		"await useAccountStore().fetchAddresses();",
		"await useAccountStore().fetchAddresses();\n    await accountStore.syncProfile();",
		1,
	)
	writeVueFixtureFiles(t, repoRoot, map[string]string{
		"app/stores/tests/account.spec.ts": accountSpecEdited,
	})
	_, err = mi.IncrementalReindexRepo(prefix, []string{"app/stores/tests/account.spec.ts"})
	require.NoError(t, err)
	assertPiniaTestCoverage(5, []string{"fetchPaymentList", "fetchAddresses"}, []string{"uncalledMockOnly"})

	// 3c. Line-shifting + new-action edit on app/stores/account.ts rebinds existing & waiting store-factory callers.
	accountStoreShifted := `import { defineStore } from "pinia";

// Header comment shifting every action's line numbers during incremental reindex.
// Second comment line.
export const useAccountStore = defineStore("account", {
  actions: {
    async syncProfile() {
      return true;
    },
    async fetchPaymentList() {
      return [];
    },
    async fetchAddresses() {
      return [];
    },
    async uncalledMockOnly() {
      return false;
    },
  },
});
`
	writeVueFixtureFiles(t, repoRoot, map[string]string{
		"app/stores/account.ts": accountStoreShifted,
	})
	_, err = mi.IncrementalReindexRepo(prefix, []string{"app/stores/account.ts"})
	require.NoError(t, err)
	assertPiniaTestCoverage(6, []string{"fetchPaymentList", "fetchAddresses", "syncProfile"}, []string{"uncalledMockOnly"})

	// Restore tracked files cleanly so untracked detection isolates the newly created spec file.
	runVueFixtureGit(t, repoRoot, "checkout", "--", "app/stores/account.ts", "app/stores/tests/account.spec.ts")
	_, err = mi.IncrementalReindexRepo(prefix, []string{"app/stores/account.ts", "app/stores/tests/account.spec.ts"})
	require.NoError(t, err)

	// 4. Gap 2A: Brand-new untracked spec file is immediately reported by change(operation:"detect") with projected symbols.
	const untrackedServerSpec = `import { describe, it } from "vitest";

export function verifyServerPaymentSSR(): boolean {
  return true;
}

describe("payment SSR", () => {
  it("renders on server", () => {
    verifyServerPaymentSSR();
  });
});
`
	untrackedRel := "app/pages/payment/tests/index.server.spec.ts"
	writeVueFixtureFiles(t, repoRoot, map[string]string{
		untrackedRel: untrackedServerSpec,
	})

	detectResp := callFacadeJSON(t, srv, ctx, 7, "change", map[string]any{
		"operation": "detect",
		"output":    map[string]any{"format": "json"},
	})
	require.Contains(t, toStringSlice(detectResp["changed_files"]), untrackedRel, "detect=%v", detectResp)

	foundUntrackedFC := false
	if fcs, ok := detectResp["file_changes"].([]any); ok {
		for _, item := range fcs {
			m, _ := item.(map[string]any)
			if m["path"] == untrackedRel {
				foundUntrackedFC = true
				require.Equal(t, true, m["untracked"], "file_change=%v", m)
				require.Equal(t, "added", m["change_kind"], "file_change=%v", m)
			}
		}
	}
	require.True(t, foundUntrackedFC, "expected %s in file_changes: %v", untrackedRel, detectResp["file_changes"])

	foundProjectedSymbol := false
	if syms, ok := detectResp["changed_symbols"].([]any); ok {
		for _, item := range syms {
			m, _ := item.(map[string]any)
			if m["name"] == "verifyServerPaymentSSR" {
				foundProjectedSymbol = true
			}
		}
	}
	require.True(t, foundProjectedSymbol, "expected projected symbol verifyServerPaymentSSR in changed_symbols: %v", detectResp["changed_symbols"])
	require.Equal(t, "NONE", detectResp["risk"], "untracked-only detect must not seed impact analysis: %v", detectResp)

	// 4b. Large unignored directory reports untracked_truncated without flooding changed_files or seeding impact.
	largeVenvDir := filepath.Join(repoRoot, "unignored_venv", "site-packages")
	require.NoError(t, os.MkdirAll(largeVenvDir, 0o755))
	for i := 0; i < 120; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(largeVenvDir, fmt.Sprintf("mod_%03d.py", i)), []byte("def f(): return 1\n"), 0o644))
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(repoRoot, "unignored_venv")) })

	truncDetectResp := callFacadeJSON(t, srv, ctx, 8, "change", map[string]any{
		"operation": "detect",
		"output":    map[string]any{"format": "json"},
	})
	require.Equal(t, true, truncDetectResp["untracked_truncated"], "detect=%v", truncDetectResp)
	require.Greater(t, truncDetectResp["untracked_at_least"], float64(1), "detect=%v", truncDetectResp)
	require.Contains(t, toStringSlice(truncDetectResp["changed_files"]), untrackedRel)
	for _, f := range toStringSlice(truncDetectResp["changed_files"]) {
		require.False(t, strings.HasPrefix(f, "unignored_venv/"), "large unignored dir leaked into changed_files: %s", f)
	}

	// 4b-ii. When ONLY collapsed untracked content exists (0 expanded changed_files),
	// summary must NOT report "no changes detected".
	require.NoError(t, os.Remove(filepath.Join(repoRoot, filepath.FromSlash(untrackedRel))))
	collapsedOnlyResp := callFacadeJSON(t, srv, ctx, 80, "change", map[string]any{
		"operation": "detect",
		"output":    map[string]any{"format": "json"},
	})
	require.Equal(t, true, collapsedOnlyResp["untracked_truncated"], "detect=%v", collapsedOnlyResp)
	require.GreaterOrEqual(t, collapsedOnlyResp["untracked_at_least"], float64(1), "detect=%v", collapsedOnlyResp)
	require.Empty(t, toStringSlice(collapsedOnlyResp["changed_files"]), "detect=%v", collapsedOnlyResp)
	require.NotEqual(t, "no changes detected", collapsedOnlyResp["summary"], "detect=%v", collapsedOnlyResp)
	require.Contains(t, collapsedOnlyResp["summary"], "untracked content present", "detect=%v", collapsedOnlyResp)
	compactLine := compactDetectConsumer(collapsedOnlyResp, nil, nil, relationFreshness{})
	require.Contains(t, compactLine, "untracked_truncated\ttrue\t")
	require.Contains(t, compactLine, "untracked content present")

	// 4c. Non-Vue file-targeted impact does not add type-only importing tests via IncludeFileImporterTestsContext.
	typeOnlySpecRel := "app/stores/tests/account-types.spec.ts"
	writeVueFixtureFiles(t, repoRoot, map[string]string{
		typeOnlySpecRel: "import type { useAccountStore } from '~/stores/account';\nexport type AccountStoreType = ReturnType<typeof useAccountStore>;\n",
	})
	_, err = mi.IncrementalReindexRepo(prefix, []string{typeOnlySpecRel})
	require.NoError(t, err)
	nonVueImpactResp := callFacadeJSON(t, srv, ctx, 9, "change", map[string]any{
		"operation": "impact",
		"target":    map[string]any{"file": "app/stores/account.ts"},
		"output":    map[string]any{"format": "json"},
	})
	for _, tf := range toStringSlice(nonVueImpactResp["test_files"]) {
		require.NotContains(t, tf, "account-types.spec.ts", "non-Vue target.file must not add type-only importing spec: %v", nonVueImpactResp)
	}

	// 5. FrameworkSynthesizers = [] leaves store-factory calls unbound across both Resolver and CrossRepoResolver.
	t.Run("FrameworkSynthesizersDisabled", func(t *testing.T) {
		subDir := t.TempDir()
		subRepo := filepath.Join(subDir, "frontend-no-synth")
		subCompanion := filepath.Join(subDir, "companion-no-synth")
		writeVueFixtureFiles(t, subRepo, map[string]string{
			".gortex.yaml":                     "index:\n  framework_synthesizers: []\n",
			"app/stores/account.ts":            accountStoreInitial,
			"app/stores/tests/account.spec.ts": accountSpecInitial,
		})
		writeVueFixtureFiles(t, subCompanion, map[string]string{
			".gortex.yaml": "index:\n  framework_synthesizers: []\n",
			"helper.ts":    "export function fetchPaymentList() { return 'wrong-free-fn'; }\n",
		})

		subStore, err := store_sqlite.Open(filepath.Join(subDir, "graph.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = subStore.Close() })

		subCM, err := config.NewConfigManager(filepath.Join(subDir, "global.yaml"))
		require.NoError(t, err)
		subMI := indexer.NewMultiIndexer(subStore, testRegistry(), search.NewNull(), subCM, zap.NewNop())
		t.Cleanup(func() { _ = subMI.Close(context.Background()) })

		resA, err := subMI.TrackRepo(config.RepoEntry{Path: subRepo, Name: "fe", Workspace: "ws"})
		require.NoError(t, err)
		_, err = subMI.TrackRepo(config.RepoEntry{Path: subCompanion, Name: "comp", Workspace: "ws"})
		require.NoError(t, err)
		subMI.RunGlobalResolve()

		specOutEdges := subStore.GetOutEdges(resA.RepoPrefix + "/app/stores/tests/account.spec.ts")
		sawUnresolvedStoreCall := false
		for _, e := range specOutEdges {
			if e != nil && e.Kind == graph.EdgeCalls && e.Meta != nil && e.Meta["via"] == "store-factory" {
				sawUnresolvedStoreCall = true
				require.True(t, graph.IsUnresolvedTarget(e.To), "store-factory edge must remain unresolved when FrameworkSynthesizers=[]: %+v", e)
			}
		}
		require.True(t, sawUnresolvedStoreCall, "expected unresolved store-factory call edges on spec file")
	})
}

func toStringSlice(v any) []string {
	items, ok := v.([]any)
	if !ok {
		if ss, ok := v.([]string); ok {
			return ss
		}
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestDetectFreshnessKeysIncludesRenameOldAndNewExcludesUntracked(t *testing.T) {
	diff := &analysis.DiffResult{
		ChangedFiles: []string{"app/new.ts", "app/old.ts", "app/untracked.spec.ts"},
		FileChanges: []analysis.FileChange{
			{Path: "app/new.ts", PreviousPath: "app/old.ts", Kind: analysis.FileRenamed},
			{Path: "app/untracked.spec.ts", Kind: analysis.FileAdded, Untracked: true},
		},
	}
	keys := detectFreshnessKeys("fe", diff)
	require.Equal(t, []string{"fe/app/new.ts", "fe/app/old.ts"}, keys)
}
