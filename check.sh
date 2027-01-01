#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=a3932c91ef162af746d79add4e4d28024e7fd89f
pin=e63447dfb13e8ec99ecad932d2c343108a91bf0e
work="$RUNNER_TEMP/exact-refusal"
git fetch -q origin +refs/pull/3721/head:refs/remotes/pr/3721
test "$(git rev-parse refs/remotes/pr/3721)" = "$pin"
if [ "$PART" -eq 0 ]; then
  git worktree add -q --detach "$work" "$pin"
else
  git worktree add -q --detach "$work" "$base"
fi
cd "$work"
race=(-race -trimpath -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
pattern='^Test(ExactDetectPreservesViewFailureCause|DetectChangesUsesSelectedCheckoutAndLabelsPendingGraph|CheckoutControlDoesNotRelaxExactAutoCWDQueries|ChangeFileDetectWorktreeDeadline|DetectChangesPendingCheckoutDoesNotReadGraph|WithdrawnExactnessRefusalIsScopedToRequireExact|DetectChangesLabelsPendingChangedFile|DetectPublicationDeadlineAndTerminalResults|StrictFreshnessRefusal|FreshnessFieldsHaveOneProducer|FreshnessCompleteConsistency)'
if [ "$PART" -eq 0 ]; then
  git diff --check "$base" HEAD
  test -z "$(gofmt -l internal/mcp/{checkout_control_test,overlay}.go)"
  for shard in 1 2; do
    go test "${race[@]}" -tags "gortex_mcp_sharded,gortex_mcp_shard$shard" ./internal/mcp -run "$pattern" -count=1 -timeout 35m -v
  done
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
  go vet ./internal/mcp/...
  "$(go env GOPATH)/bin/golangci-lint" run --allow-parallel-runners ./internal/mcp/...
else
  pins=(33c8d86e094da10a10caf5549927601aa623f5d8 b2995ad52b217084dae6ebf5d6be08196613b1a3 7bae1d848ca0107ffab7c4742ba776757dc77b19)
  for ix in 0 1 2; do
    n=$((3717+ix))
    git fetch -q origin "+refs/pull/$n/head:refs/remotes/pr/$n"
    test "$(git rev-parse "refs/remotes/pr/$n")" = "${pins[$ix]}"
    git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "${pins[$ix]}"
  done
  set +e
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-commit "$pin"
  state=$?
  set -e
  test "$state" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/mcp/overlay.go
  git checkout --ours -- internal/mcp/overlay.go
  python3 - <<'PY'
from pathlib import Path
p = Path('internal/mcp/overlay.go')
s = p.read_text()
before = '''if controlOperation != "detect_changes" && controlOperation != changeToolName || control == nil || !control.CheckoutScoped {
					return freshnessRefusalResult(viewErr), nil
				}'''
after = '''allowFileOnly := !requireExactView && (controlOperation == "detect_changes" || controlOperation == changeToolName)
				if !allowFileOnly || control == nil || !control.CheckoutScoped {
					return freshnessRefusalResult(viewErr), nil
				}'''
assert s.count(before) == 1
p.write_text(s.replace(before, after))
PY
  git add internal/mcp/overlay.go
  git diff --cached --check
  python3 - <<'PY'
from pathlib import Path
p = Path('internal/mcp/checkout_control_test.go')
s = p.read_text()
needle = 'assertToolError(t, res, graphview.CodeViewBuilding)\n\t\t\trequire.NotContains(t, text, "the requested exact checkout view is unavailable",'
insert = '''assertToolError(t, res, graphview.CodeViewBuilding)
			require.NotNil(t, res.Meta)
			meta, ok := res.Meta.AdditionalFields["freshness"].(map[string]any)
			require.True(t, ok, "%v", res.Meta)
			require.Contains(t, meta, "waited_ms")
			if tc.failed {
				require.Equal(t, "failed", meta["graph_freshness"])
				require.Equal(t, "publication_failed", meta["fresh_reason"])
			} else {
				require.Equal(t, "pending", meta["graph_freshness"])
				require.Equal(t, "deadline_exceeded", meta["fresh_reason"])
				require.Equal(t, deadline.UTC().Format(time.RFC3339), meta["wait_deadline"])
			}
			require.NotContains(t, text, "the requested exact checkout view is unavailable",'''
assert s.count(needle) == 1
p.write_text(s.replace(needle,insert))
PY
  gofmt -w internal/mcp/checkout_control_test.go
  for shard in 1 2; do
    go test "${race[@]}" -tags "gortex_mcp_sharded,gortex_mcp_shard$shard" ./internal/mcp -run "$pattern" -count=1 -timeout 35m -v
  done
  go test "${race[@]}" ./cmd/gortex -run '^TestCLIRequireFresh' -count=1 -timeout 35m -v
fi
printf 'RESULT exact refusal PR 3721 at %s part %s\n' "$pin" "$PART"
