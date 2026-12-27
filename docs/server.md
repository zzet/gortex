# HTTP server, MCP 2026 transport, and Web UI

Gortex exposes three transports — stdio MCP (the default `gortex mcp`), a Unix-socket daemon, and an HTTP API. The HTTP layer is what IDE plugins, CI, the web UI, and remote agents talk to.

- [Server mode (`/v1/*` JSON API)](#server-mode-v1-json-api)
- [MCP 2026 Streamable HTTP transport (`/mcp`)](#mcp-2026-streamable-http-transport-mcp)
- [Web UI](#web-ui)

## Server mode (`/v1/*` JSON API)

The daemon exposes all MCP tools as an HTTP/JSON API under versioned `/v1/*` routes once you give it an HTTP address: the `--http-addr` flag, the `GORTEX_DAEMON_HTTP_ADDR` env var, or `daemon.http_addr` in the global config (`~/.gortex/config.yaml`, or `$XDG_CONFIG_HOME/gortex/config.yaml` when `XDG_CONFIG_HOME` is an absolute path), in that order of precedence. The address is read at startup. A daemon run by `gortex daemon install-service` starts without flags, so use the config key there. The daemon serves the repos you track, so add the repo first, then bring the HTTP surface up:

```bash
# Track the repo (or run from inside it — the cwd's repo auto-tracks), then start the HTTP backend
gortex track /path/to/repo
gortex daemon start --http-addr 127.0.0.1:7411

# On a loopback address the daemon creates its token in ~/.gortex/http-token
curl -H "Authorization: Bearer $(cat ~/.gortex/http-token)" http://127.0.0.1:7411/v1/health

# A non-loopback bind needs a token you configure
export GORTEX_DAEMON_HTTP_TOKEN="$(openssl rand -hex 32)"
gortex daemon start --http-addr 0.0.0.0:7411

# Or keep the address in config, e.g. for the install-service daemon:
#   ~/.gortex/config.yaml (or $XDG_CONFIG_HOME/gortex/config.yaml)
#   daemon:
#     http_addr: 127.0.0.1:7411

# Optional one-shot HTTP API alongside MCP stdio; first enable
# mcp.allow_embedded in the user-level config.
export GORTEX_SERVER_TOKEN="$(openssl rand -hex 32)"
gortex mcp --index /path/to/repo --server --port 8765
```

**Endpoints (all under `/v1/`):**

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/v1/health` | GET | Status, node/edge counts, uptime. Counts come from the store's maintained counters, so a health poll never scans the corpus. `status` is `ok`, or `degraded` with a `reasons` list (see **Health** below); the endpoint always answers 200 |
| `/v1/tools` | GET | List all available tools with descriptions |
| `/v1/tools/{name}` | POST | Invoke any MCP tool with JSON arguments. Accepts `?format=gcx` or top-level `"format"` in the body. Under the `core`/`defer` default surface, aliased `analyze` kinds (`processes`, `communities`, `contracts`, …) are routed through the facade to their legacy handlers without requiring `tools_search` promotion — the dashboard's `/v1/processes`, `/v1/communities`, and `/v1/contracts` endpoints rely on this. Non-aliased kinds dispatch as usual. |
| `/v1/stats` | GET | Graph statistics by kind and language, plus `server_id` + `started_at` |
| `/v1/graph` | GET | Full brief-graph dump (nodes + edges + stats); accepts `?project=` and/or `?repo=` for scoping. The dump is built in memory, so it is limited to 200,000 nodes and 1,000,000 edges, scoped or not: a larger selection returns 413 with a pointer to `/v1/graph/constellation` and `/v1/graph/3d`. One dump runs at a time; a concurrent request returns 503. Scoped dumps report zero `stats` (derive counts from the arrays) |
| `/v1/graph/constellation` | GET | Bounded graph preview with precomputed positions and indexed edges |
| `/v1/events` | GET | SSE stream of graph-change events (the daemon watches tracked repos by default) |
| `/v1/repos` | GET | Per-repository node, edge and kind counts. Served from a shared snapshot reused for 5 s; `snapshot_age_ms` reports its age (0 when collected for this request). Returns 503 when the collection cannot complete for this request |
| `/v1/dashboard` | GET | Dashboard bundle: totals, kinds, languages, repositories, recent activity, caveats and processes. The whole-corpus stats (reused for 30 s) and the repository table (5 s) come from shared snapshots, so concurrent and polled requests trigger one collection; `stats.snapshot_age_ms` is the age of the older of the two. Returns 503 when either snapshot cannot be collected for this request |

**Auth & binding.** Protected `/mcp` and `/v1/*` requests require `Authorization: Bearer <token>` on every bind, including loopback. Set `GORTEX_DAEMON_HTTP_TOKEN` or pass `--http-auth-token <token>`; the flag wins. With neither, a loopback daemon uses the token in `~/.gortex/http-token` (`$XDG_CONFIG_HOME/gortex/http-token` when that is set), which it creates on first use, readable only by you. This also covers a daemon run by `gortex daemon install-service`. `gortex daemon status` shows the path; delete the file and restart the daemon for a new token. If the file is refused, protected routes answer 401, and `gortex daemon status` and the daemon log say why. `GET` and `HEAD /healthz` need no token. A non-loopback bind without a configured token is rejected at startup. See [The HTTP token](../SECURITY.md#the-http-token) for its limits. Configured CORS preflight responses remain available to allowed origins.

**Health.** `/v1/health` and `/healthz` report the same health, and `gortex daemon status` shows it on a `health:` line.

| Reason | When | `/healthz` |
|--------|------|------------|
| `repo_failed` | A configured repository's load ended without an index (for example a first index that hit a disk error). `daemon status` lists it as `FAILED` with the reason | 503 once held for 30 s |
| `disk_low` | Free space on the store's volume is below the larger of 1 GiB and 5% of the volume. It clears only once free space is back above that threshold plus the larger of 512 MiB and 1% | 503 once held for 30 s |
| `repo_prefix_collision` | A configured repository was skipped because another root owns its prefix | stays 200 |
| `recovery_stopped` | Automatic recovery of an interrupted index stopped; queries over that repository may be incomplete until it is indexed again | stays 200 |
| `watcher_poller_fallback` | A repository's native file watcher could not start in time, or the system ran out of file watches. The daemon looks for changes by polling and keeps trying to start the watcher; the reason goes away once that works. Polling on a slow mount is permanent and not reported here | stays 200 |

`/v1/health` answers 200 even when degraded: federation peers treat any other status as an unreachable remote. `/healthz` answers 200 with its usual body until a terminal reason has held for 30 s, then 503 with `{"status":"unavailable","reasons":[{"code":"disk_low"}],…}`. Because `/healthz` needs no token, its 503 body carries reason codes only. Use `/v1/health` or `daemon status` for the repository and the message.

**Supervisors and liveness probes.** A supervisor that restarts the daemon on a failing `/healthz` (a container `HEALTHCHECK` with a restart policy, a Kubernetes liveness probe, a platform health check) restarts it while the disk stays low or a repository keeps failing to load. A restart does not free disk, and it re-runs the index that filled it. Prefer `/healthz` as a readiness or alerting signal, or give the volume the headroom below before relying on it for restarts.

**Disk headroom for a first index.** A cold first index into an empty store needs more free space than the store it leaves: the write-ahead log grows during the bulk load and is checkpointed away afterwards. In a representative cold first index of one Go repository with an empty store and production checkpoint and reclaim settings, the database plus WAL reached a sampled peak of 4.390 GB, **1.275×** the 3.444 GB database measured after graceful shutdown. The run covered 3,338 admitted files (38.2 MB of source), reached query readiness and full enrichment, and left zero residual WAL. Peaks vary by repository and workload. v0.64.12 could need far more: in one reported cold index (#1820), a 2.5 GB store peaked at about 19 GB of store plus WAL. The log is now moved into the database while a repository loads. In two cold indexes of 3,181 files, it peaked at 0.6 and 0.8 GiB, compared with 6.9 and 10.8 GiB before that change. Loading several repositories at once, or a long-running reader, can still make it grow further.

A new repository index is refused before it starts with `track_store_space` when the forecast exceeds the available space. The forecast uses 64 bytes of final store per admitted source byte and a 1 GiB reserve. A volume that passes this check can still run short at the peak, so leave room beyond it. The forecast is a preflight only: a disk-full error during the index is still reported as itself, and low disk shows on the health surfaces.

**HTTP sessions are agent sessions.** Every `/mcp` and `/v1/tools` call is confined like an MCP agent, with or without an `X-Gortex-Cwd` header: caller-named paths must resolve inside a tracked repository, Git metadata and agent / editor configuration are not writable, and `track_repository` refuses `force` and non-repository roots. Out-of-repository writes (`gortex export --out`, generated docs) and force-tracking a broad root need the `gortex` CLI, which declares the operator role on its daemon connection. See [SECURITY.md](../SECURITY.md#how-a-session-is-classified).

`POST /v1/tools/{name}` refuses an explicit cwd outside every tracked repository with HTTP 400 and a `StructuredError` body containing `error_code`, `message`, and recovery `data`. A configured repository that is still loading instead returns its typed, retriable HTTP 503 loading response; bootstrap calls that can track the cwd remain available.

**Browser access.** Loopback is reachable by web pages. Both `/mcp` and `/v1`, including preflights, reject every browser Origin by default. To permit a trusted web UI, set both `--http-allowed-origin https://ui.example` (authorization to call the API) and `--cors-origin https://ui.example` (CORS response headers). Origin checks still apply when a valid token is supplied. CORS defaults to disabled; an explicit `--cors-origin '*'` does not bypass the Origin allowlist. Requests without an Origin header, such as ordinary CLI clients, retain their existing access and token checks. A request with no Origin but `Sec-Fetch-Site: cross-site` or `same-site` (a browser loading the URL as an `<img>`, `<script>` or iframe from another site) is refused; the one exception is a top-level navigation (`GET` with `Sec-Fetch-Mode: navigate` and `Sec-Fetch-Dest: document`), e.g. following a link or a script-driven redirect, whose response the page that started it cannot read. A `?cwd=` query on such a cross-site request is ignored; the `X-Gortex-Cwd` header is not. Every response carries `X-Content-Type-Options: nosniff` and `Cross-Origin-Resource-Policy: same-origin`. A `*` or `null` entry in `--http-allowed-origin` names no single site, so it is ignored with a startup warning.

**Host check (DNS rebinding).** With no daemon token configured, the listener accepts loopback Host names and addresses, including `localhost.`, and requests with no Host (used by HTTP/1.0 health checks). Other Host names return 403. Use the repeatable `--http-allowed-host <name>` to allow a liveness probe through another Host name. The older spelling is `--conversation-host`. The Host allowlist does not grant access to protected routes. With a token configured, clients may reach the listener by its own name, such as a Docker Desktop, devcontainer, or VM hostname, and must authenticate to use protected routes. The same Host check and `--http-allowed-host` flag apply to `gortex eval-server`.

A loopback bind is reachable from a container only where the runtime forwards host loopback. Otherwise bind the appropriate interface. Configure a token in both cases: protected routes always require it.

The embedded `gortex mcp --server` REST listener follows the same deny-by-default browser policy. Its `--cors-origin https://ui.example` flag both permits that specific origin and enables its CORS response headers; `'*'` does not grant browser access. Set `GORTEX_SERVER_TOKEN` or pass `--auth-token` to start the listener. All API requests, including `/v1/health`, require the configured bearer token. A `--cors-origin null` is ignored with a warning. Prefer the environment variables to the token flags: a flag value is visible to other local users in the process list. Authorizing a web origin grants that site's scripts access to the tool API with the server's filesystem privileges; name only a site you trust.

**Scoping the graph.** The daemon serves every tracked repo from one shared index, so the HTTP surface spans all of them. Add or remove repos from the served set with `gortex track <path>` / `gortex untrack <path>`; query-time `?project=` / `?repo=` parameters (see the `/v1/graph` row above) narrow a request to a single workspace or repo without restarting the daemon.

**Constellation preview.** `/v1/graph/constellation` returns up to 1,600 nodes and 3,000 edges, ranked by corpus degree. Repeat `repo` and `kind` to narrow the selection; `project` expands into its configured repositories; repeat `exclude_repo` to drop repositories from an otherwise unscoped preview (or subtract them from a `repo`/`project` selection). File nodes are excluded unless explicitly selected. A request may carry up to 256 `repo` and 256 `exclude_repo` values, 64 `kind` values, 255 bytes per value and 16 KB of query string; past that it returns 400. On SQLite the selection is ranked in the store, so a filtered preview reads only the selected scope. Each node includes its original symbol ID, location and degree; divide its integer `x` and `y` by 1,000 for display coordinates. Edges are `[source_index, target_index, flags]` triples; indices refer to the response's node array. Bit 0 marks a cross-repository edge and bit 1 marks a call. `total_nodes` and `total_edges` count the corpus before display filters. On SQLite `total_nodes` and `total_edges` come from the store's maintained counters (falling back to exact counts in the preview snapshot), and both `total_edges` and node `degree` (used for ranking) count every stored edge incident on a node, including edges whose opposite endpoint has no node row (unresolved or external targets), so the ranking stays on covering endpoint indexes instead of probing `nodes` per edge; the in-memory backend counts only edges with both endpoints. Use the original node IDs for source and caller queries.

**Preview caching.** Constellation and 3D responses are cached per filter set. While the store has not changed since a response was built it answers as fresh, with an `ETag` (and 304 to a matching `If-None-Match`). Once the store changes, the cached response keeps answering, marked `X-Gortex-Snapshot-Stale: true`, `Age` (seconds since build), and `Cache-Control: no-store` and never 304, until it is 60 seconds old; the next request after that rebuilds it. Only one preview builds at a time: a request that arrives during a build gets the cached response marked stale, or 503 with `Retry-After` when there is none yet. On SQLite a running preview yields to WAL reclaim so long unscoped scans cannot pin the log during edit bursts: if the store cancels a build while the request is live, the handler returns the last cached preview marked stale with `Age` and `X-Gortex-Snapshot-Hint` suggesting `repo` or `kind` filters, or 503 with `Retry-After` when none exists (never 500).

**3D previews.** `GET /v1/graph/3d` returns Galaxies, Strata and City in one response. It accepts the same filters and reports the same corpus totals as Constellation. The scenes share a `nodes` table with symbol IDs, locations and full-corpus degree. Each scene contains `groups` by repository prefix and `edges` as `[source_index, target_index, flags]` triples referring to that table. Bit 0 marks a cross-repository edge and bit 1 marks a call. Strata includes only cross-repository links; City's bridges are cross-repository calls.

Each group has an `origin` triple and `points` of the form `[node_index, x, y, z, hot]`. Divide coordinates by 1,000 for display. In City, `y` is building height. `hot` is the scene's degree highlight (0 or 1). Groups omit nodes without a repository prefix. Repositories are ordered by prefix; symbols within each repository are ranked by full-corpus degree. The limits are 16 repositories × 80 symbols and 500 links in Galaxies, 8 × 60 and 400 in Strata, and 12 × 30 and 80 in City. Filter by repository to see one outside the default limits.

Both endpoints share a bounded cache keyed by preview type, scope and graph revision. Fresh previews are privately revalidated using ETags. If another build is running, a previous complete snapshot for that scope can be returned with `X-Gortex-Snapshot-Stale: true` and `Cache-Control: no-store`; if none exists, the server returns `503` so the client can retry. The full `/v1/graph` response is unchanged.

**Multi-server roster.** When the daemon is running, it can route MCP traffic across multiple Gortex servers — a local Unix socket for the repos on this machine, plus one or more remote HTTPS servers for shared / cloud indexes. The roster lives at `~/.gortex/servers.toml`; manage it with `gortex daemon server list / add / remove`. Auth tokens can be embedded directly (`--auth-token`) or pulled from an env var the daemon reads at request time (`--auth-token-env`, preferred). Restart the daemon to pick up roster changes.

## MCP 2026 Streamable HTTP transport (`/mcp`)

`gortex daemon start --http-addr <addr>` exposes the **MCP 2026 Streamable HTTP transport** — the wire format the June 2026 MCP release locks in — on the same TCP address as the `/v1/*` JSON API.

| Verb | Path | Behaviour |
|------|------|-----------|
| `POST` | `/mcp` | Accepts one or more JSON-RPC frames. Requests receive a correlated response or response array; notification-only input returns 202 with an empty body. Unknown sessions return 404 before dispatch. |
| `GET` | `/mcp` | Opens an SSE stream the server uses to push server-initiated notifications (progress, sampling) onto the bound session. |
| `DELETE` | `/mcp` | Terminates a session. Idempotent — returns 204 even when the id is unknown. |
| `OPTIONS` | `/mcp` | CORS preflight; advertises the allowed methods. |

**Session lifecycle and request handling.** POST requests may carry `Mcp-Session-Id`; the transport replays matching state out of a `streamable.SessionStore` (the default in-memory `MemoryStore` is TTL-evicted; swap for a Redis-backed adapter to share state across replicas behind a load balancer). A standalone, non-batched `initialize` begins without an id, mints a fresh one, and returns it on the response header. An unknown or expired id on POST requests, including `initialize`, is rejected before dispatch with HTTP 404 and no `Mcp-Session-Id` response header. JSON-RPC requests receive a correlated `-32001 session not found` body; responses and notifications do not receive JSON-RPC replies. Clients may then reinitialize without an id and retry the rejected request once. Idle sessions are evicted after a TTL (default 30 m, `GORTEX_MCP_SESSION_IDLE_TTL` to tune, a negative value disables expiry); any request on the session resets the clock, so a client issuing calls at least that frequently never expires. The horizon is advertised in whole seconds on every POST response as `Mcp-Session-Idle-Ttl` and inside the initialize result's `_meta` under `gortex/session_idle_ttl_seconds`, so clients can schedule keep-alives (for example a `tools/list` at half the TTL) instead of discovering expiry through the 404. The `Mcp-Protocol-Version` header is echoed when provided; absent, the transport advertises its default. `tools/call` frames flow through the same multi-server router that serves `/v1/tools/<name>`, so workspace scoping carries over unchanged.

**Daemon enablement.** `gortex daemon start --http-addr 127.0.0.1:7411` brings up authenticated HTTP alongside the Unix-socket dispatcher. Once `--http-addr` is set, the daemon mounts `/mcp` alongside the `/v1/*` surface on the same address — no extra flag needed.

## Web UI

The web UI lives in its own repo at [`gortexhq/web`](https://github.com/gortexhq/web) so it can be deployed independently of the backend (Vercel / a static host / your own Next.js deployment). It's a standalone Next.js 15 app that talks to the daemon's HTTP surface over `/v1/*`:

```bash
# 1) Track the repo and start the authenticated HTTP backend
gortex track /path/to/repo
export GORTEX_DAEMON_HTTP_TOKEN="$(openssl rand -hex 32)"
gortex daemon start --http-addr 127.0.0.1:7411 \
  --http-allowed-origin http://localhost:3000 --cors-origin http://localhost:3000

# 2) Clone and run the UI in another terminal
git clone https://github.com/gortexhq/web.git gortex-web && cd gortex-web
echo 'NEXT_PUBLIC_GORTEX_URL=http://127.0.0.1:7411' > .env.local
echo 'NEXT_PUBLIC_GORTEX_TOKEN=<the daemon token>' >> .env.local
npm install && npm run dev
# Open http://localhost:3000. The token is readable in the page's code, so
# serve the UI only to people who may use the daemon.
```

| Page | Features |
|------|----------|
| **Dashboard** | Health, stats, language pie chart, node kind bar chart |
| **Graph Explorer** | Sigma.js 2D + five react-three-fiber 3D modes (City / Strata / Galaxies / Constellation / Graph3D), node filters, selection, detail panel |
| **Search** | Semantic + BM25 search via `/v1/*`, results grouped by kind |
| **Symbol Detail** | Source code, signature, callers/callees/usages/deps tabs |
| **Communities** | Community cards with cohesion bars, expandable members |
| **Processes** | Collapsible call-tree steps, product vs test process split |
| **Analysis** | Dead code, hotspots, cycles, index health — 4 tabs |
| **Contracts** | API contracts (HTTP, gRPC, GraphQL, topics, WebSocket, env vars) with provider/consumer matching, request/response type tracing, `yours / tests / deps / all` scope filter |
| **Services** | Service-level graph visualization with per-repo stats |
| **AI Chat** | LLM-powered chat with code context (placeholder) |
