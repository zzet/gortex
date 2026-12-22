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

## One-time rebuild of worktree views

Committed and worktree views now include the files of initialized submodules.
Their stored layers are keyed on that, so on the first start after the upgrade
every dedicated base, commit layer and working-tree layer is rebuilt once, also
in repositories without submodules.
