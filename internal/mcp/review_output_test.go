//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/review"
)

const reviewOutputFile = "internal/demo/price.go"

// One edit, an oversized context line for patch pagination and an unchanged
// caller large enough to hit the pack budget independently of the wire cap.
func reviewOutputClient(t *testing.T) func(string, map[string]any) string {
	t.Helper()
	source := "package demo\n\nfunc Price() string {\n\t// " + strings.Repeat("x", 2200) + "\n" +
		"\treturn \"before\"\n}\n\nfunc Quote() string {\n\t//" + strings.Repeat(" note", 3500) + "\n" +
		"\treturn Price()\n}\n\nfunc Checkout() string { return Quote() }\n"
	dir := initReviewDiffGitRepo(t, map[string]string{reviewOutputFile: source})
	require.NoError(t, os.WriteFile(filepath.Join(dir, reviewOutputFile), []byte(strings.Replace(source, "before", "after", 1)), 0o644))
	runGitT(t, dir, "commit", "-am", "change price")
	srv := indexedSiblingServer(t, dir)
	t.Cleanup(srv.indexer.Close)
	ctx := guardE2ESession(t, srv, "review-output")
	id := 1
	return func(name string, args map[string]any) string {
		t.Helper()
		id++
		res := guardE2ECall(t, srv, ctx, id, name, args)
		body := guardResultText(res)
		require.False(t, res.IsError, "%s: %s", args["operation"], body)
		return body
	}
}

func TestReviewOutputDiscovery(t *testing.T) {
	call := reviewOutputClient(t)
	capability := func(op, detail string) map[string]any {
		t.Helper()
		args := map[string]any{"domain": "review", "operation": op, "detail": detail}
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(call("capabilities", args)), &result))
		return result
	}
	for _, listing := range []map[string]any{capability("", "summary"), capability("sibling_context", "schema")} {
		require.NotContains(t, listing, "response_schema")
		require.NotContains(t, listing, "examples")
		if ops, ok := listing["operations"].([]any); ok {
			for _, op := range ops {
				require.NotContains(t, op, "response_schema")
				require.NotContains(t, op, "examples")
			}
		}
	}
	caps := make(map[string]map[string]any)
	for _, op := range []string{"patch", "diff_context", "pack"} {
		caps[op] = capability(op, "schema")
		full := capability(op, "full_schema")
		require.NotEmpty(t, caps[op]["response_schema"])
		require.Equal(t, caps[op]["response_schema"], full["response_schema"])
		require.Equal(t, caps[op]["examples"], full["examples"])
		for _, c := range []map[string]any{caps[op], full} {
			input, err := json.Marshal(c["input_schema"])
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(input)), c["schema_hash"])
		}
	}
	run := func(example any) string {
		t.Helper()
		args := example.(map[string]any)
		schema := caps[args["operation"].(string)]["input_schema"].(map[string]any)
		require.NoError(t, validateFacadeSchema(schema, args, "$"))
		return call("review", args)
	}
	patch := caps["patch"]["examples"].([]any)
	require.Len(t, patch, 2)
	type pageResult struct {
		ChangesetID string `json:"changeset_id"`
		NextCursor  string `json:"next_cursor"`
		Patch       struct {
			Complete bool
			Files    []struct {
				File  string
				Hunks []struct {
					ID     string `json:"hunk_id"`
					Diff   string
					Offset int
				}
			}
		}
	}
	first := run(patch[0])
	var page pageResult
	require.NoError(t, json.Unmarshal([]byte(first), &page))
	require.NotEmpty(t, page.NextCursor)
	require.False(t, page.Patch.Complete)
	var diff strings.Builder
	var hunkID string
	for count := 0; ; count++ {
		require.Less(t, count, 10, "cursor did not finish the small patch")
		require.Len(t, page.Patch.Files, 1)
		file := page.Patch.Files[0]
		require.Equal(t, reviewOutputFile, file.File)
		for _, h := range file.Hunks {
			if hunkID == "" {
				hunkID = h.ID
			}
			require.NotEmpty(t, h.ID)
			require.Equal(t, hunkID, h.ID)
			require.Equal(t, diff.Len(), h.Offset)
			diff.WriteString(h.Diff)
		}
		if page.NextCursor == "" {
			break
		}
		opts := patch[1].(map[string]any)["options"].(map[string]any)
		require.Contains(t, opts, "cursor")
		opts["cursor"] = page.NextCursor
		var next pageResult
		require.NoError(t, json.Unmarshal([]byte(run(patch[1])), &next))
		require.NotEqual(t, page.NextCursor, next.NextCursor)
		page = next
	}
	require.True(t, page.Patch.Complete)
	require.Contains(t, diff.String(), "@@")
	require.Contains(t, diff.String(), "-\treturn \"before\"\n+\treturn \"after\"\n")

	investigate := caps["diff_context"]["examples"].([]any)
	require.Len(t, investigate, 2)
	var context struct{ Files []diffFileGroup }
	require.NoError(t, json.Unmarshal([]byte(run(investigate[0])), &context))
	require.Len(t, context.Files, 1)
	require.Equal(t, reviewOutputFile, context.Files[0].FilePath)
	require.NotEmpty(t, context.Files[0].Symbols)
	var selected pageResult
	require.NoError(t, json.Unmarshal([]byte(run(investigate[1])), &selected))
	require.Equal(t, page.ChangesetID, selected.ChangesetID)
	require.Equal(t, reviewOutputFile, selected.Patch.Files[0].File)

	pack := caps["pack"]["examples"].([]any)
	require.Len(t, pack, 1)
	sections := gcxSections(t, run(pack[0]))
	require.Equal(t, "review_pack.summary", sections[0].Header.Tool)
	require.NotEmpty(t, sections[0].Rows[0]["verdict"])
	require.Equal(t, "false", sections[0].Header.Meta["pack_truncated"])
}

func TestReviewPackFacadeTiersAndBudgets(t *testing.T) {
	call := reviewOutputClient(t)
	run := func(format string, include bool, maxBytes, maxTokens int) string {
		t.Helper()
		args := map[string]any{
			"operation": "pack",
			"source":    map[string]any{"base": "HEAD^"},
			"options":   map[string]any{"include_pack": include, "max_tokens": maxTokens},
			"output":    map[string]any{"format": format, "max_bytes": maxBytes},
		}
		body := call("review", args)
		if maxBytes > 0 {
			require.LessOrEqual(t, len(body), maxBytes)
		}
		if maxTokens > 0 {
			require.LessOrEqual(t, len(body), tokensToBytes(maxTokens))
		}
		return body
	}
	var gates reviewPackDiffOut
	require.NoError(t, json.Unmarshal([]byte(run("json", false, 6500, 0)), &gates))
	require.Nil(t, gates.Pack)
	require.NotEmpty(t, gates.Verdict)
	require.NotNil(t, gates.Checks)
	var byDefault reviewPackDiffOut
	body := call("review", map[string]any{
		"operation": "pack",
		"source":    map[string]any{"base": "HEAD^"},
		"output":    map[string]any{"format": "json"},
	})
	require.NoError(t, json.Unmarshal([]byte(body), &byDefault))
	require.Equal(t, gates, byDefault)
	plain := gcxSections(t, run("gcx", false, 6500, 0))
	require.NotContains(t, plain[0].Header.Meta, "pack_truncated")
	for _, section := range plain {
		require.NotContains(t, []string{"review_pack.pack_changed", "review_pack.pack_callers", "review_pack.pack_outline"}, section.Header.Tool)
	}

	for _, tc := range []struct {
		maxBytes, maxTokens int
		packCut, wireCut    bool
	}{
		{0, 0, false, false},
		{6500, 0, false, true},
		{0, 2500, true, false},
	} {
		var out struct {
			reviewPackDiffOut
			TransportCut bool `json:"_truncated_by_budget"`
		}
		require.NoError(t, json.Unmarshal([]byte(run("json", true, tc.maxBytes, tc.maxTokens)), &out))
		require.Equal(t, gates.Verdict, out.Verdict)
		require.Equal(t, gates.Checks, out.Checks)
		require.Equal(t, gates.ChangedSymbols, out.ChangedSymbols)
		p := out.Pack
		require.NotNil(t, p)
		require.Equal(t, tc.packCut, p.Truncated)
		require.Equal(t, tc.wireCut, out.TransportCut)
		require.NotEmpty(t, p.Changed)
		require.Equal(t, reviewOutputFile, p.Changed[0].File)
		require.Contains(t, p.Changed[0].Diff, "after")
		if !tc.packCut && !tc.wireCut {
			require.NotEmpty(t, p.Callers)
			require.Contains(t, p.Callers[0].Source, "return Price()")
			require.NotEmpty(t, p.Outline)
			require.Contains(t, p.Outline[0].Signature, "Checkout")
		} else {
			require.Empty(t, p.Callers, "do not split a caller's source")
		}

		sections := gcxSections(t, run("gcx", true, tc.maxBytes, tc.maxTokens))
		require.GreaterOrEqual(t, len(sections), len(plain))
		for i, gate := range plain {
			require.Equal(t, gate.Header.Tool, sections[i].Header.Tool)
			require.Equal(t, gate.Rows, sections[i].Rows)
		}
		meta := sections[0].Header.Meta
		require.Equal(t, strconv.FormatBool(tc.packCut), meta["pack_truncated"])
		require.Equal(t, strconv.FormatBool(tc.wireCut), meta["truncated_by_budget"])
		require.Equal(t, string(gates.Checks.Rulepack.Status), meta["rulepack"])
		require.Equal(t, string(gates.Checks.Impact.Status), meta["impact"])
		rows := map[string][]map[string]string{}
		for _, section := range sections[len(plain):] {
			rows[section.Header.Tool] = section.Rows
		}
		for _, tier := range []struct {
			name    string
			entries []review.PackEntry
		}{{"changed", p.Changed}, {"callers", p.Callers}, {"outline", p.Outline}} {
			got := rows["review_pack.pack_"+tier.name]
			require.Len(t, got, len(tier.entries), tier.name)
			if !tc.wireCut {
				require.Equal(t, strconv.Itoa(len(got)), meta["pack_"+tier.name])
			}
			for i, entry := range tier.entries {
				require.Equal(t, entry.ID, got[i]["id"])
				require.Equal(t, entry.File, got[i]["file"])
				require.Equal(t, strconv.Itoa(entry.Line), got[i]["line"])
				require.Equal(t, entry.Tier, got[i]["tier"])
				require.Equal(t, entry.Diff, got[i]["diff"])
				require.Equal(t, entry.Source, got[i]["source"])
				require.Equal(t, entry.Signature, got[i]["signature"])
			}
		}
	}
}

func TestReviewPackJSONFieldsAndStructuredContent(t *testing.T) {
	dir, _ := reviewGitRepo(t)
	srv := indexedSiblingServer(t, dir)
	t.Cleanup(srv.indexer.Close)
	for _, capBytes := range []int{0, 32000} {
		// Exercise the shared fields filter without advertising a new option.
		res := callReviewPack(t, srv, map[string]any{
			"base": "base-ref", "format": "json", "include_pack": true, "fields": "id", "max_bytes": capBytes,
		})
		require.False(t, res.IsError, guardResultText(res))
		var fields map[string]any
		require.NoError(t, json.Unmarshal([]byte(guardResultText(res)), &fields))
		changed := fields["changed_symbols"].([]any)
		require.NotEmpty(t, changed)
		for _, row := range changed {
			require.Len(t, row, 1)
			require.NotEmpty(t, row.(map[string]any)["id"])
		}
		require.NotEmpty(t, fields["pack"].(map[string]any)["changed"])
		require.NotNil(t, res.StructuredContent)
		structured, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		require.JSONEq(t, guardResultText(res), string(structured))
	}
}

func TestReviewPackJSONUnknownShapeBudget(t *testing.T) {
	const budget = 350
	var req mcp.CallToolRequest
	req.Params.Name = "review_pack"
	req.Params.Arguments = map[string]any{"include_pack": true, "max_tokens": 100, "format": "json"}
	fields := map[string]any{
		"verdict": "BLOCK", "pack": "unrecognized", "findings": []any{strings.Repeat("x", 500)},
	}
	res := fitReviewPackJSON(t.Context(), req, nil, fields, budget)
	body := guardResultText(res)
	require.False(t, res.IsError, body)
	require.LessOrEqual(t, len(body), budget)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	require.Equal(t, "BLOCK", out["verdict"])
	require.Equal(t, "unrecognized", out["pack"])
	require.Equal(t, []any{}, out["findings"])
	require.Equal(t, true, out[budgetTruncatedKey])
	require.Equal(t, true, out["_truncated_by_tokens"])
	require.Equal(t, float64(100), out["_max_tokens"])
	structured, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.JSONEq(t, body, string(structured))
}

func TestReviewPackGCXGrowingHeaderKeepsVerdictAndChecks(t *testing.T) {
	// Simulate a late cap on a header without a reserved transport flag.
	data, err := encodeReviewPack(map[string]any{
		"verdict": "BLOCK",
		"checks": &review.ReviewChecks{
			Rulepack: review.CheckStatus{Status: review.CheckPartial, Reason: "incomplete source"},
			Impact:   review.CheckStatus{Status: review.CheckSkipped, Reason: "no index"},
		},
		"findings": []map[string]any{{"message": strings.Repeat("x", 2000)}},
	}, 0)
	require.NoError(t, err)
	trimmed := trimReviewPackGCX(data, 1000)
	require.LessOrEqual(t, len(trimmed), 1000)
	sections := gcxSections(t, string(trimmed))
	require.GreaterOrEqual(t, len(sections), 2)
	require.Equal(t, "true", sections[0].Header.Meta["truncated_by_budget"])
	require.Equal(t, "BLOCK", sections[0].Rows[0]["verdict"])
	require.Equal(t, "review_pack.checks", sections[1].Header.Tool)
	require.Len(t, sections[1].Rows, 2)
	require.Equal(t, "incomplete source", sections[1].Rows[0]["reason"])
	require.Equal(t, "no index", sections[1].Rows[1]["reason"])
}

func TestReviewPackFacadePreservesPartialChecks(t *testing.T) {
	call := reviewOutputClient(t)
	// The broken new file leaves a check incomplete. Include a large edited
	// symbol too so the transport must cut even after building a small pack.
	diff := "diff --git a/broken.go b/broken.go\nnew file mode 100644\n--- /dev/null\n+++ b/broken.go\n" +
		"@@ -0,0 +1,3 @@\n+package demo\n+func ??? {\n+}\n" +
		"diff --git a/internal/demo/price.go b/internal/demo/price.go\n--- a/internal/demo/price.go\n+++ b/internal/demo/price.go\n" +
		"@@ -5 +5 @@\n-\treturn \"after\"\n+\treturn \"" + strings.Repeat(" note", 1800) + "\"\n"
	run := func(format string, budget int) string {
		t.Helper()
		body := call("review", map[string]any{
			"operation": "pack",
			"source":    map[string]any{"diff": diff},
			"options":   map[string]any{"include_pack": true, "max_tokens": 1200},
			"output":    map[string]any{"format": format, "max_bytes": budget},
		})
		require.LessOrEqual(t, len(body), budget)
		return body
	}
	var out struct {
		reviewPackDiffOut
		TransportCut bool `json:"_truncated_by_budget"`
	}
	body := run("json", 1200)
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	require.NotNil(t, out.Checks)
	require.Equal(t, review.CheckPartial, out.Checks.Rulepack.Status)
	require.NotEmpty(t, out.Checks.Rulepack.Reason)
	require.NotNil(t, out.Pack)
	require.True(t, out.Pack.Truncated)
	require.True(t, out.TransportCut)
	sections := gcxSections(t, run("gcx", 1200))
	require.GreaterOrEqual(t, len(sections), 2)
	require.Equal(t, "true", sections[0].Header.Meta["pack_truncated"])
	require.Equal(t, "true", sections[0].Header.Meta["truncated_by_budget"])
	require.Equal(t, out.Verdict, sections[0].Rows[0]["verdict"])
	require.Equal(t, "review_pack.checks", sections[1].Header.Tool)
	require.Len(t, sections[1].Rows, 2)
	require.Equal(t, string(out.Checks.Rulepack.Status), sections[1].Rows[0]["status"])
	require.Equal(t, out.Checks.Rulepack.Reason, sections[1].Rows[0]["reason"])
	require.Equal(t, string(out.Checks.Impact.Status), sections[1].Rows[1]["status"])
}
