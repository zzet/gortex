# Upgrading to v0.64.16

v0.64.16 repairs security and stability faults in v0.64.15. It changes nothing
else, and we recommend it to everyone.

- **Coming from v0.64.15:** install it and restart the daemon. The store keeps its
  format. Only `.properties`, D and VHDL files are read once more, because v0.64.15
  could mix up or give up such files when it read several at the same time. All
  other files stay as they are. You can go back to v0.64.15 at any time.
- **Coming from an older version:** read [Upgrading to v0.64.15](upgrade-v0.64.15.md)
  first. That step rewrites the store and reads most files again.

## Files that stopped the daemon

Some files could end the daemon or keep it busy without an end, among them ordinary
VHDL projects, large collections of `.properties` files and half-typed templates.
This is repaired in 17 languages. For everything else there are new limits:

| A file whose code | is recorded as |
|---|---|
| is nested more than 5,000 levels deep | failed: `source is nested too deeply` |
| makes the parser stand still | failed: `parse makes no progress` |

The next file is indexed as usual. The deepest of 66,000 files from real projects
has 146 levels, so ordinary code is far from the limit. The tool `index_health` lists
files that failed.

In a chain of calls such as `a.b().c()`, the type of the receiver is followed for the
first 100 calls.

## Secrets in parts of files

Gortex withholds private keys, tokens and passwords when it serves a file. If a tool
served only a part of the file, some of them could remain visible. Now every tool
looks at the whole file before it cuts lines out.

- `read_file` refuses a part of a file over 8 MiB that may hold a private key.
- Kubernetes Secrets are also recognised as JSON, inside a list, and with quotes or
  comments after the kind.
