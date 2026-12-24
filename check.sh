#!/bin/bash
# Can a commit without #2802 be made from the commit under test? Only git, nothing is built but the packages of the result.
set -uo pipefail
LAYOUT=internal/graph/store_sqlite/schema_version.go
has_it() { git show "$1:$LAYOUT" 2>/dev/null | grep -q '^const edgeTextsOnceSchemaVersion = '; }
no_base() { echo "RESULT BAD no base: $1"; exit 1; }
has_it 'HEAD^' || { echo "RESULT BAD the commit under test does not have the compact layout (#2802)"; exit 1; }
# the base is the commit under test without #2802. No such commit exists, because the last fixes were merged on top of #2802. So it is made here: main as it was in the last
# commit that differed from it only by #2802, and on it every merge that came later. A merge that doesn't fit onto main changes the layout's own code: it is left out and named.
WITH=8a119fb592a9bf4d445ada4f3a1de3f4f82c717f WITHOUT=96f40d0dfdebcbf55f1d92342a4e06420215e1b2
for c in $WITH $WITHOUT; do git merge-base --is-ancestor $c 'HEAD^' || no_base "$c is not part of the commit under test"; done
git rev-list --first-parent 'HEAD^' | grep -q "^$WITH" || no_base "$WITH is not in the first line of the history"
as_commit() { git -c user.name=check -c user.email=check@example.invalid commit-tree "$1" -p "$2" -m "$3"; }
BASE=$WITHOUT
for c in $(git rev-list --first-parent --reverse "$WITH..HEAD^"); do
  before=$(git rev-parse "$c^1"); other=$(git rev-parse -q --verify "$c^2" || echo "$c"); name=$(git log -1 --format=%s "$other" | cut -c1-100)
  if tree=$(git merge-tree --write-tree --messages --merge-base="$(git merge-base "$before" "$other")" "$BASE" "$other"); then
    BASE=$(as_commit "$(echo "$tree" | head -1)" "$BASE" "$name"); echo "in the base: ${other:0:9} $name"
  else echo "LEFT OUT of the base: ${other:0:9} $name"; echo "$tree" | grep '^CONFLICT' | cut -c1-170 | sed 's/^/   /'; fi
done
has_it "$BASE" && no_base "it still has the compact layout"
echo "base: the commit under test without #2802, $(git diff --shortstat "$BASE" 'HEAD^')"
echo "files that differ although #2802 did not change them: $(comm -13 <(git diff --name-only $WITHOUT $WITH | sort) <(git diff --name-only "$BASE" 'HEAD^' | sort) | tr '\n' ' ')"
git worktree add -q --detach /tmp/base-src "$BASE" && cd /tmp/base-src && if go build -trimpath -o /tmp/base-gortex ./cmd/gortex/ 2>/tmp/build.txt && go vet ./internal/graph/store_sqlite ./internal/indexer 2>>/tmp/build.txt; then echo "RESULT the base builds"; else echo "RESULT BAD the base does not build"; head -40 /tmp/build.txt; exit 1; fi
