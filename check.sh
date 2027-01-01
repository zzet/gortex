#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
test "$(git rev-parse HEAD^)" = 6078d189758823ad2288b4295e0da2d58380628e
export TRACE_DIR="$RUNNER_TEMP/receipt-generation-proof"
mkdir -p "$TRACE_DIR"
python3 - <<'PYTRACE'
import json
import os
from pathlib import Path

root=Path(os.environ["TRACE_DIR"])
replacements={}
target=Path("internal/mcp/shared_file_receipt_freshness_contract_shared_test.go").resolve()
text=target.read_text()
old="\tgeneration   atomic.Uint64\n"
assert text.count(old)==1
text=text.replace(old,old+"\tnewerPending atomic.Uint64\n",1)
old="\treturn paths\n}"
assert text.count(old)==1
text=text.replace(old,'''	if state, ok := paths[w.path]; ok && w.armed.Load() && state.Generation > w.generation.Load() &&
		!state.Failed && state.RelationsAt.IsZero() && sharedReceiptInsideFreshnessPhase(".(*Server).decorateToolFreshnessChecked") {
		w.newerPending.Store(state.Generation)
	}
'''+old,1)
old="func sharedReceiptInsideActualFreshWait() bool {\n"
assert text.count(old)==1
text=text.replace(old,'''func sharedReceiptInsideActualFreshWait() bool {
	return sharedReceiptInsideFreshnessPhase(".(*Server).awaitWatchedFreshness")
}

func sharedReceiptInsideFreshnessPhase(name string) bool {
''',1)
old='strings.HasSuffix(frame.Function, ".(*Server).awaitWatchedFreshness")'
assert text.count(old)==1
text=text.replace(old,'strings.HasSuffix(frame.Function, name)',1)
out=root/target.name
out.write_text(text)
replacements[str(target)]=str(out)

target=Path("internal/mcp/shared_file_receipt_freshness_contract_test.go").resolve()
text=target.read_text()
old='''	require.Equal(t, "unknown", freshness.GraphFreshness)
	require.Equal(t, "graph_unknown", freshness.FreshReason)
'''
assert text.count(old)==1
text=text.replace(old,'''	switch freshness.GraphFreshness {
	case "pending":
		require.Greater(t, watched.newerPending.Load(), ticketB.Generation,
			"pending after B completed needs a newer pending generation observed during final freshness decoration")
		require.Equal(t, []string{"main.go"}, freshness.PendingFiles)
		require.Equal(t, "graph_pending", freshness.FreshReason)
		t.Logf("RECEIPT NEWER PENDING PROVEN generation=%d after=%d", watched.newerPending.Load(), ticketB.Generation)
	default:
		require.Equal(t, "unknown", freshness.GraphFreshness)
		require.Equal(t, "graph_unknown", freshness.FreshReason)
	}
''',1)
old='''		GraphFreshness string `json:"graph_freshness"`
'''
assert text.count(old)==1
text=text.replace(old,old+'''		PendingFiles   []string `json:"pending_files"`
''')
text=text.replace('incomplete answer (graph_freshness=unknown) must never claim fresh=true','an incomplete relation answer must never claim fresh=true')
out=root/target.name
out.write_text(text)
replacements[str(target)]=str(out)
(root/"overlay.json").write_text(json.dumps({"Replace":replacements}))
PYTRACE
gofmt -w "$TRACE_DIR"/*.go
go test -overlay "$TRACE_DIR/overlay.json" -trimpath -race \
  -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false \
  -tags gortex_mcp_sharded,gortex_mcp_shard1 \
  -run '^TestSharedReceiptCallersWaitForFreshRelationsWithinOriginalDeadline$' -count 24 -timeout 15m -v ./internal/mcp | tee "$TRACE_DIR/qualified.log"
grep 'RECEIPT NEWER PENDING PROVEN' "$TRACE_DIR/qualified.log"
