# Upgrading to v0.64.15

## Retained cache byte limits

The daemon now budgets the estimated SQLite cost of indexed nodes and edges
instead of the size of the source files. The defaults change with the unit:

| Setting | Previous default (source bytes) | New default (indexed bytes) |
| --- | ---: | ---: |
| `GORTEX_RETAINED_LAYERS_MAX_BYTES` | 256 MiB | 2 GiB shared across all checkouts |
| `views.max_bytes_per_graph` | 5 GiB | 24 GiB per graph |

**Review any byte limits you set yourself.** Their numbers and scope do not
change automatically. The same value can now keep fewer layers, so switching
back to a branch or selecting a ref again may require a rebuild. In one
sample, 12 ref views covered 102 MB of source but accounted for about 5.96 GB
of SQLite records and indexes (about 58 times as much). This is not a fixed
conversion factor. Remove an override to use the new default, or size it for
the indexed working set you want to keep.

The checkout target applies only to unrouted retained layers. Several
checkouts sharing one physical generation pay for it once. Layers that just
left a route can share up to 25% extra for 60 seconds. The count caps remain
8 across checkouts and 32 ref-view generations per graph. If row counts are
unavailable, only count and age limits apply; there is no source-size fallback.
See [retention settings](configuration.md#views) for details.

## HTTP requests need a token

This affects you only if you use the daemon's HTTP address (`--http-addr`,
`GORTEX_DAEMON_HTTP_ADDR` or `daemon.http_addr`). Editors that start
`gortex mcp` need no change.

`/mcp` and `/v1/*` now require `Authorization: Bearer <token>` on
`127.0.0.1` too. Requests without it get a 401.

- If you set no token, the daemon creates one in `~/.gortex/http-token`,
  also when it runs as an installed service. Send its content from your
  client. `gortex daemon status` shows the path, or why the file was refused.
- Set `GORTEX_DAEMON_HTTP_TOKEN` yourself in a container that starts with a
  fresh home directory, and where the config directory does not keep private
  file modes or gets them changed at a later mount. The installed service does
  not see that variable; [The HTTP token](../SECURITY.md#the-http-token) says
  what to do there.
- If you already set `GORTEX_DAEMON_HTTP_TOKEN` or `--http-auth-token` and
  send it, nothing changes.
- The web UI needs the token as `NEXT_PUBLIC_GORTEX_TOKEN`. Its live updates
  do not work with a token yet; reload the page instead.
- A remote registered without a token needs `--auth-token-env`, also when you
  reach it through a tunnel.
- `gortex mcp --server` needs `--auth-token` or `GORTEX_SERVER_TOKEN`.
- `GET /healthz` stays open; `/v1/health` needs the token.

See [The HTTP token](../SECURITY.md#the-http-token) for its limits.

## The `uberllm` gateway preset is removed

UberLLM is now MartLLM. Existing keys work with the new address.

- To switch, set `llm.provider: martllm` and export `MARTLLM_API_KEY`, with
  the same key value.
- To keep the old name and env var, register it once as a custom provider
  based on the new preset:

  ```bash
  gortex provider add uberllm --preset martllm --api-key-env UBERLLM_API_KEY
  ```

  After that, `llm.provider: uberllm` keeps working. `--api-key-env`
  overrides the preset's `MARTLLM_API_KEY`, like every other flag given with
  `--preset`.

A config that still says `llm.provider: uberllm` without that custom
provider gets an error that names `martllm` and this guide.
