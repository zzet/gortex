set -u
echo "HEAD $(git rev-parse HEAD)"
PAT='TestViewsGuideStatesTheRequestLevelFreshnessContract|TestClosedToolsReadOnlyDeclaredArgs|TestContractCoreCapabilityTableMatchesConsumers|TestOffsetPaginationExhaustiveWalkUnderBudget|TestWinnowSymbols_WeightsFollowContributions|TestWinnow|TestParseCritique|TestCritique'
if go build ./... ; then echo "RESULT build ok"; else echo "RESULT build FAIL"; exit 1; fi
if go vet ./... ; then echo "RESULT vet ok"; else echo "RESULT vet FAIL"; fi
if go test -count=1 -timeout 20m -run "$PAT" -v ./internal/mcp > "$RUNNER_TEMP/a.txt" 2>&1; then echo "RESULT named tests ok"; else echo "RESULT named tests FAIL"; fi
grep -E '^\s*--- (PASS|FAIL)|_test.go:[0-9]+:' "$RUNNER_TEMP/a.txt" | cut -c1-220 | sort | uniq -c | head -60
if go test -count=1 -timeout 20m ./internal/analysis/... ./internal/graph ./internal/graph/storetest/... ./internal/entrypoints/... > "$RUNNER_TEMP/b.txt" 2>&1; then echo "RESULT analysis+graph ok"; else echo "RESULT analysis+graph FAIL"; fi
grep -E '^(ok|FAIL|---)' "$RUNNER_TEMP/b.txt" | head -30
echo "RESULT end"
