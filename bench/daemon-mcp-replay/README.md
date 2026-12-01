# Daemon MCP socket replay

Single-tool latency and payload-parity replay harness against a running `gortex` daemon over its real socket.

`bench/daemon-latency` builds an in-process MCP server (no daemon socket or contract runtime), and `bench/load` runs a multi-agent workload. `bench/daemon-mcp-replay` fills the gap between them: it speaks MCP JSON-RPC framing over the live daemon socket for one tool and one session binding (`-cwd`), timing the first call separately from warm calls and hashing the response payload.

## What it measures

- **End-to-end daemon MCP call latency** — socket write, daemon dispatch, contract runtime / reader wrapping, tool execution, response encode, and socket read.
- **First vs. warm separation** — `first_ms` is recorded separately from the `-calls` warm loop (`warm_ms`), with per-call elapsed offsets from the start of the first call (`first_since_connect_ms`, `warm_since_connect_ms`).
- **Settled percentiles** — `-discard N` drops the first `N` warm calls from `p50_ms` / `p95_ms` / `max_ms` while preserving the full-sample `p50_all_ms` / `p95_all_ms` / `max_all_ms` and raw `warm_ms` array.
- **Payload parity** — every warm call must match the first call byte-for-byte; `response_sha256` and `response_bytes` let paired baseline/candidate runs verify identical output.

## Paired freeze / copy / replay recipe

Freeze a store once in an isolated XDG/socket environment, then copy the frozen store per build and round so baseline and candidate binaries see identical SQLite state:

```sh
# 1. Freeze once into an isolated XDG/socket environment.
gortex daemon start --detach --backend-path <frozen>/store.sqlite --tools readonly
gortex track <corpus>
gortex daemon stop

# 2. Copy the frozen store for a single run (repeat per build and alternating round).
cp <frozen>/store.sqlite* <run>/

# 3. Start baseline or candidate daemon with identical flags and isolation.
<binary> daemon start --detach --backend-path <run>/store.sqlite --tools readonly

# 4. Probe readiness over the daemon socket.
go run ./bench/daemon-mcp-replay -probe -socket <sock> -cwd <corpus>

# 5. Replay unbound (-cwd "") and bound (-cwd <corpus>) sessions.
go run ./bench/daemon-mcp-replay -socket <sock> -cwd ""       -calls 60 -out unbound.json -response-out unbound.response.json
go run ./bench/daemon-mcp-replay -socket <sock> -cwd <corpus> -calls 30 -out bound.json   -response-out bound.response.json

<binary> daemon stop
```

To target another MCP tool, pass `-tool` and `-args`:

```sh
go run ./bench/daemon-mcp-replay \
  -socket <sock> \
  -cwd <corpus> \
  -tool search_symbols \
  -args '{"query":"Handler","limit":20}' \
  -calls 50 \
  -discard 10 \
  -out search.json
```

## Flags

- `-socket PATH` — daemon socket path (required).
- `-cwd DIR` — session working directory; empty string selects an unbound session (default `""`).
- `-tool NAME` — MCP tool name (default `get_repo_outline`).
- `-args JSON` — JSON object passed as `arguments` (default `{"format":"json"}`).
- `-calls N` — number of warm calls after the first call (default `50`).
- `-discard N` — drop the first `N` warm calls from `p50_ms` / `p95_ms` / `max_ms` (default `0`).
- `-out PATH` — write JSON summary (including raw `warm_ms` samples) to a file in addition to stdout.
- `-response-out PATH` — write the first tool response payload to a file.
- `-probe` — connect, call `graph_stats` once, print `ready nodes=<n>`, and exit.
- `-deadline DURATION` — per-call socket deadline (default `180s`).

## Output

Prints (and optionally writes to `-out`) a single JSON object containing `tool`, `cwd`, `calls`, `first_ms`, `first_since_connect_ms`, `p50_ms`, `p95_ms`, `max_ms`, `p50_all_ms`, `p95_all_ms`, `max_all_ms`, `discarded_calls`, `warm_ms`, `warm_since_connect_ms`, `response_sha256`, and `response_bytes`. Percentiles use nearest-rank indexing (`ceil(p/100 * n) - 1`).
