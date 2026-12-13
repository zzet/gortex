# Upgrading to v0.64.14

## A bare-root graph moves to its HEAD worktree

A store whose graph was published under a configured bare repository root
moves that graph to the worktree on Git's symbolic HEAD branch at the first
startup or reload. See the [CLI reference](cli.md) for the checks the transfer
makes.

Take a consistent backup of the store and its matching configuration before
upgrading. The catalog records the transfer in a newer format, and older
binaries refuse it, including when rebuild is enabled. To downgrade, restore a
compatible backup before starting the older binary.

A transfer preserves the graph ID and primary role. Existing readers retain
their pinned data. New reads of the affected graph wait for recovery or report
the reason they cannot proceed. Startup and reload resume an interrupted
transfer after checking that the same checkout and configuration still exist.

## Source edits acknowledge locally by default

The daemon's default `edit.ack` mode changes from `full` to `local`. An edit
now returns once it is committed to disk, the edited file's own view is exact
when available and the watcher has admitted the change, instead of waiting for
the whole admitted patch. A later edit can replace that view first, in which
case the response reports `readback_exact:false`. Edits that used to hit the
three-second publication budget, such as a change to a large, widely used file,
now return in a few hundred milliseconds. The response's `ack_mode` field
reports `local`.

Agents that read cross-file relations (callers, usages, impact, rename plans)
immediately after an edit may see them a few seconds stale. On large files under
heavy load the lag can be much longer: in our measurement, relations for an edit
to a large, widely used Go file took 4–16 s to catch up, and `full` mode did
not shorten that lag; it replied after its three-second cap with relations still
pending. Agents that need fresh
relations immediately should send `require_fresh:true`,
`freshness_scope:"relations"` and an absolute `wait_deadline` with the call; see
[Source mutation acknowledgement policy](mcp.md#source-mutation-acknowledgement-policy).
To restore the previous behaviour for every edit, set this in the daemon's
configuration and restart it:

```yaml
edit:
  ack: full
```

An explicit `edit.ack: local` or `edit.ack: full` keeps working as before, and
any other value is still rejected at startup.

## Symbol edits no longer report a pending symbol as missing

v0.64.13 fixed `edit_symbol` and `move_symbol` for a target that an earlier
edit of the same file had written but not yet published. The other tools that
take a symbol still answered `symbol not found`. Now `batch_edit`'s
`edit_symbol` op applies the edit, and `rename_symbol`, `safe_delete_symbol`
and `inline_symbol` return the retriable `symbol_edit_pending` error and write
nothing. A call that is cancelled while it waits for the file says so instead
of reporting the symbol as missing. See
[Symbol refactors versus whole-file lifecycle](mcp.md#symbol-refactors-versus-whole-file-lifecycle).

## Interrupted re-indexes recover on the next start

The store now records when a whole-repository re-index starts, and the
passes a startup defers until all repositories are loaded (resolve, the
contract pass and semantic enrichment). If the daemon is killed before that
work finishes, the next start sees the record and finishes the work before it
serves the repository as current. Previously, the change census could
take a repository that was half re-indexed, or that was missing passes, as
fresh. See [Warm restarts](architecture.md) for the recovery routes.

The schema step is one-way: an older binary refuses the upgraded store. To
downgrade, restore a backup taken before the upgrade.

The first start of this version gives a repository a full re-track if an
older binary was killed while re-indexing it through the path that deletes
the freshness row first. The new start reads the missing row as an
interrupted re-index. Nothing needs to be done. An older binary killed while
it re-indexed a repository on request (`index_repository`), which keeps the
freshness row until it finishes, leaves nothing this version can detect; run
`index_repository` on that repository again.

Automatic recovery is limited to three unfinished attempts per repository.
After that, the daemon stops retrying, logs `automatic recovery stopped`, and
reports the repository as `recovery stopped` in `gortex daemon status`,
`gortex repos` and `index_health`. Until then the repository is served as the
store holds it, so queries may be incomplete. Run `index_repository` on it once
the cause (for example, memory pressure) is dealt with.

## A source read of a symbol a pending edit removed returns a typed error

Between an edit's ACK and its graph publication, a source read
(`get_symbol_source`, or `read` with `operation:"source"`) of a declaration the
edit removed used to return recoverable guidance marked as an error, with
`condition`, `recoverable` and top-level `suggested_tools` keys and a message
that did not name the id. It now returns a typed error:
`error_code: symbol_not_found`, `message: symbol not found: <id>`, and `data`
with `id`, `reason: removed by pending edit`, `suggested_tools` and, when
there are candidates, `did_you_mean`. `isError` is unchanged. A client that
matched `condition` on this reply must read `error_code` instead, and a client
that reads only the first line of a not-found reply should first check whether
the text is a JSON object and read its `message`. After the edit is published,
the same read returns the plain `symbol not found: <id>` reply, as before.
`get_symbol` is unchanged. In the CLI, `gortex node` and `gortex call` start
the error message with the line `symbol not found: <id>` and put the JSON body
after it. See
[Reading a symbol that a pending edit removed](mcp.md#reading-a-symbol-that-a-pending-edit-removed).
