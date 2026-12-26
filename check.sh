set -u
echo "HEAD $(git rev-parse HEAD)"
PAT='TestViewsGuideStatesTheRequestLevelFreshnessContract|TestClosedToolsReadOnlyDeclaredArgs|TestContractCoreCapabilityTableMatchesConsumers|TestOffsetPaginationExhaustiveWalkUnderBudget|TestWinnowSymbols_WeightsFollowContributions|TestWinnow|TestParseCritique|TestCritique'
if go build ./... ; then echo "RESULT build ok"; else echo "RESULT build FAIL"; exit 1; fi
if go vet ./internal/mcp ./internal/analysis ./internal/graph/... ; then echo "RESULT vet ok"; else echo "RESULT vet FAIL"; fi
if go test -count=1 -timeout 20m -run "$PAT" -v ./internal/mcp > "$RUNNER_TEMP/a.txt" 2>&1; then echo "RESULT named tests ok"; else echo "RESULT named tests FAIL"; fi
grep -E '^\s*--- (PASS|FAIL)|_test.go:[0-9]+:' "$RUNNER_TEMP/a.txt" | cut -c1-220 | sort | uniq -c | head -60
if go test -count=1 -timeout 20m ./internal/analysis/... ./internal/graph ./internal/graph/storetest/... ./internal/entrypoints/... > "$RUNNER_TEMP/b.txt" 2>&1; then echo "RESULT analysis+graph ok"; else echo "RESULT analysis+graph FAIL"; fi
grep -E '^(ok|FAIL|---)' "$RUNNER_TEMP/b.txt" | head -30
git show dde4d92cb4ad919425a20aa4c93320d817929aed:internal/mcp/tools_winnow.go > internal/mcp/tools_winnow.go || echo "RESULT old file missing"
if go test -count=1 -timeout 10m -run 'TestWinnowSymbols_WeightsFollowContributions' ./internal/mcp > "$RUNNER_TEMP/c.txt" 2>&1; then echo "RESULT new test WITHOUT the change: passes (BAD)"; else echo "RESULT new test WITHOUT the change: red (good)"; fi
grep -E 'Error:|fields=|^FAIL|cannot|undefined' "$RUNNER_TEMP/c.txt" | head -6
echo "RESULT end"
