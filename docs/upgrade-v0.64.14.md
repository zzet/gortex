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
