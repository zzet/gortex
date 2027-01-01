#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
test "$(git rev-parse HEAD^)" = 6078d189758823ad2288b4295e0da2d58380628e
export TRACE_DIR="$RUNNER_TEMP/receipt-phase"
mkdir -p "$TRACE_DIR"
python3 - <<'PYTRACE'
import json
import os
from pathlib import Path

target=Path("internal/mcp/shared_file_receipt_freshness_contract_shared_test.go").resolve()
text=target.read_text()
original="type sharedReceiptFreshContractWatcher struct {"
assert text.count(original)==1
text=text.replace(original, original+"\n\tt *testing.T")
original="observed := &sharedReceiptFreshContractWatcher{sharedReceiptWatcher:"
assert text.count(original)==1
text=text.replace(original,"observed := &sharedReceiptFreshContractWatcher{t: t, sharedReceiptWatcher:")
original="\treturn paths\n}"
assert text.count(original)==1
trace='''	if w.armed.Load() {
		var pcs [24]uintptr
		n := runtime.Callers(2, pcs[:])
		frames := runtime.CallersFrames(pcs[:n])
		var names []string
		for len(names) < 7 {
			frame, more := frames.Next()
			if at := strings.LastIndex(frame.Function, "/mcp."); at >= 0 {
				names = append(names, frame.Function[at+5:])
			}
			if !more {
				break
			}
		}
		state, present := paths[w.path]
		w.t.Logf("RECEIPT TIER phase=%v at=%s generation=%d present=%t relations=%s proof_failed=%t", names,
			time.Now().Format(time.RFC3339Nano), state.Generation, present,
			state.RelationsAt.Format(time.RFC3339Nano), state.Failed)
	}
'''
text=text.replace(original,trace+original)
if '	"time"\n' not in text:
    text=text.replace('import (\n','import (\n\t"time"\n',1)
root=Path(os.environ["TRACE_DIR"])
out=root/target.name
out.write_text(text)
(root/"overlay.json").write_text(json.dumps({"Replace":{str(target):str(out)}}))
PYTRACE
gofmt -w "$TRACE_DIR/shared_file_receipt_freshness_contract_shared_test.go"
go test -overlay "$TRACE_DIR/overlay.json" -trimpath -race \
  -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false \
  -tags gortex_mcp_sharded,gortex_mcp_shard1 \
  -run '^TestSharedReceiptCallersWaitForFreshRelationsWithinOriginalDeadline$' -count 15 -timeout 15m -v ./internal/mcp
