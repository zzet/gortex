# Upgrading to v0.64.15

This guide covers the step from v0.64.14. The most important points:

- **Free disk space and time.** The store is rewritten in place in a new
  layout. Have 1.6 times the size of the store plus 1 GB free. That is enough for
  the upgrade and an automatic backup. If there is less, the daemon can skip the
  backup. Without one, 60% of the size plus 1 GB is enough. Until the store is
  rewritten and the files of a project have been read again, the daemon answers no
  questions about its code.
- **The first start takes longer.** Most code files are read again: those of 31
  languages. Some Go links come back only after a full compiler check, which
  Gortex runs by itself.
- **Missing Go links come back.** The upgrade to v0.64.14 dropped most of the
  links that only the compiler check finds. The first start restores them.
- **One-way.** v0.64.14 cannot open the upgraded store. Keep the backup if you
  might go back.
- **Views of worktrees and branches are rebuilt once**, the next time they are
  used.
- **Commit or stash your changes in the main checkout before the first start** if
  you work with linked worktrees. Otherwise all files of the repository are read
  once more. In a large repository, that writes much more to the disk and can
  take longer.
- **To see when everything is done**, run `gortex daemon status`. Until it says
  `ready`, answers can be incomplete, and they say so.
- **Read these sections if they concern you:** the daemon's
  [HTTP address](#http-requests-need-a-token), which now needs a token,
  [configuration files](#agents-can-no-longer-write-some-more-configuration-files)
  that an agent maintains for you through Gortex,
  [byte limits for views](#retained-cache-byte-limits) that you set yourself, the
  [`uberllm` preset](#the-uberllm-gateway-preset-is-removed), the
  [ranking model](#the-ranking-model-is-downloaded-only-if-you-ask-for-it), a
  supervisor that reads [`/healthz`](#health-checks-and-low-disk-space), a
  [service that starts another Gortex binary](#a-background-service-that-starts-another-gortex-binary),
  the [Claude Code plugin](#claude-code-plugin-and-stop-hook),
  [OpenCode 2](#opencode-2-needs-gortex-install-again),
  [Zed on macOS](#zed-on-macos-needs-gortex-install-again), and [programs that read tool answers](#tool-responses-that-clients-may-parse-differently).
  Otherwise, nothing else needs to be done.

## HTTP requests need a token

This affects you only if you use the daemon's HTTP address (`--http-addr`,
`GORTEX_DAEMON_HTTP_ADDR` or `daemon.http_addr`). Editors that start
`gortex mcp` need no change.

**`/mcp` and `/v1/*` now require `Authorization: Bearer <token>` on `127.0.0.1`
too.** Requests without it get a 401. Until now, a token was needed there only if
you had set one.

- **If you set no token,** the daemon creates one in `~/.gortex/http-token`, also
  when it runs as an installed service. If `XDG_CONFIG_HOME` is set, the file and
  Gortex's settings are in `$XDG_CONFIG_HOME/gortex` instead. Send its content
  from your client, for example like this:

  ```sh
  curl -H "Authorization: Bearer $(cat ~/.gortex/http-token)" \
    http://127.0.0.1:7411/v1/health
  ```

  `gortex daemon status` shows the path, or why the file was refused.
- **If you already set `GORTEX_DAEMON_HTTP_TOKEN` or `--http-auth-token`** and
  send it, nothing changes.
- **A container that reaches the daemon as `host.docker.internal` or
  `gateway.docker.internal`** has to send the token too. v0.64.14 answered these
  names without one. With the token, no other setting is needed. Only
  `gortex eval-server`, which still runs without a token, needs
  `--http-allowed-host host.docker.internal` for this.
- **Set `GORTEX_DAEMON_HTTP_TOKEN` yourself** in a container that starts with a
  fresh home directory, and where the config directory does not keep private file
  modes or gets them changed at a later mount. The installed service does not see
  that variable; [The HTTP token](../SECURITY.md#the-http-token) says what to do
  there.
- **The web UI** needs the token as `NEXT_PUBLIC_GORTEX_TOKEN`. **Its live updates
  do not work with a token yet**, so reload the page to see changes. The token can
  be read in the page's code, so serve the UI only to people who may use the
  daemon.
- **A remote** that you registered without a token needs `--auth-token-env`, also
  if you reach it through a tunnel.
- **`gortex mcp --server`** needs `--auth-token` or `GORTEX_SERVER_TOKEN` if it
  runs without a daemon (`mcp.allow_embedded: true`). With a daemon, it still
  ignores `--server`.
- **Health checks:** `GET /healthz` stays open. `/v1/health` needs the token.

See [The HTTP token](../SECURITY.md#the-http-token) for its limits.

## Agents can no longer write some more configuration files

Agent sessions can no longer change the project configuration of Continue, Kilo
Code, Kimi Code, Oh My Pi (including a plain `mcp.json`) and Pi, nor the hook
files of Cline and Codex, at the root of a repository or package. The Yarn and
pnpm SDK folders from which the TypeScript language server loads its engine are
closed to them too. These files can start programs or add tools.

This affects you only if an agent maintains such files for you through Gortex.
Make these changes yourself. [SECURITY.md](../SECURITY.md#file-system-access) has
the full list.

## The store schema moves from version 50 to 54

The first start of this version upgrades the store in place. Two small steps add
an index and a table for contract data, and all symbols and links are rewritten
in a new layout, in which links take much less room (#2655, #2802). The stored
analysis is kept, so nothing is indexed again because of the schema.

**Until this is done, the daemon answers no questions about your code.** An
agent's calls do not wait for it. They are refused with the advice to try again.
After the rewrite, the files of each project are read again, see
[below](#most-languages-are-read-again-once). When that is done for a
project, the same session gets its answers about it.

`gortex daemon start --detach` comes back as soon as the upgrade has begun, while
it still runs.
`gortex daemon stop` stops it, and the next start continues it. How long it takes
depends on the size of the store and on the disk. If the store is very large and
you do not work with linked worktrees, a
[fresh index](#a-fresh-index-instead-of-an-upgrade) can be the better way.

The backup and the rewrite together took, in one run each:

| Store | Time | Computer |
| --- | ---: | --- |
| 0.4 GB, three small projects, 3,028 files | 10 seconds | Linux, 4 processors |
| 4.0 GB, source of VS Code, 7,075 files | 2 minutes | Linux, 4 processors |
| 6.7 GB, source of Gortex, 6,676 files | 3 minutes | Mac, 18 processor cores |
| 8.0 GB, a large Go and a Python project, 4,499 files | 3 minutes | Mac, 18 processor cores |

That is 20 to 30 seconds per GB.

To see how far it is, run `gortex daemon status`. It ends with exit code 1 and
says, for example:

```text
Error: status rejected: repo_loading the store is being upgraded and the daemon
answers when it is done: migrating schema v54 (store each edge text once):
checking nodes, 7440 of 54922 rows, 8%
```

The daemon log shows the percentage every 10 seconds, in lines with
`daemon: schema migration progress`. The last line is
`daemon: schema migration complete` with `"version":54`. An agent's call is
refused with this error:

```json
{"code": -32000, "message": "store schema is opening or migrating",
 "data": {"error_code": "repo_loading", "retryable": true,
          "phase": "migrating", "percent": 8, "path": "<repository>"}}
```

**The upgrade can start without you.** `gortex upgrade` restarts a running
daemon. If you install the new version in another way, for example with a package
manager, the next agent session does it. Both start the upgrade of the store. To
choose the time yourself, run `gortex daemon stop` before you install the new
version: no agent starts a daemon that you stopped. The upgrade then begins with
`gortex daemon start --detach`.

If the daemon is still reading many changed files, for example after a large
branch switch, stopping v0.64.14 can take up to two and a half minutes and then
ends it by force (#2969). The store stays intact. The next start reads the files
again that were not finished, or the whole project if there are many. So it is
faster to wait a few minutes after such a change before you stop the daemon.
v0.64.15 stops after the file that it is reading.

The upgrade affects everyone. Make sure there is enough free disk space, and
keep the backup if you might go back.

### Free disk space

Before it changes anything, the daemon estimates the space the upgrade needs:
about 60% of the data in the store plus 64 MiB, or less if the file has unused
pages. For a 10 GB store that is about 6 GB. If the volume has less, the
daemon does not start, leaves the store as it is and says what is missing:

```text
not enough free disk space to upgrade the sqlite store schema: upgrading
<store> from v50 to v54 needs <bytes> bytes (… MiB) free, <bytes> bytes
(… MiB) available; the store was not modified — free disk space on that volume
or move the store to a larger one, then start again
```

Free space on that volume and start the daemon again, or begin with a
[fresh index](#a-fresh-index-instead-of-an-upgrade).

For a backup, it needs the size of the store and its write-ahead log on top. If
the volume has less than that, the upgrade runs without a backup.

After the rewrite, files are read again, and the write-ahead log grows. The
daemon's estimate does not cover this. With the 6.7 GB store, the upgrade used up
to 1.6 GB, and 8.3 GB with the backup. With the 8.0 GB store, it was 9.8 GB with
the backup. A small store needs more in proportion: up to 0.3 GB for a store of
0.4 GB. So leave 1 GB more than the daemon asks for.

### The backup

If the volume also has room for a copy of the store, the daemon first writes
one next to it: `store.sqlite.v50.backup`, by default in `~/.gortex/store/`, or
in `$XDG_DATA_HOME/gortex/store/` if that variable is set. It takes about as much
disk space as the store itself.

- Without enough room, the upgrade still runs, but without a backup. To see
  whether you have one, look for this file, or read the daemon log. It says
  `backed up the store before its schema upgrade`, or
  `upgrading the store schema without a backup` and why.
- An existing `v50` backup is kept and never replaced.
- A daemon start removes backups older than 14 days, but none while the upgrade
  is not finished. To remove one sooner:

  ```sh
  gortex store cleanup-backup
  ```

  If you start the daemon with `--backend-path`, add the same option here.

The backup holds the graph store only. The schema upgrade does not change your
configuration, notes or memories. If they seem to be missing, see
[below](#if-your-notes-and-memories-seem-to-be-missing).

### Going back to v0.64.14

v0.64.14 refuses the store (`stored v54, supported v50`) as soon as the rewrite
has begun, even if it is not finished, and leaves it unchanged. If you start it
with `--detach`, it only names the log file; the reason is in there. Restore the
backup before you start the older version. With `--backend-path`, use the
directory of that path instead of `~/.gortex/store`:

```sh
gortex daemon stop
rm -f ~/.gortex/store/store.sqlite
rm -f ~/.gortex/store/store.sqlite-wal ~/.gortex/store/store.sqlite-shm
mv ~/.gortex/store/store.sqlite.v50.backup ~/.gortex/store/store.sqlite
```

Then install v0.64.14 again. Start it in the folder where you started the daemon
before, so that it [finds your notes](#if-your-notes-and-memories-seem-to-be-missing):

```sh
gortex daemon start --detach
```

Without a backup, delete the three files and let v0.64.14 build a new index.

### An interrupted upgrade

The rewrite works in many small steps. If the daemon is stopped or crashes, the
store stays intact, and the next start continues with the next step. The same is
true if the volume fills up in the meantime. The daemon then stops with this
text:

```text
not enough free disk space to upgrade the sqlite store schema: the disk filled
while upgrading <store> from v50 to v54, <bytes> bytes (… MiB) available; the
store is intact and the upgrade continues from where it stopped — free disk
space on that volume, then start again
```

You find it in the daemon log. `gortex daemon start --detach` has already come
back by then, so it does not show it.

The log is often on the same disk. If a start only says that the `daemon exited
during startup` and the log names no reason, check the free space first. After
you free some, the next start continues the upgrade where it stopped.

If the store is damaged, the rewrite can fail with `converting the graph tables
of <store> from schema v50 to v54 failed`. Start the daemon again. If it fails
the same way, begin with a [fresh index](#a-fresh-index-instead-of-an-upgrade).

### After the upgrade

The file does not get smaller right away. It keeps the freed pages and uses them
for new data. A store created by v0.64.13 or later gives them back to the disk
bit by bit, once the first start has finished its work. An older store does so
only when a later start compacts it, see
[A fresh index instead of an upgrade](#a-fresh-index-instead-of-an-upgrade).

In a store of 8.0 GB, the file had 3.9 GB after that. The backup stays
next to it until it is removed.

This works only while the daemon is running, and the file does not shrink at
once. After an upgrade that was stopped during this work, the 8.0 GB store kept
its size for about 9 minutes and was done after 17. If you stop the daemon
earlier, the next start goes on with it.

The daemon now keeps symbol names and file paths of links in memory, up to 64
MiB. By estimate, that is enough for about 10 million links. With more of them,
answers can take longer. In that case, set `GORTEX_SQLITE_EDGE_TEXTS_MB` to a
higher value before you start the daemon.

### If your notes and memories seem to be missing

They are not deleted. The daemon finds notes, memories and suppressed findings
only if it is started in the same folder as before (#3266), as in v0.64.14. When
an agent session replaces the old daemon during the upgrade, the new one starts
in the folder of that session.

To get them back, go to the earlier folder, for example your home folder or a
project, and run `gortex daemon restart` there.

To see the folder before the upgrade, take the `pid` from `gortex daemon status`
and run `lsof -a -p <pid> -d cwd`. The last column shows it.

If the daemon ran as an installed service before the upgrade and still does, this
does not affect you.

Old versions kept notes, memories, saved scopes and notebooks in separate files,
which Gortex imports once. If that import fails, for example because a file cannot
be read, v0.64.15 names the file in the daemon log and tries again at each start
(#3279). Repair the file, or move it away to stop the warning. This does not bring
back what an earlier version missed: v0.64.14 marked an import as done even if the
file could not be read.

### If a symbol has a new ID

Methods of a Java record that is declared inside another class have a new ID, and
so do the methods of a class without a name in JavaScript and TypeScript. For
example, `A.java::A.twice` is now `A.java::twice`. Notes and memories keep the old
ID. They are still there, but a question with the new ID does not find them, and
`surface_memories` does not bring them up for that symbol. Search for them by
text:

```sh
gortex memory notes --session all --text overflow
gortex memory recall --text overflow
```

To attach a memory to the new ID, run
`gortex memory store --id <id> --symbols <new id>`. A note keeps its symbol, so
save it again.

The actions of a [Zustand](https://github.com/pmndrs/zustand) store that is created
in the typed form, `create<State>()(...)`, now belong to the store: `save` in
`useStore` has the ID `store.ts::useStore.save` and no longer `store.ts::save`
(#3324).

Two more kinds of IDs change in Java:

- Constructors and fields of an enum or a record inside a class carry the name of
  that type and no longer that of the class, for example `A.java::Color.<init>`.
- A record can have a compact constructor, `record P(int x) { P { … } }`. It is
  indexed for the first time (#3211). If it stands before another constructor, it
  gets the ID `P.java::P.<init>`, and the ID of the other one ends with its line,
  for example `P.java::P.<init>_L12`.

## Most languages are read again once

Extraction changed for 31 languages, so the first start reads all their files
again:

- Go, Rust, Java, Scala, Kotlin, C#, C, C++, Objective-C, Objective-C++, Swift,
  Python, PHP, OCaml, Haskell, Elixir, Noir, Solidity
- TypeScript, JavaScript, Vue, Svelte, Astro, HTML
- SQL, YAML, TOML, Helm templates (`.tpl`), GraphQL, Protocol Buffers, Makefiles

Files in other languages, for example Ruby, Dart, Lua, shell scripts, CSS,
Markdown and JSON, are not read again.

Files that changed while the daemon was stopped are read in the same step. Only
a repository in which more than 40% of the files changed is indexed again
completely.

What this changes in the store:

- **Go, Rust and C#:** all stored links are written anew. In Go modules with a
  `replace` line or a `go.work`, imports now lead to the right module, so
  callers and usages can change (#2741). They can also change for Go packages
  whose import path ends in a major version, such as
  `github.com/caddyserver/caddy/v2`.

  If a `replace` line points to a folder that you do not track, imports of that
  module lead to no file any more. v0.64.14 could link them to a folder of the
  same name in another tracked repository of the workspace (#3043).

  In Go, only `x` counts as a `Store` after `x, err := NewStore()`. v0.64.14 took
  `err` for one too, so that `err.Error()` could lead to a method of `Store`. And
  a parameter or receiver now hides an import of the same name: with a parameter
  `url`, `url.String()` no longer counts as a call into the package `net/url`
  (#3314).

  In Rust, a call of a function that the file imports, as with `use a::b::f` or
  `use a::b::*`, now leads to the function in the module that the path names, or
  that this module re-exports, also in another crate of the workspace. Some other
  calls that v0.64.14 linked by the name alone are left open, so `find_usages`
  and `get_callers` don't list them. Many of the old links were wrong, but not
  all (#2629). Left open are:

  - a call of an imported function that the module passes on from a library;
  - a call of a function that is imported under another name, as with
    `use a::b::f as x;`;
  - a call on a value inside `Box`, `Rc`, `Arc` or a wrapper type of your own;
  - a call whose name fits several declarations. If several functions are called
    `f`, that can include a call with the path written out, such as `a::b::f()`.

  To see every place with the name, search for it as text.
- **The other languages in the list:** stored rows are replaced only in files
  where the new reading gives a different result. For OCaml, calls between
  functions are found for the first time (#2784).
- **Links by name alone:** in languages such as Java, Scala, Python and
  TypeScript, v0.64.14 linked some calls to a method only because it has the
  same name. Go, Rust and C# files lose these old links. In all other languages,
  the upgrade keeps them in every file in which the new reading finds nothing
  new, and `find_usages` lists them. To remove them, index the repository again.
  That also removes those that happened to be right.

  ```sh
  gortex call index_repository --index /path/to/the/repository \
    --arg path=/path/to/the/repository
  ```

  In Java, some calls can stay without a link after this command, as in v0.64.14.
- **Java:** records, their components and their compact constructors are indexed
  for the first time (#3211), so searches and file outlines can list more. For a
  call on a component inside its own record, such as `owner.save()` in
  `record Order(Customer owner)`, the type of the component is not used yet. As in
  v0.64.14, such a call is linked by the name alone or stays open.
- **Python:** classes whose name starts with an underscore, such as `_Entry`,
  now have usages. `find_usages` can list more rows for them (#2849).
  `import a.b` leads to your own file `a/b.py` if there is one at the top level of
  the repository or in `src/`, and no longer to a PyPI package of that name
  (#3097). Because of that, some calls that are linked by the name alone can lead
  to another method or stay open. After `from .decoy import helper`, a call of
  `helper()` leads to the module `decoy` beside the file, also if another module
  has a function of that name (#3322). If `decoy` itself only imports `helper`
  and is no `__init__.py`, the call stays open.
- **All other languages** keep their stored rows. Files in two new languages,
  Imba (`.imba`, `.imba2`) and Nelua (`.nelua`), are indexed for the first time.

**Links between files that change together** (`co_change`) come back. Until now,
an upgrade that read the files again dropped most of them, and nothing restored
them. Once the work of the first start is done, the daemon reads the Git history
of every repository once more in the background, at most the last 1,500 commits
without merges. That takes about half a second even for a large repository, but
on a very large one the work before it can take many minutes. Until then,
`find_co_changing_symbols` (`analyze` with `kind: co_change`) returns an empty
list with `mining_in_progress: true`; ask again later.

Later starts use the stored links. To include newer commits, run
`gortex enrich cochange <path>`; the answers use them from the next start on.

The uses of an annotation or a decorator, such as `@Test` or `@retry`, now stay
when another file is saved (#3002). In v0.64.14, `analyze` with
`kind: annotation_users` could list too few of them after a save.

Two kinds of wrong links from earlier saves go away: old data-flow links under
line numbers that no longer fit (#2715), and calls that were linked to the first
function of that name in the same repository although several have it (#2785).
In Go, Rust and C# files they disappear with the first start. In other languages,
the data-flow links disappear when the file changes the next time; the calls can
stay until the repository is indexed again. After that, `find_usages` and
`get_callers` can list fewer rows.

If the name is declared only once in the repository, the call usually keeps its
link after a save or a start. For functions in Go, Rust and TypeScript, that is
no longer enough: a save or a start does not link a call by the name alone
there. In TypeScript, this removes many links from library calls, such as
`setTimeout`, to a function of the project that only has the same name.

In Go, Java and Rust, a call of a method on an object of unknown type is linked
if exactly one method of that name is in the caller's own folder or, except in
Java, in the folders that its file imports. If there is none, it has to be the
only one in the repository.

After a save or a branch switch, some calls therefore stay open that v0.64.14
linked to one of several functions or methods of that name. In a test with four
projects, about 70% of these links were wrong. If the type of the object is not
known and several types have the method, a new index leaves the call open too, as
in v0.64.14. The type check, which finds such calls for certain, runs after a new
index and at some starts, not after a save. So after a large branch switch,
`get_callers` and `find_usages` can miss rows.
See "Callers after a large branch switch" under the
[known limits](#known-limits).

Overloads count as one name. A call of a function or method with overloads keeps
its link, to the first of them, if all overloads are in one type and one file
and nothing else in the repository has that name. This applies to Java, Kotlin,
Scala and Swift, for example. In Kotlin and Scala, calls that contain only the
name of a function that several files declare often have no link, so
`get_callers` and `find_usages` leave them out (#2855). To find them, search the
text with `search_text`, as exactly as you can, for example for `single {`. If
the name is common, limit the search to a folder with `path`. If the answer is
marked as cut (`_truncated_by_limit` or `_truncated_by_budget`), narrow the
search further.
In Koin, v0.64.14 linked such calls if a start of the daemon had built the index,
but often to the wrong declaration; the upgrade keeps these links, and a new
index leaves the calls open.
In C#, calls of a method with overloads still stay open if the type of the object
is unknown.

This affects every repository with such files. Nothing needs to be done, but
answers can change until all files have been read. `gortex daemon status` shows
the progress of the start.

The free-space check above covers the schema steps only. Reading files again
needs more room for the write-ahead log and for new rows.

The first start also writes a lot to the disk, once. This is the sum of all
writes, not space that has to be free.

The first three were measured on machines with 4 processors and 16 GB of memory.
The last row comes from three runs, and the memory for the source of Gortex from
two. Everything else was measured in one run each:

| Tracked repositories | First answers | All work done | Memory, up to | Write-ahead log, up to |
| --- | ---: | ---: | ---: | ---: |
| One small Go project, 164 files | 7 seconds | 19 seconds | 0.5 GB | 0.2 GB |
| Three small projects, 3,028 files | 17 to 29 seconds | 65 seconds | 1.4 GB | 0.3 GB |
| Source of VS Code, 7,075 files | 8 minutes | 25 minutes | 3.4 GB | 0.5 GB |
| Source of Gortex, 6,676 files (Mac, 18 processor cores) | 6 to 7 minutes | 12 minutes | 4.2 to 7.3 GB | 1.6 GB |
| A large Go and a Python project, 4,499 files, with a linked worktree each (same Mac) | 7 to 10 minutes | 29 to 33 minutes | 8.2 to 12.8 GB | 1.8 GB |

For the source of Gortex, the status was `ready` after 8 minutes, and in the last
row after 18 to 21 minutes. There, the rest of the time went into removing old
copies and making the file smaller. For the source of Gortex, the time of the
first answers is taken from the daemon log: at that point, the files had been read
again.

This is needed only once. For comparison: v0.64.14, started again with the same
store of the VS Code source, answered after 2 to 3 seconds and had finished all
work after 8 minutes.

**Gortex uses more memory when the computer has more.** Its limit is a quarter of
the computer's memory, at least 1 GiB and at most 8 GiB. While it works through
new or changed projects, it can go up to half of the memory. The limit is not a
hard one. v0.64.14 has the same rule.

The 8.2 to 12.8 GB (7.6 to 11.9 GiB) in the last row were measured on a Mac
with 64 GB of memory. Much of that was data that Gortex no longer needed but had
not cleared yet. With a limit of 4 GiB, the upgrade of the same store needed 4.9
and 5.6 GB, in two runs with versions shortly before the release. On a computer
with 16 GB, the upgrade of the store with the source of VS Code needed 3.3 and
3.4 GB in two runs. There, the first index of that project with v0.64.14 had
needed 6.4 and 6.8 GB.

If that is too much for your computer, set the limit yourself before the first
start:

```sh
gortex daemon stop
GORTEX_DAEMON_MEMLIMIT=4GiB gortex daemon start --detach
```

If a service or your agent starts the daemon, add the limit to
`~/.gortex/config.yaml` instead (`$XDG_CONFIG_HOME/gortex/config.yaml` if that
variable is set):

```yaml
daemon:
  memory_limit: 4GiB
```

The times count from the start of the daemon. Questions about the code of a
project are answered as soon as its files have been read again. Until then they
are refused with `repo_loading`. With a single large repository, the percentage
in that message stays at 15 for most of this time. That does not mean that the
daemon hangs.

The first answers about callers and usages can still be incomplete or empty,
because not all links are resolved yet. Such an answer says so: it has a
`warming` block with `partial_results: true`, the phase and a percentage, and
`gortex daemon status` shows `warming up`. Do not take an empty list as proof
that something is unused before the status is `ready`. While references are
still being linked, an empty list of usages or callers carries the note
`coverage_incomplete`. `safe_delete_symbol` without `force` refuses to delete
until the links of all repositories are resolved, because it cannot count every
use before that. `rename_symbol`, `inline_symbol` and `move_symbol` into another
package refuse too; v0.64.14 changed only the uses that were linked already
(#2931). Send the request again later. A preview (`dry_run`) still answers, with
`complete: false`.
In one test with a new index of VS Code, the first answers came after 4 to 5
minutes, and all links were resolved after 8 minutes.

If you save a file with your editor while the daemon starts, it can miss the
change until you save the file again or the hourly comparison runs (#2933).
Edits through Gortex are not affected. v0.64.14 has the same limit, but the
first start of this version takes longer.

The type check at the end of the start has a time limit, so it can stop early in
a large repository. `gortex daemon status` then keeps the entry `deferred passes
pending: [enrich]`, and `gortex repos` shows `passes pending`. v0.64.14 can show
the same entry. The links are resolved, but the check has not confirmed all of
them, and a few that only the check finds can be missing. The next start runs
the check again. Nothing needs to be done. If the entry is already there before
the upgrade, the first start runs the check for the whole repository; on a very
large TypeScript project, that can mean about a quarter of an hour of background
work after the first answers.

### Go links from the compiler check

Some Go links are found only by the Go compiler check. Reading the Go files
again removes them, so the first start also runs this check once in full for
every repository with Go files. If the daemon is stopped before the check is
done, the next start runs it. If files are edited with Gortex's tools while the
check runs, the next start runs it once more, but no links are lost (#2812).

The upgrade to v0.64.14 also read all Go files again and dropped most of these
links, so v0.64.14 can miss callers and usages. This check brings them back
(#2810).

Until the check has finished, `find_usages`, `get_callers` and impact answers
can miss Go links. Do not take an empty answer as proof that a Go symbol is
unused before that. Nothing needs to be done; `gortex daemon status` shows the
progress of this check too. As before, the check needs the `go` command, so a
background service must be able to find it.

In a small Go project (143 Go files), the check took about 1 second. In Hugo and
Prometheus (966 and 771 Go files), it took up to 20 seconds. If Go had to build
the dependencies first, because its build cache was empty, it took about 1
minute in Hugo and 4 minutes in Prometheus.

A linked worktree with commits of its own gets this check too, no matter how
many worktrees you use. v0.64.14 left it out once four worktrees had been
checked, and then a new call there could have no link or a wrong one. So in a Go
project, it can take longer until the links of a new worktree are there (#2745).

## Views of worktrees and branches are rebuilt once

Gortex stores a separate view for each linked worktree and for each branch, tag
or commit you selected. The rules for links changed, so each view is rebuilt
once, the next time it is used. The first request to such a view can take
longer or answer that the view is still being built. Send it again in that
case.

This affects you if you work with linked worktrees or ask Gortex about other
branches, tags or commits.

**Before the first start, commit or stash your changes in the main checkout.**
Gortex can then copy the shared base of these views from the index. Otherwise it
reads all files of the repository again. In a large repository, that writes much
more to the disk and can take longer. Untracked files count as changes too,
unless Git ignores them. Until the base is finished, callers and a search by
name in the worktree can also show these changes. Reading a file in the worktree
corrects it for that file. The upgrade works without this step, too. The same
applies later, before you open the first linked worktree of a repository.

Once the start is over, the first question about a linked worktree, whatever it
is, starts the rebuild in the background. After the upgrade of a large store, the
start can take many minutes. Until the view is rebuilt, three things are
different:

- **Questions about symbols and contracts** are answered from the old view. If
  files changed while the daemon was stopped, or were saved during the start, the
  first answer can still show the old state, and it does not say so. Ask again: in
  a small project, the answer is right after a few seconds, in a large one it can
  take a few minutes.
- **Text search** can be refused for a short time. The first search waits up to
  five seconds until Gortex has looked at the files of the worktree. If that
  takes longer, the refusal says that the worktree is being indexed again.
  Repeat the search a little later. A reply can also be incomplete at first, or
  even have no matches. It then says `coverage is partial` in JSON or `partial
  coverage` in the default form; ask again a few seconds later. In a test after
  the upgrade, the search was right about 20 seconds after the first question in
  a project with 3,600 files and 2.7 million links, and after 3 seconds in a
  small one. In the large project, this first question was possible about nine
  minutes after the first start; before that, every search is refused with
  `repo_loading`. After a restart of the daemon, v0.64.14 refused every such
  search in the ten minutes of the test.
- **If nobody has used the worktree for 15 minutes**, its old view is removed as
  soon as the new shared base of the repository is ready (see
  [Unused worktrees](#unused-worktrees-give-back-replaced-copies-sooner)). The
  next question then starts the rebuild. That takes seconds in a small project
  and minutes in a very large one. Until it is done, answers come from the main
  checkout and say so.

The rebuilt views also know who calls functions of other modules. From a linked
worktree, `get_callers` with the ID of such a function lists the same callers as
from the main checkout. Before, the answer could be that the function is not in
the graph.

## The folder of a worktree must point back to its repository

Gortex now uses a linked worktree only while the `.git` file in its folder names
the entry in the repository's worktree list. `git worktree add`, `git worktree
move` and `git worktree repair` keep both in step, so usually there is nothing to
do. If you moved such a folder by hand, run this once in the main checkout:

```bash
git worktree repair <path of the worktree>
```

Until then, a request from that folder fails. The error says that the worktree is
not bound to a view yet, or that the folder is not tracked. Your home folder, a
folder above it and the root of a drive are not used as a worktree either, unless
you track the folder yourself with `allow_broad_root: true`.

## The default branch becomes the primary checkout

Linked worktrees build on the primary checkout of their repository. When several
checkouts of a repository are added together, the one on the default branch now
becomes the primary checkout. Before, the order in the configuration decided
(#2282).

The order still decides in two cases:

- **The default branch is not known.** Gortex reads it from `origin/HEAD`, which
  `git clone` sets, or from the `HEAD` of a bare repository. If your repository
  has no `origin/HEAD`, set it with `git remote set-head origin --auto`.
- **Two checkouts have the same name.** Then the one on the default branch gets
  no preference. Without a `name` in the configuration, a checkout is called
  like its folder. So if the folders have the same name, give each checkout its
  own `name` before you add it.

This affects new repositories with several checkouts, and a fresh index. An
existing primary checkout never moves by itself.

`gortex repos families` and `gortex track` now warn if a primary checkout was
chosen automatically and is not on the default branch, also for repositories
that you already use. The warning names the commands that change it. The last
one, `gortex repos set-primary <checkout>`, shows a preview; run it again with
`--confirm` to make the change. To check it afterwards, run
`gortex repos families` in the folder of the new primary checkout. In a checkout
of another workspace, the list only says `primary: (in another workspace)` and
how to see it (#2883). The names of the checkouts stay, so the checkout of
`main` can still be called `feature-x@main`, for example (#2837). For a
repository with a single checkout there is no warning. Without a warning,
nothing needs to be done.

## Contract records from v0.64.12 or older are renewed

Gortex keeps a small record about the contracts in each file. v0.64.12 and older
wrote these records in a format that later versions do not read. One old record
was enough to stop contract analysis for a whole workspace, and it never
completed. The daemon log then said
`contract projection owner source missing` (#2625).

This affects stores that v0.64.12 or older created and that were upgraded in
place since. The daemon now renews the old records in the background, once for
each repository. The first request for contract results in a workspace, for
example with `contracts`, starts this for all its repositories with old records,
two at a time. Each of their files is read once more. Until that is done, such a
request can answer `required_capability_incomplete`. Send it again later.

Nothing needs to be done. If a file cannot be read, contract analysis stays
incomplete, and the log says `the receipt of <file> could not be renewed`. Make
the file readable again or remove it.

Two other things had the same effect, also in stores that a later version
created: a route example in a comment of a JavaScript or TypeScript file, and an
environment variable read in a file under `testdata`. One of them was enough to
leave the whole workspace without contract results. This is fixed too. If a
contract still has no owner, the log says
`contract analysis: contracts without a source owner` and names the contract,
its file and its line.

A header file (`.h`) with C++ in it had a similar effect. After you saved one or
indexed the project again, contract answers were no longer current, and routes
that you added later were missing. In a linked worktree with another version of
the header, Gortex also kept a processor busy. This is fixed as well.

In a test with three small projects, 261 of 2,767 files had old records. All of
them were renewed after 4 seconds. The repository of Gortex itself had 3,641 old
records. There, the renewal took 160 and 214 seconds on two machines with 4
processors, and contract results were complete after about 4 and 6 minutes.
Meanwhile, files in two other repositories were saved 2,950 times. No save was
refused, and none took longer than 0.21 seconds.

## A fresh index instead of an upgrade

You can also start with an empty store. That makes sense if the store is
damaged, if the volume has no room for the upgrade, or if the store has grown
very large.

**With linked worktrees**, their views have to be built again too, as after the
upgrade. In a small project with six worktrees, all of them gave right answers 26
and 20 seconds after the start with an empty store, in v0.64.14 after 60 and 38
seconds. In a project with 3,700 files and 2.7 million links, also with six
worktrees, that took 10 and 7 minutes, in v0.64.14 24 and 34 minutes. (Two
machines with 4 processors, one run each, with an uncommitted change in the main
checkout.) If Go has to build the packages for the type check first, it takes
longer: 21 minutes in an earlier run.

The upgrade of the same project with its existing store took about as long: all
six worktrees gave right answers after 10 and 11 minutes. But the daemon gave no
answers at all in the first 5 minutes, and the main checkout gave its first right
answers after 11 and 13 minutes, with an empty store after 4 and 5. (Two other
machines.)

An empty store can still help. A store created by v0.64.13 or later gives unused
space back to the disk while the daemon runs. An older store does so only when
a start compacts it. That happens when more than half of the file and more than
1 GiB is unused and the volume has 1.5 times the size of the file free.

To begin with an empty store, delete the old one. With `--backend-path`, use the
directory of that path instead of `~/.gortex/store`:

```sh
gortex daemon stop
rm -f ~/.gortex/store/store.sqlite
rm -f ~/.gortex/store/store.sqlite-wal ~/.gortex/store/store.sqlite-shm
```

Then install v0.64.15 and start it in the folder where you started the daemon
before:

```sh
gortex daemon start --detach
```

**Delete only these three files, never the whole `~/.gortex` folder.** It also
holds your notes, memories and settings.

- **Stays:** tracked repositories and settings, notes, memories, notebooks,
  suppressed findings, saved scopes, the savings history and search feedback.
  Start the daemon in the same folder as before, or
  [some of them seem to be missing](#if-your-notes-and-memories-seem-to-be-missing).
- **Is built again without your help:** the graph, search data, views of
  worktrees and branches, analyses and co-change links. Vectors are computed
  again too. If you use an embedding API, that sends the texts again and can
  cost money.
- **You have to run again:** `gortex enrich all <path>` for churn, blame and
  releases, with `--coverage <profile>` for test coverage, once for each
  repository where you use them. If you chose a repository's primary checkout
  with `gortex repos set-primary`, choose it again.

A first index needs more free space than the store it leaves behind; see
**Disk headroom for a first index** in [server.md](server.md). A new check
refuses an index that is not expected to fit, see
[Health checks and low disk space](#health-checks-and-low-disk-space).

**The upgrade is the normal way.** It makes a backup first and keeps the results
of `gortex enrich`.

**For a large project, a fresh index takes about as long as the upgrade, or
less.** It answers sooner, but on a computer with 16 GB of memory it needed twice
as much of it. In a test with the source of VS
Code (7,075 files), the first questions about its code were answered after 4 to 5
minutes with a fresh index and after 8 minutes with the upgrade. All work was
done after 24 and 25 minutes. The fresh index needed up to 6.5 GB of memory, the
upgrade 3.4. On the disk, the fresh index needed up to 2.6 GB and the upgrade 8.4
GB with its backup. Afterwards, the store took 2.1 GB with the fresh index and 4.0
GB with the upgrade, before it gave its unused space back. (One run
each, on the same machine with 4 processors and 16 GB of memory.)

In another test on a Mac with 64 GB of memory and a store of 8.0 GB, all work was
done after 7 to 8 minutes with a fresh index and after 29 to 33 minutes with the
upgrade. There, the fresh index needed less memory: 4.3 to 5.5 GB in five runs,
against 8.2 to 12.8 for the upgrade in three.

## A background service that starts another Gortex binary

When an agent connects, its client restarts an older background service only if
that service starts the same Gortex binary as the client. If the service starts
another file, the client now leaves it running and reports both paths when it
can. Before, it restarted such a service again and again without getting a
newer version (#2437).

This affects you if your launchd or systemd service points to a Gortex binary
in another place than the one your agent starts. The service then keeps running
v0.64.14 after the upgrade.

Run `gortex daemon status` after the upgrade and check the version. If it is
still the old one, run `gortex daemon install-service` with the new binary. It
writes the service definition again and starts the new version. If you changed
the definition yourself, change only the path in it and load it again:

- **macOS:** in `~/Library/LaunchAgents/com.zzet.gortex.plist`, set the first
  entry of `ProgramArguments` to the new binary. Then run:

  ```sh
  launchctl bootout gui/$(id -u)/com.zzet.gortex
  launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.zzet.gortex.plist
  ```

  If the second command prints `Bootstrap failed: 5: Input/output error`, wait a
  second and run it again.
- **Linux:** in `~/.config/systemd/user/com.zzet.gortex.service`, set the path
  in `ExecStart` to the new binary. Then run:

  ```sh
  systemctl --user daemon-reload
  systemctl --user restart com.zzet.gortex
  ```

A plain restart is not enough: it starts the old binary again. On macOS that is
so even after you changed the file, and `gortex daemon restart` still reports
success. See [Startup](mcp.md#startup).

## Retained cache byte limits

The daemon now budgets the estimated SQLite cost of indexed nodes and edges
instead of the size of the source files. The defaults change with the unit:

| Setting | Previous default (source bytes) | New default (indexed bytes) |
| --- | ---: | ---: |
| `GORTEX_RETAINED_LAYERS_MAX_BYTES` | 256 MiB | 2 GiB shared across all checkouts |
| `views.max_bytes_per_graph` | 5 GiB | 24 GiB per graph |

**Review any byte limits you set yourself.** Their numbers and scope do not
change automatically. The same value can now keep fewer layers, so switching
back to a branch or selecting a ref again may require a rebuild. The indexed
size is often tens of times the size of the source files, but this differs from
repository to repository. Remove an override to use the new default, or size it
for the indexed working set you want to keep.

The checkout target applies only to unrouted retained layers. Several
checkouts sharing one physical generation pay for it once. Layers that just
left a route can share up to 25% extra for 60 seconds. The count caps remain
8 across checkouts and 32 ref-view generations per graph. If row counts are
unavailable, only count and age limits apply; there is no source-size fallback.
See [retention settings](configuration.md#views) for details.

## Unused worktrees give back replaced copies sooner

When the shared base of a repository is replaced, for example because another
repository joined the workspace, worktrees that still use the old base keep a
full copy of it on disk. A worktree that nobody has used for 15 minutes now
gives up such a copy. Before, that took 7 days (#2636).

This affects you if you have many linked worktrees. The next use of such a
worktree rebuilds two small layers. Nothing needs to be done.
`views.idle_checkout_days: 0` turns this off, together with the release after
7 days. `gortex daemon status` now lists every stored full copy, its estimated
size and why it is kept.

## Background work waits when the log is full

The write-ahead log (`store.sqlite-wal`) has a limit of 1 GiB by default.
Background work used to pass it whenever an edit had run in the last minute, so
with several checkouts the log could grow by several GB. Now background work
waits at the limit. Saves never wait for it (#2691).

When the log is over the limit and cannot be emptied within 10 seconds, because
of a long read or a slow disk, background writing is now slowed to a few MB per
second for 30 seconds at a time; v0.64.14 went on at full speed. This keeps the
log much smaller, but on a slow disk a large build can take longer. It is not a
fixed upper limit: while a long read stays open, the log keeps growing slowly,
and it is emptied soon after the read ends. In a test with a read that stayed
open for three minutes, it reached 2.2 GB, and 6.5 GB in v0.64.14. Edits and
the first index of a repository are not slowed.

Nothing needs to be done. A first index needs about as much room for the log as
before: for VS Code, it was 1.3 GB, in v0.64.14 1.2 GB. The first load of
several repositories at once can still make the log grow.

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

## The `gortex eval quality` commands are removed

`gortex eval quality drift`, `confidence`, `replay` and `tune` are gone (#3333).
They never had data to show. If a script calls one of them, remove the call. The
other `gortex eval` commands stay.

## The ranking model is downloaded only if you ask for it

v0.64.14 downloaded a small code model (about 32 MB, from Hugging Face) that
helps to rank search results. This version uses the built-in vectors instead
and downloads the model only if you allow it (#2465).

This affects machines that do not have the model yet. A copy that v0.64.14 has
already downloaded stays in use. With `embedding.provider: local`, the model is
still downloaded on first use.

Nothing needs to be done. To allow the download, set this in
`~/.gortex/.gortex.yaml` and restart the daemon. That is the daemon's own
configuration file; `~/.gortex/config.yaml` does not take this setting. If
`XDG_CONFIG_HOME` is set, both files are in `$XDG_CONFIG_HOME/gortex`.

```yaml
search:
  rerank_embedder: true
```

`false` turns this part of the ranking off. See
[`search`](configuration.md#search).

If you set `GORTEX_EMBEDDING_OFFLINE` to `yes` or `on` to prevent downloads,
v0.64.14 ignored that. Now these values work, too (#3288).

## Health checks and low disk space

**`/healthz` can now answer 503.** It does so when the index of a configured
repository could not be loaded, or when the disk with the store is nearly full,
once that has lasted 30 seconds. "Nearly full" means less than 1 GiB or less
than 5% of the volume free, whichever is larger. `/v1/health` now needs the
[token](#http-requests-need-a-token). With it, it still always answers 200, but
its `status` can now be `degraded`, with a list of `reasons`.
`gortex daemon status` shows the same on a `health:` line (#2276).

This affects you if a supervisor, a container platform or a monitoring tool
checks `/healthz`. Do not let it restart the daemon on a 503. A restart frees no
disk space, and it runs the failed index again. Use the check as a readiness
signal or an alert.

**A new index can be refused.** Before it indexes a new repository, the daemon
estimates the size of the index: 64 times the source files it would read. If
that plus 1 GiB does not fit on the volume, it does not start. `gortex track`
then ends with `no space available on graph database volume: forecast exceeds
free space` and says how much it needs and how much is free. An agent gets the
error code `track_store_space`. Repositories with less than about 4 MiB of
source are never refused for this reason. The repository stays in the
configuration and is listed as not indexed. Free disk space and run
`gortex track` again.

## Long tool calls get 15 minutes

Every tool call used to end after 60 seconds. Calls that index, analyze the whole
graph or use a language model now have 15 minutes. They report their progress if
the client asks for it (#2227). All other calls keep the 60 seconds, also
`track_repository`: it answers after a minute at the latest, and the first index
goes on.

This affects clients that wait for such calls. Nothing needs to be done, except
in two cases:

- **Your client ends calls earlier than that**, for example after 5 minutes. Then
  set `GORTEX_MCP_LONG_TOOL_TIMEOUT` below that limit, for example to `4m`, in
  the environment of the daemon. If Gortex runs as a background service, run
  `gortex daemon install-service` with the variable set.
- **You start several long calls at once.** Only a few can run at the same time.
  The next one waits up to five seconds and is then refused as busy, with the
  time after which to try again.

See [Long tool calls](mcp.md#long-tool-calls).

## Coding agents get text for file reads and text search

`read` with `operation:"file"` and `search` with `operation:"text"` now answer
recognized coding agents with plain text, one source line per line, if the call
does not name a format (#2466). Replies are cut at 40,000 bytes, or 9,000 bytes
in Antigravity, and say how to get the rest. In Antigravity, the 9,000 bytes
also apply to the other compact tools if a call sets no limit (#2753).

This affects scripts that connect under the name of such an agent and parse the
reply. The CLI, the HTTP API and unknown clients still get JSON.

- For JSON, send `output: {format: "json"}`.
- For a reply without the limit, send `output: {max_bytes: 0}`.
- To get the text form in any client, send `output: {format: "text"}`.

See [Line-addressable text view](mcp.md#line-addressable-text-view-readfile-and-searchtext).

## Usages and callers leave out weak matches

Some matches are marked as found by name only. As in v0.64.14, `find_usages` and
`get_callers` leave them out if there is better evidence, such as a confirmed
call. New in v0.64.15 (#2560):

- `heuristic_suppressed` says how many rows were left out, and a sentence in the
  answer says how to show them. `text_matched_suppressed` still exists. It is a
  part of that number, so do not add the two.
- `get_callers` now decides this for each function in the answer. In v0.64.14, one
  better match anywhere in the answer was enough to leave out all matches by name.
  Callers that can only be reached through a match that was left out are left out
  and counted too.
- Links without a mark stay in the list, at the end and with
  `origin_unstamped:true`. An example is a call to one of several functions with
  the same name in a folder.

This affects everyone who reads the lists of `get_callers`, and scripts that count
rows or read these fields.

If a file was gone for a moment, for example because of a stash or a switch to
another branch and back, `find_usages` can list fewer callers than before and
count the rest in `heuristic_suppressed`. The answer says how to show them.

- To see the weak matches too, send `min_tier:"text_matched"`. If the answer is
  too large, they are dropped first. To get all of them, also send `limit:1000`
  and `max_bytes:0`.
- To see only confirmed ones, send `min_tier:"ast_resolved"`.

Calls, reads and writes whose receiver is unknown, such as `@cli.command()` in
Python, are counted in `name_only_candidates`. For calls this is as before; reads
and writes are new and counted by `find_usages` only (#3013). v0.64.14 linked some
of these places to a method or field of that name by guess, for example after a
save or in a linked worktree. v0.64.15 leaves them open and counts them, so these
lists can have fewer rows. The settings above list up to 200 such places, marked
with `name_only`.

As in v0.64.14, the index records only part of the reads and writes. In
TypeScript, it is the first read and the first write of a name in each function.
In Go, reads are recorded in call arguments, in struct literals and after
`return`, but not in assignments such as `n := x.Size`, in conditions or in
calculations. So check with a text search before you remove a property or field.

## Tool responses that clients may parse differently

- **Unknown symbols are reported** (#2574). `get_dependents`,
  `get_dependencies` and `find_usages` used to return an empty list for a
  symbol that is not in the index. They now find a unique symbol by its bare
  name, list the candidates if there are several, and otherwise answer
  `symbol_not_found`. `explain_change_impact` lists such ids in
  `unresolved_ids`, sets `complete:false` and raises a `LOW` risk to `MEDIUM`.
  `gortex query dependents`, `deps` and `usages` exit with an error code.
- **A folder with the name of another tracked repository** (#2584). This affects
  you only if, for example, you track the repositories `app` and `web`, and
  `app` has a folder `web`. In two more cases, `web` now means the repository:
  - A symbol ID such as `web/x.go::Name` is no longer looked up in the folder
    of `app` if the repository `web` does not have the symbol. You get
    `symbol_not_found`. Use the full ID `app/web/x.go::Name`. Not every tool
    names it yet (#2926).
  - In a linked worktree of `app`, `path:"web"` in `search_text`,
    `search_symbols`, `find_files` and `smart_context` now selects the
    repository `web` if both repositories are in the same workspace. Before, it
    selected the folder. For the folder, use `path:"app/web"`. Outside linked
    worktrees, the filter works as before.
- **Edits with a short symbol ID do not guess.** This affects you only if a
  repository has a top folder with its own name. In the repository `app`,
  `app/stop.go::Name` can mean the file `stop.go` or the file `app/stop.go`. If
  both exist and only the second one has the symbol, v0.64.14 changed that one.
  Tools that change code now refuse. Use the full ID from the message, here
  `app/app/stop.go::Name`. Tools that only read still find the symbol.
- **`search` refuses fields it does not know** (#2596). For example,
  `file_pattern` used to be ignored, so the search was broader than intended.
  The call now returns `invalid_argument` with the name of the field and where
  to find the valid ones.
- **`change.detect` says how complete it is** (#2181). Answers carry
  `complete`, `counts` and `timings_ms`. If the time runs out, you get what was
  found so far with `complete:false`, and `risk:"UNKNOWN"` if no symbols could
  be read. The scopes `unstaged` and `all` now include untracked files that Git
  does not ignore. If the repository cannot be found, the answer is a structured
  `invalid_argument` error, so check `error_code` and not the message (#2501).
- **`change.impact` lists fewer symbols, in Go far fewer** (#2522). Parameters,
  local variables and data flow no longer count as "depends on". Totals and the
  risk can be lower than before, and some answers can be empty now. To follow a
  value from one symbol to another, use `trace` with `operation:"flow"`. It
  needs both symbols: the start in `target`, the end in `to`.
- **`change.impact` lists indirect users that it used to lose** (#3026). If a
  symbol was reached by a mere name match and by a confirmed link, only the
  first of the two counted. If that was the name match, the symbol was missing
  from the indirect levels. Now the confirmed link counts, so the risk can also
  be higher than before.
- **`get_dependents` lists more** (#2506), above all in Java, Python,
  TypeScript, Rust, C++, PHP and C#, because using a type counts now: as the
  type of a parameter or a return value, by creating an instance, and by
  extending or implementing it. `safe_delete_symbol` and `check_references` now
  count parameter and return types too, so a type that is only used there is no
  longer called safe to delete. In Go, the list can be too long (#2927): a type
  counts as implementing an interface if its methods have the same names, and
  uses of a type from another package, such as `http.Client`, can be listed for
  your own type `Client`.
- **Outdated worktree views are marked** (#2459). If the view of a linked
  worktree is behind its files, for example after switching to another commit,
  answers now say that it is pending and no longer mark it as exact. After a
  restart of the daemon, this works as soon as Gortex has looked at the files of
  the worktree again. Once the start is over, the first question starts that in
  the background. Until then, an answer can miss saved files and does not say so.
- **`change_contract` scores make a difference again** (#2725). Almost every
  change used to score 100. If you compare the score with a limit of your own,
  check that limit.
- **`verify_change` does not guess** (#2755). If a signature is not in the
  index, it is listed in `errors` and `clean` is `false`. Before, every caller
  could be reported as a mismatch, or the result was clean by accident. In
  `pr_review_context`, such a case is a `WARN` and no longer a `BLOCK`.
  Fields, types, constants and variables are reported the same way, as not
  supported (#2796). A `struct` or `enum` in Rust is checked: send the whole new
  declaration as `new_signature`. `violations` then lists the places that lack a
  new field or do not cover a new variant (#3265). `clean` stays `false` even if
  the list is empty, because uses inside macros, for example, are not seen.
- **`verify_change` checks how callers use a tuple or an iterator in Rust**
  (#3256). If a function returns three values instead of two, a caller with
  `let (a, b) = f();` is reported. Before, the answer was `clean:true`.
- **Reading a Rust symbol includes its attributes** (#3260). The source of a
  function or type starts at the first attribute, such as `#[derive(Debug)]`, and
  `start_line` is that line. `edit_symbol` can now change these lines. If you
  replace the whole text of a symbol, send the attributes too; otherwise they
  are removed.
- **Reviews block less often on risk alone** (#2780). If Gortex cannot see all
  uses of a changed symbol, a verdict that rests only on risk is `REVIEW`
  instead of `BLOCK`.
- **An answer with `complete:false` no longer says `fresh:true`** (#3051). An
  answer to a call with `require_fresh:true` could say both, although callers were
  missing. Now `fresh` is `false`, and `fresh_reason` gives the reason, for
  example `graph_pending` or `incomplete_answer`. If your program treats
  `fresh:false` as an error, it can see it more often. Ask again a little later.
- **Diffs and previews hide the same values as `read_file`.** This applies to
  `sibling_diff_context`, `review_patch`, `review_pack` with `include_pack`, and
  the `dry_run` previews of the edit tools. The edits themselves write the same
  text as before. If something was left out of a preview, its `omissions` say so.
- **A read right after an edit is no longer called stale** (#3338). If `read_file`
  returns the text of the file as it is on the disk while the index is still
  behind, the answer has `content_freshness:"exact"` and
  `graph_freshness:"pending"`. Before, it said `stale:true`, although the text was
  right. Only the graph is behind then.
- **`analyze` with `kind: impact` counts direct callers** (#3332). It did so before,
  too, but did not say it. Each row of the ranking now has
  `reach_direct_only:true`. If you ask for a single symbol, its own row counts the
  indirect callers as well, so its score can be higher than before.
- **`change.impact` answers during a save** (#2688). It waits for about a
  quarter of a second and then answers from what is stored. Such an answer has
  `complete:false`, `graph_freshness:"pending"` and
  `reason:"publication_in_flight"`. An empty list in it does not prove that
  there are no callers. Before, the call waited up to 3 seconds and then
  returned an empty list. With `require_fresh:true` you still get an error
  instead.
- **`batch_edit` and `edit_symbol` refuse edits that add parse errors**
  (#2783), as `edit_file` already does. To write such an edit anyway, send
  `allow_parse_errors:true`. For a batch, use a new `transaction_id`, because
  the old one repeats the refusal. The reply then reports the new parse errors
  under `parse_gate`, for a batch as a list of files (#2825).
- **`safe_delete_symbol` refuses more deletes** (#2889): those that would add
  parse errors, and those that would leave a Python decorator behind. Make such
  a change with `edit_file`; this tool has no `allow_parse_errors`. A dry run
  still shows its preview and names the reason in `commit_error`. If a delete
  empties a Python class, function or block, the tool writes `pass` there and
  lists the line under `inserted`. It also refuses to delete a method if its
  name is called somewhere that Gortex could not link, in the same folder or in
  a file that imports something from there. Up to five of these places are
  listed as `possible_use`. Look at them first. If they mean another method,
  `force:true` deletes anyway.
- **An overtaken edit reads `superseded`** (#2734). If a newer edit or a branch
  switch in a linked worktree overtakes an edit, its `graph_status` is now
  `superseded` instead of `failed`, and `superseded_by` names the newer edit if
  there is one. Nothing has to be retried. `edit.batch` still says `failed`.
  Clients that list the possible values have to add this one.
- **`find_usages` can ask you to try again** (#2637, #3014). It now also looks at
  files that were saved a moment ago and are not indexed yet. If such a file
  changes while the question runs, the tool usually starts over by itself. If
  that is not enough, the answer is an error with
  `error_code:"projection_superseded"` and `retriable:true`. Send the same
  question again. `get_callers` can already end this way in v0.64.14.
- **Large replies are shortened, not refused** (#2793). With a small
  `max_bytes`, impact answers and compact replies used to fail with
  `freshness exceeds max_bytes`. They now contain as many rows as fit. Fields
  that had to go are listed in `_omitted_fields`, and shortened values are
  marked with `clipped_values=true`. If you treat the error as "too large",
  check these fields too.
- **Some requests are no longer refused** (#2795). `search` accepts
  `target.query`, `view` accepts the freshness arguments, and a `commit`
  selector accepts at least 7 digits of the commit id. `change.impact` answers
  for a file that does not exist yet with `file_state:"absent"`,
  `risk:"UNKNOWN"` and `complete:false`, so do not read `total_affected: 0`
  there as "no effect".
- **`base_ref` alone selects a comparison** (#2781, #2861). `change` with
  `operation:"detect"` and the `review` operations that read a Git diff used to
  ignore `options.base_ref` unless the call also set the scope `compare`, and
  showed the unstaged changes instead. Now `base_ref` alone compares with that
  ref. Together with the scope `unstaged`, `staged` or `all` it is an error, so
  leave out the scope or set it to `compare`. `diff_context` also refuses
  unknown scopes.
- **`save_scope` refuses four names** (#2879): `unstaged`, `staged`, `all` and
  `compare`. The tools read them as Git diff scopes, so a scope that you saved
  under one of them was never used. Save it again under another name.
- **`diff_context` lists generated files last** (#2808). The first pages contain
  only files that people write, and a page can have fewer than 50 symbols
  although more follow. Go on as long as there is a `next_cursor`.
  `generated_summary` counts the generated files and their symbols and names
  their highest risk.
- **The `untested` analysis leaves out other modules** (#2822). `analyze` with
  `kind:"untested"` used to list functions of the standard library and of
  dependencies that your code calls. It no longer does, and they do not count in
  `total_candidates`, `total_uncovered` and `coverage_ratio` either. If you
  compare the ratio with a limit of your own, check that limit.
- **`analyze` with `kind:"dead_code"` can list more in Rust** (#3258): functions
  in test files that are not `pub` and that nothing uses. v0.64.14 left them out.
  Functions that a test framework calls, for example with `#[sqlx::test]` or
  `#[rstest]`, are not listed. Two kinds can still be listed although they are
  used: helpers that are only used inside a macro, and tests marked only through
  `#[cfg_attr(…)]`.
- **Views without a generated `tsconfig` say that links can be missing**
  (#2476). If a `tsconfig.json` extends a file that Git ignores, such as the one
  that SvelteKit generates, imports through its aliases stay open in the view of
  a worktree or branch. Answers about callers and usages used to claim that they
  were complete. They now list `graph.incoming_edges` and
  `graph.resolution.local` as `incomplete` under `degraded_capabilities`, and
  requests with `require_complete` are refused.
- **The repository list answers while a repository is loading** (#2408).
  `workspace` with `operation:"repos"` used to be refused until the repository
  you work in was loaded. It now lists that repository with its state under
  `loading`.
- **Batch status on Windows** (#2680). A status request for a batch edit waits
  up to three seconds while the batch journal is being replaced. Before, it
  could fail.
- **A text search in a linked worktree says what it searched** if you limit it to
  a file or a folder (#2514). `source_evidence.coverage` tells an empty result
  apart from a path that is excluded or a search that stopped early.
- **A request with `"id": null` gets an error** (#2632). The MCP server answers
  with `-32600`. Before, there was no reply at all.
- **`gortex daemon reload` can report problems** (#2431, #2472). It prints
  `reload applied but needs attention` and the errors to standard error. The
  exit code is still 0, so a script has to read that text.
- **A repeated `gortex untrack` ends with exit code 0** (#936). If nothing
  tracks the target any more, the command says so and changes nothing. Before,
  it ended with exit code 1 and `repository not found`. A mistyped path ends
  with 0 too, so a script that has to notice one must read the message. It goes
  to stderr; with `--format json`, stdout stays empty. The same holds for a
  folder inside a tracked repository: v0.64.14 removed that repository, now the
  command removes nothing. It prints the path of the repository and the command
  that removes it (#2935). A script that used `gortex untrack` in a subfolder has
  to name the root folder.
- **`gortex repos forget` needs the checkout itself** (#2470). It no longer
  accepts a folder inside it. Name the root folder or the prefix.
- **`gortex daemon uninstall-service` can fail** (#3249). If the service is still
  running or the system does not say so, the command ends with an error and keeps
  the service file, so that you can repeat it. On Linux, run it in a login
  session of the user, not in a shell without one.
- **Totals, weights and formats are corrected** (#3174). `total` in
  `get_churn_rate` counts all matches and not only the rows in the answer.
  `list_checkouts` with `format:"gcx"` answers in that format; before, it was
  TOON. `weights` in `winnow_symbols` shows the weights that the ranking really
  used, so it has other names than before. If `fields` asks for neither
  `contributions` nor `weights`, it is left out. With `compact:true`, a last line
  with `next_cursor` follows if there are more results.
- **`critique_review` without a language model returns the findings** (#3246).
  Until now, it dropped them all and answered `APPROVE`. Now they are in `kept`,
  and the verdict follows from them, so it can be `BLOCK`. `findings` can now be
  a JSON array, too, and not only a string that contains one (#3282). v0.64.14
  ignored an array without a word and looked for findings of its own. Any other
  type, and a string that is not valid JSON, is an error.
- **Review tools report a Git diff that fails** (#3268), for example because
  `base_ref` does not exist. They used to treat it as "nothing changed" or to
  leave the file out.
- **`inline_symbol` refuses more, and then writes nothing** (#3267): if a call
  cannot be replaced without a change in behavior, or if a file would no longer
  be valid Go. It then answers `status: "refused"` with the reasons in
  `refusals`. Before, it could write wrong code.
- **`run_inspections` lists guard rules as `info`** (#3238), because it does not
  evaluate them. A filter for `error` no longer returns them. Use `check_guards`
  to find violations.
- **`capabilities` with `detail:"full_schema"` needs `domain` and `operation`**
  (#3093). Without them, it is an error. `detail:"schema"` lists the schemas of a
  domain.

## Sessions stay in the project they were started for

A session that a program starts for another project than its own folder now
stays in that project. On Linux, since v0.64.12, such sessions were answered for
the program's own folder, or refused if that folder is not indexed. If the
program itself moves to another folder, for example into a worktree, the session
still follows it.

This affects you on Linux if an editor or another program starts `gortex mcp`
for projects outside the folder it runs in. Nothing needs to be done.

## Claude Code: plugin and Stop hook

- **Update the plugin and Gortex together.** The hooks of the new plugin start
  `gortex` directly, without a shell, so on Windows they no longer need Git Bash
  (#3040). They need Claude Code 2.1.139 or newer. With an older version, the
  hooks do nothing, and the help text of `gortex` ends up in the session. If
  `gortex` is not on the `PATH`, Claude Code shows an error for each hook and
  carries on. An older Gortex ignores `GORTEX_HOOK_MODE` when the new plugin
  starts it.
- **The plugin and `gortex install` together.** While the Gortex plugin is
  enabled, `gortex install` and `gortex init` leave the MCP server, hooks,
  skills and sub-agents to it (#2479). A setup from before the plugin stays in
  place, so Gortex can be registered twice. Run `gortex doctor`; it reports
  this and says how to keep one copy. If you remove the plugin later, run
  `gortex install` again.
- **Two Stop hooks.** If your user settings and the project settings both
  contain the Gortex Stop hook, Claude Code runs both, and the report at the
  end of a turn appears twice. `gortex init`, `gortex install` and
  `gortex doctor` now warn about it (#2221). Remove the Gortex Stop entry from
  one of the two files. Running `gortex init` or `gortex install` again writes
  it back into its own file.

## OpenCode 2 needs `gortex install` again

OpenCode 2 keeps its MCP servers under `mcp.servers`. If you use it, run
`gortex install` again (#3200). It moves the Gortex entry in your user settings
there and keeps your own command, environment and disabled state. If the file has
comments, they are lost; the old file stays next to it as
`opencode.json.bak-<number>`. OpenCode 1 needs nothing.

The first start also renews Gortex's plugin file for OpenCode,
`~/.config/opencode/plugin/gortex.js`. With the new file, Gortex can check which
files a batch edit really wrote (#3152). If you changed the file, or if
`agents.auto_refresh` is `false` in `~/.gortex/config.yaml`, it stays as it is, and
`gortex doctor` lists it. A copy in another folder is not renewed.

## `mcpServers` with a wrong type

This affects you only if `mcpServers` in the settings of a client is not an
object, for example a list. In the settings of most clients, v0.64.14 replaced
such a value with its own entry. `gortex install` and `gortex init` now leave the
file unchanged and show a warning that names it (#3290), except for Copilot CLI
and Muse: their file already stayed unchanged, and there is still no warning. The
other clients are set up as usual. Only for Claude Code, `gortex install` stops
with an error. Correct the value and run the command again.

## Zed on macOS needs `gortex install` again

On macOS, Zed reads its settings from `~/.config/zed/settings.json`. v0.64.14
wrote the Gortex entry to `~/Library/Application Support/Zed/settings.json`
instead, so Zed did not find it. If you use Zed on a Mac, run `gortex install`
again (#3192). It writes the entry to the right file and keeps the comments
there. It also removes the old entry, so you do not have to delete anything. On
Linux, run it again only if you set `XDG_CONFIG_HOME`: the entry now goes to
`zed/settings.json` in that folder.

## Patterns in `semantic.exclude_globs`

`**` now matches whole folders only (#3194). `src/**.ts` no longer reaches files
in subfolders; write `src/**/*.ts`. In return, `test/**` no longer excludes
folders such as `latest`. This affects you only if you set such patterns.

## Known limits

- **Edits in a linked worktree of a large repository.** If an agent edits every
  few seconds, about one edit in ten waits 21 to 35 seconds until the tool
  answers. It is written then. In v0.64.14, these waits took 11 to 69 seconds,
  and some edits were refused at first. If two agents save in the same worktree
  every second, almost half of the edits wait 17 to 62 seconds, so give each
  agent [its own worktree](worktrees.md#recommended-setup-for-a-new-worktree). A
  few edits reach the tool's limit of 59 seconds and have to be sent again. In
  v0.64.14, most edits wait, and many are refused. This was measured with 3,600
  files and 2.7 million links, ten changed files in the worktree and 4
  processors. With six agents, each in its own worktree, that paused 1.5 to 50
  seconds between two edits, 95% of the edits were confirmed after about 0.2
  seconds, in v0.64.14 after 13.6. (Mac with 18 processor cores.)
  After a commit, saves in that worktree wait up to 30 seconds for the new index.
  After that, they are refused until it is done. Send them again later. In the
  same project, this took 45 to 109 seconds with 5 changed files and 138 to 176
  seconds with 40. The more files use
  the changed ones, the longer it takes. v0.64.14 does the same, and there it
  usually took longer, up to 257 seconds. In a small project, no save was refused.
  In a project as large as the source of VS Code, it can also take more than two
  minutes after a save of a much-used file until its callers are right there.
- **Reading a function right after saving it in a linked worktree** (#1670). If
  other programs keep the processors busy and the file is large, Gortex cannot
  always prepare the saved file in time. In the answer to the edit, `file_view`
  then has `"state": "unavailable"` and `"reason": "build_deadline"`. Until the
  view of the worktree has been built again, `get_symbol_source` can answer
  `symbol not found`, say that the source is pending, or return the version of
  the main checkout, marked with `"actual_view": "base"` and `"exact": false`.
  The edit is on the disk, so do not send it again. Read the file with
  `read_file`, or ask again after half a minute. In a test with a file of 181 KB
  and half of 4 processors busy, 8 of 52 saves could only be read after 23 to 38
  seconds, all others within a second. v0.64.14 has the same limit.
- **Linked worktrees after a start.** If files in a linked worktree changed while
  the daemon was stopped, the first answers about symbols and contracts there can
  still show the old state, and they do not say so. The first question after the
  start begins the update. Ask again: in a small project, the answer is right
  after a few seconds, in a large one it can take a few minutes. While the daemon
  is still starting, this update waits; after the upgrade of a large store, that
  can take many minutes.
- **Uncommitted changes in the main checkout** make Gortex read all files of the
  repository again for the shared base when you open the first linked worktree.
  Commit or stash the changes before; see
  [Views of worktrees and branches](#views-of-worktrees-and-branches-are-rebuilt-once).
  In a Go project with 3,700 files and 2.7 million links, two worktrees with a
  new commit each gave right answers after 3 to 5 minutes, with and without such
  a change. But with it, the shared base was ready after 14 and 20 minutes
  instead of 10 and 11 (two machines). v0.64.14 has the same limit. With such a
  change, it gave right answers after 7 and 10 minutes, and the base was ready
  after 18 and 36.
  A text search in a worktree can also miss a file that you deleted or renamed in
  the main checkout, as long as the index of the worktree is not ready (#2934).
- **Text search in a new worktree.** The first text searches in a new
  worktree of a large project can be incomplete. They say so, with
  `coverage is partial` in JSON or `partial coverage` in the default form. Ask
  again after about 20 seconds, until the note is gone. In v0.64.14, the same
  first search ended with the error `context deadline exceeded` after 5 seconds.
- **Callers after a large branch switch.** After a switch between two releases
  that are far apart, for example, calls whose target is not certain now stay
  open. v0.64.14 linked them by the name alone. Some links that were certain can
  be lost too; see "Another declaration with an existing name" below. In a test
  with five projects in Go, Java and TypeScript, about 40 to 50% fewer links
  were wrong than in v0.64.14, but more right ones were missing: a little more
  in four projects, clearly more in one. In the source of VS Code, a switch from
  1.96 to 1.93 changes about 4,900 files. After it, the right link was missing
  for about 108,000 of 277,000 calls (95,000 in v0.64.14), and 45,000 had a
  wrong link (146,000 in v0.64.14). A new index of the same files misses 91,000
  and has 45,000 wrong links, in both versions. In the source of the Spring
  Framework, after a switch from v5.3.39 to v6.2.0, the right link was missing
  for 90,000 of 241,000 calls (81,000 in v0.64.14, 87,000 in a new index), and
  103,000 had a wrong link (236,000 in v0.64.14, 56,000 in a new index). So
  `get_callers` and `find_usages` can be incomplete, and the answer does not
  always say so. In a Go project, a restart helps if `git status` lists nothing,
  not even untracked files: the type check then runs again and brings back the
  links that it finds. That is not every link that is missing. With uncommitted
  changes, use the start command from the next point. The type check runs again
  at that start. Package lists that change with the switch, such as
  `package.json` or `yarn.lock`, are read only when the repository is indexed in
  full again, as in v0.64.14.

  The same rule concerns the upgrade itself. TOML and YAML files are read again
  once, and then the external packages that `Cargo.toml`, `pyproject.toml` and
  `pnpm-lock.yaml` in the root of the repository name are missing.
  `search_symbols` no longer finds these packages with their versions,
  `analyze` with `kind=external_calls` does not list them, and in a Cargo
  workspace the links from the workspace to its members are missing. In v0.64.14,
  that happens whenever you save one of these files. In our tests, calls, imports
  and the other links between your own files were not affected. To get the
  packages back, index the repository again:
  `gortex call index_repository --index <folder> --arg path=<folder>`.

  While Gortex is still taking in a large branch switch, more callers can be
  missing. During that time, the answer says `freshness.complete: false`; ask
  again a little later. `gortex daemon status` already says `ready`, so go by
  the answer.

  If many much-used files disappear and come back, for example by a branch
  switch and back, some certain calls stay open or lead to another method. In a
  test with 40 such files, about 3 to 4% of the certain calls were missing
  afterwards in a C# project, and 11 to 15% in a Java project; with v0.64.14 it
  was 4 to 5% and 13 to 14%. They do not come back by themselves, and a restart
  does not always help. To get them back, index the repository again:
  `gortex call index_repository --index <folder> --arg path=<folder>`. In
  projects with 7,000 to 11,000 files, that took about 10 to 30 minutes. If the
  command ends after 15 minutes with a message about its deadline, the work goes
  on in the background.
- **Go links after a save or a branch switch** (#2709). After a Go file has
  changed, some links from that file are missing until the Go check has run
  again: uses of variables, types and fields, and some calls. Calls, arguments
  and references in other files are not affected by this. A normal restart does
  not always run the check again. To run it, start the daemon once like this:

  ```sh
  gortex daemon stop
  GORTEX_WARMUP_FORCE_ENRICH=1 gortex daemon start --detach
  ```

  It then runs the full check for all tracked repositories, in every language
  that has one, which can take a while. `gortex daemon status` shows the
  progress. This brings back all the links that come from the Go check. Written
  like this, the variable counts for this start only. If you set it somewhere
  else, remove it afterwards. Otherwise the check runs at every start. If Gortex
  runs as a background service, this start is outside the service. When the check
  is done, run `gortex daemon stop` and start the service again with the last
  command for your system under
  [A background service](#a-background-service-that-starts-another-gortex-binary).
  v0.64.14 has the same limit.
- **Common Go method names after a branch switch.** After a branch switch in a
  Go project, a small share of the calls of common method names such as `Error`,
  `Set` or `Close` can still point to the method that was the only one of that
  name on the other branch.
  `gortex call index_repository --index <folder> --arg path=<folder>` builds the
  index again.
- **Data-flow links after a function changes** (#2776). The upgrade itself does
  not cause this. It shows later, when your code changes, for example after a
  `git pull`. It is about files that call a changed function and did not change
  themselves:

  - If the function only got other parameters, the arguments still lead to the
    right parameter. The link from the function's result to the variable that
    receives it is missing.
  - If the function was removed or renamed, the links of its arguments and of its
    result are both missing. They stay missing even if the function comes back.

  `flow_between` and `taint_paths` can then find fewer paths, or none. The calls
  themselves are right, so `get_callers` and `find_usages` are not affected.

  To bring the links back, change some code in the calling file and save it. A
  comment alone is not enough, and a restart does not help. For many files, index
  the repository again:

  ```sh
  gortex call index_repository --index /path/to/the/repository \
    --arg path=/path/to/the/repository
  ```

  In rare cases, saves that overlap have the same effect.
- **Uses of a Go field after its type moved to another file** (#2736, #3027).
  When the type is back, Gortex looks up the uses of its fields again. A use can
  still be missing, or be listed at another field, in these cases:

  - It is in another package, and that package has a struct of its own with a
    field of that name.
  - It is in another package, and a third package has a type of the same name with
    that field. Here, a new index can be wrong too.
  - It is an argument or a return value, and exactly one function or method in the
    repository has the name of the field.
  - The name of the field is very common, such as `err` or `ctx`. That is 0.3 to
    1.4% of the fields in the projects we looked at.

  Another save, a commit or a restart does not bring these uses back. #3027
  stays open for these cases. Until it is solved, index the repository again:

  ```sh
  gortex call index_repository --index /path/to/the/repository \
    --arg path=/path/to/the/repository
  ```

  This takes about as long as the first index, also if nothing is wrong. Wait
  until the command returns: until then, answers can be incomplete or say
  `not found`, as in v0.64.14, but for a shorter time. So do not run it just in
  case. The command waits for up to 15 minutes. After that it ends with an error,
  but the index still runs to its end. To change the limit, set
  `GORTEX_MCP_LONG_TOOL_TIMEOUT` in the environment of the daemon.
- **Calls to a new Go function.** In a linked worktree, a call to a Go function in
  another package can be missing if the calling file was saved before the function
  existed; `find_usages` may then call the function likely unused, as v0.64.14 did
  too. Change the calling file and save it again, or commit your changes, and the
  call is listed.
- **Calls you have just written, in Java and Ruby.** If several classes have a
  method of that name, a new call to it stays open after the save. `find_usages`
  and `get_callers` do not list it, but count it in `name_only_candidates`.
  v0.64.14 linked it to the first class with such a method, so it could be listed
  for the wrong class. If only one class has the name, the call is linked at once.
  Calls that were already linked keep their links. `gortex daemon restart` links
  the new calls whose class the type check can tell. This is tried in Java only.
  In Kotlin and Scala, such calls can stay open even in a new index, as in
  v0.64.14.
- **Another declaration with an existing name** (#3029). When an edit adds
  another function, method or field with a name that already exists, Gortex looks
  up the links to that name in the changed files again. That includes links that
  the type check had confirmed, which v0.64.14 kept. Some of them can then become
  uncertain, stay open, or lead to another declaration of that name, for example
  to a method of your project instead of a function in another module. The same
  can happen when you switch to another branch and back.

  `find_usages` and `get_callers` can then list fewer places. Uncertain ones are
  counted in `heuristic_suppressed`, and open ones usually in
  `name_only_candidates`; see
  [weak matches](#usages-and-callers-leave-out-weak-matches). A link that leads to
  another declaration is not marked.

  Saving the files again does not help. The issue is open and planned for
  v0.64.16. Until then, index the repository again:

  ```sh
  gortex call index_repository --index /path/to/the/repository \
    --arg path=/path/to/the/repository
  ```
- **Rare orders of saves in Rust.** Calls to a type can stay open, or lead to
  another type with a method of that name, in these cases:
  - A type moves to a new file, and the new file is deleted before the old one is
    back.
  - A type moves, and its old file is deleted before the new one is saved. Calls
    through a trait bound, such as `T: Job`, then stay open.
  - A type without fields is edited while it moves. Calls through a value can then
    stay open until their own file is saved.
  - A type moves, and its old file is saved before the new one. Calls on a value
    whose type Gortex does not know, such as `x.contains(…)`, can then be linked
    to the only other method of that name in the project, and stay there. v0.64.14
    does this too, for more calls.
  - Two types in one file whose only method is `new()` are exchanged in one save.
  - `lib.rs`, with a line such as `pub use a::Settings as Config`, is saved later
    than the file of the type.
  - The file of a type is gone for a moment, and another type has the same name
    and the same methods, for example in another crate. Calls can then lead to
    that type and stay there, even after you save the calling file, as in
    v0.64.14.
  - In a linked worktree, the old file is back before the new one is gone. Calls
    such as `crate::a::Config::new()` then stay open, as in v0.64.14.

  Index the repository again with the command from the previous point. Calls that
  use the new name from a `pub use … as …`, such as `Config::new()`, stay open
  even then, as in v0.64.14.
- **Other open calls in Rust:**
  - A function of another crate that is passed as a value with its path, as in
    `.map(window::close)`, has no link (#3264). v0.64.14 linked it if no other
    function in the project had that name. Calls such as `window::close()` are
    not affected.
  - Calls on a value inside `Box`, `Arc` or a wrapper type stay open. v0.64.14
    linked some of them by the name alone, after a restart with changed files.
  - If the calling crate gives a dependency another name, as with
    `db = { package = "lemon_db", … }`, a function imported with `use db::…::f`
    stays open, in a new index too. The same call through the crate's own name is
    linked. In a new index, v0.64.14 leaves both open.
  - If only a `pub use` line changes in a file between the caller and the
    function, calls keep their old target until their own file is saved.
  - If two `pub use` lines give one name to two things, one for each feature,
    calls through that name can stay open.
  - If a struct has a field and a method of the same name, calls through the field
    can be open after a save, as in v0.64.14.
- **Go calls into another repository of the workspace.** v0.64.14 often left calls
  open if they lead to a package in the root folder of another tracked repository,
  or to a repository that is tracked under another name. Now they are linked
  (#2857). If the type of the value is not known at the call, Gortex takes the
  first method of that name in the imported repository. So `find_usages` and
  `get_callers` can list a call for the wrong method if several methods there have
  the same name. Such links have the origin `text_matched`; check the line in the
  source before you rely on them. For packages in subfolders, v0.64.14 does this
  too.
- **Go test files: callers can be missing.** If several types have a method of the
  same name, a call in a `_test.go` file stays open when Gortex does not know the
  type of the value. Examples are a parameter of a function literal, as in
  `func(log *Logger) { log.Info("") }`, and a value that a function returned.
  v0.64.14 linked such calls to the first method of that name, right or wrong.
  You can see it in `find_usages`: it counts open calls of the same name in
  `name_only_candidates`.

  The reason is that the Go type check leaves out test files. To have them checked
  too, start the daemon with a variable, and then index the repository again:

  ```sh
  gortex daemon stop
  GORTEX_GO_TYPES_TESTS=1 gortex daemon start --detach
  gortex call index_repository --index /path/to/the/repository \
    --arg path=/path/to/the/repository
  ```

  Indexing takes longer with it. The start alone changes nothing in an index that
  is ready. Set the variable at every start: when the repository is indexed again
  without it, these calls are open again. If your AI client starts the daemon
  through `gortex mcp`, set it in the environment of that client.

  `gortex daemon install-service` does not take this variable over. On macOS, add
  it to the service yourself, and again each time after `install-service`:

  ```sh
  plutil -insert EnvironmentVariables.GORTEX_GO_TYPES_TESTS -string 1 \
    ~/Library/LaunchAgents/com.zzet.gortex.plist
  launchctl bootout gui/$(id -u)/com.zzet.gortex
  launchctl load -w ~/Library/LaunchAgents/com.zzet.gortex.plist
  ```

  On Linux, run `systemctl --user edit com.zzet.gortex.service` and add these
  lines. Then run `systemctl --user restart com.zzet.gortex.service`:

  ```ini
  [Service]
  Environment=GORTEX_GO_TYPES_TESTS=1
  ```

  After that, index the repository again with the command above.
- **Python calls on a value whose type is not known**, such as
  `session.query(User).all()`, can stay open if several classes have a method of
  that name. v0.64.14 linked some of these calls by the name alone, right or
  wrong. `find_usages` and `get_callers` count them in `name_only_candidates`, and
  `min_tier:"text_matched"` lists up to 200 of them. For a common name such as
  `all`, that is only a part: search for `.all(` as text to see every place.
- **A class gets another parent.** If you change only the parent of a class and
  save, calls in other files stay on the method of the old parent, also after you
  save those files or restart the daemon. We saw this in Java, C# and Python;
  v0.64.14 is wrong there too. Until you index the repository again,
  `get_class_hierarchy` shows a Java class without a parent; for that, a restart
  is enough. This command puts everything right:

  ```sh
  gortex call index_repository --index /path/to/the/repository \
    --arg path=/path/to/the/repository
  ```
- **Classes that disappear from their file and come back** (#3036). This happens
  for example when you undo an edit, or switch to a branch where the file does not
  have the class, and back. While the class is gone, calls and uses can move to
  another class, function or method of the same name. They stay there when the
  class is back. `find_usages` and `get_callers` then list too few places for the
  class, and too many for the other one.

  v0.64.14 does this too, for more of them. In v0.64.15 nearly all links come back
  in C# and JavaScript. In Python, TypeScript, Java, Kotlin, Dart and PHP, many
  can stay lost, above all for a class that shares its name, or the names of its
  methods, with others.

  A branch switch that moves a class to another file can have the same effect if
  Gortex handles the deletion before it reads the new file. Calls on objects of
  the class, such as `sb.toString()`, can then lead to another method with that
  name and stay there. This is an old fault too.

  Saving the calling files is not a reliable way to repair it, and a restart
  repairs only some of the calls. Until #3036 is solved, index the repository
  again:

  ```sh
  gortex call index_repository --index /path/to/the/repository \
    --arg path=/path/to/the/repository
  ```

  If it happens in a linked worktree, the calls come back there on their own in
  Python and TypeScript. The other languages are not tested there.

  If the whole file disappears and comes back, the calls are linked again in
  JavaScript and TypeScript, and in Python if at most five files import it. If
  more do, calls can stay open there until the importing files are saved.

  In Python and PHP, the links for the import of the class stay missing too, as
  in v0.64.14.
- **Links in files that used a deleted file.** When a file is deleted, moved or
  renamed, also by a branch switch, every file that used it is read again. These
  files can then lose links to other code as well, although that code did not
  change. v0.64.14 does this too. In a PHP and a Python project, it filled more of
  the gaps with guesses by name, many of them wrong; v0.64.15 leaves more of them
  open. For a few much-used methods, most callers can be missing. So
  `find_usages` and `get_callers` can list fewer callers than v0.64.14 did. The
  command from the previous point brings these links back; in Java, some calls can
  stay without a link after it, as in v0.64.14. A restart, a commit or another
  save of those files is not a reliable way.
- **Adding or removing an overriding method in C#.** Most calls of the method are
  right after about half a second; in v0.64.14, many of them never moved to the
  new method. Other links of the saved file can take longer than before: in a
  project with 6,700 files, up to 7 seconds instead of 3.
- **Many files changed at once.** In a linked worktree, more than 32 files that
  change at once are read one after the other. In a project with 100,000 symbols,
  40 files take about 35 seconds and 100 files about a minute, against 2 seconds
  for 30 files. In Hugo, 30 files took 6 to 45 seconds; in the slow cases most of
  that was the Go type check (32 and 39 seconds). v0.64.14 behaves in the same way.
- **Deleting a folder that much of a Rust project uses** can keep the daemon busy
  for more than a minute. In clap, 20 such files took about 87 seconds on a Linux
  machine with 4 processors, against 132 to 139 in v0.64.14. After they were
  restored, it took another 12 to 13 seconds.
- **Calls through a macro in C and C++.** After you change a C or C++ file and save
  it, the calls that it makes through a macro from another file can be missing from
  `find_usages` and `get_callers`, without a hint. A commit does not bring them
  back. Index the repository again:

  ```sh
  gortex call index_repository --index /path/to/the/repository \
    --arg path=/path/to/the/repository
  ```

  When the command ends, the links are back; if it ends with a message about its
  deadline, the work still goes on in the background. For redis, that took about
  half a minute on a Mac; the command
  [has up to 15 minutes](#long-tool-calls-get-15-minutes).
  It helps until the next save of that file. v0.64.14 behaves in the same way.
- **Views of a change to `go.mod`** (#2696). In the view of a worktree or
  branch that changes `go.mod`, some data-flow links that start at built-in or
  library functions can be missing.
- **Smaller gaps in links:**
  - In Go, a call through a value whose type comes from another module can be open
    after a save, until the file with the call is saved.
  - If a Python repository is indexed for the first time while an imported file is
    missing, calls into that file stay open after you add it, until the importing
    file is saved, as in v0.64.14.
  - In Scala and Dart, a line inserted above an overload can leave calls to it
    from other files open, as in v0.64.14.
  - Impact can miss a type that is used only as a parameter type in another
    file, if no language server has confirmed the link (#2523).
  - Data-flow links between two repositories are lost when the repository they
    start in is rebuilt, until the other one's files are read again (#2733).
  - In views of worktrees and branches, imports through aliases such as
    SvelteKit's `$lib` stay open if the `tsconfig.json` extends a file that Git
    ignores. The answers say so. Generated configs that are listed under
    `references`, as in newer Nuxt versions, are not recognized yet (#2476).
- **Untracking a very large folder without Git** takes a while (#2463). In a test
  with 365,000 symbols on a Linux machine with 4 processors, it took about 90
  seconds. Edits and symbol search in other repositories kept working, but
  callers of code that was edited meanwhile appeared only when the removal was
  done. If you cancel the command, the folder stays tracked and complete. A Git
  repository is removed in the background, in small steps.
- **Two checkouts with the same name** (#2818). If the configuration is reloaded
  before the daemon has loaded a tracked checkout, for example right after a
  start, another checkout with the same name can take over that name. The index
  of the first checkout then has to be built again. Source files are not
  touched. To avoid this, give each checkout its own `name` before you add it.
  Do not change the `name` of a checkout that is already tracked: after the next
  restart, requests about it can fail (#2837). Setting the old name again and
  restarting repairs that. For a new name, run `gortex untrack <path> --confirm`
  and then `gortex track --name <new name> <path>`. This indexes the checkout
  again, and its notes and memories are then found only under the old name.
