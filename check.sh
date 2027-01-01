#!/bin/bash
set -euo pipefail
base=4e84d51cbba24ecf71caae4b3d524500a94c8c88
head=742a77598c98b6584094e6a5ddb91e5eb28677ca
git fetch -q origin +refs/pull/3683/head:refs/remotes/pr/3683
test "$(git rev-parse refs/remotes/pr/3683)" = "$head"
dir="$RUNNER_TEMP/skill-workflow-check"
mkdir -p "$dir"
go install github.com/rhysd/actionlint/cmd/actionlint@v1.7.11
lint="$(go env GOPATH)/bin/actionlint"
"$lint" -version | grep -Fx v1.7.11
command -v shellcheck
for name in before after; do
  if [ "$name" = before ]; then commit=$base; else commit=$head; fi
  git show "$commit:.github/workflows/skill-drift.yml" > "$dir/$name.yml"
  status=0
  "$lint" "$dir/$name.yml" > "$dir/$name.log" 2>&1 || status=$?
  test "$status" = 1
  grep 'SC2129:style' "$dir/$name.log" | sed -E 's#^.*\.yml:[0-9]+:[0-9]+: ##' > "$dir/$name.findings"
  test "$(wc -l < "$dir/$name.findings" | tr -d ' ')" = 1
  test "$(grep -c '\[shellcheck\]' "$dir/$name.log")" = 1
  "$lint" -shellcheck='' "$dir/$name.yml"
done
cmp "$dir/before.findings" "$dir/after.findings"
printf '%s\n' 'RESULT same pre-existing shell style finding, both workflow structures valid'
