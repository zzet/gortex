#!/bin/bash
# Prints the files that the check "a commit while an agent goes on saving" picks in this commit of the project, so that later runs can use the
# same ones by name. Nothing is measured here.
set -uo pipefail
new=$(git rev-parse HEAD^)
git worktree add -q --detach "$RUNNER_TEMP/tree" "$new" || exit 1
python3 - "$RUNNER_TEMP/tree" <<'PY'
import json, pathlib, subprocess, sys
tree = pathlib.Path(sys.argv[1])
listed = subprocess.run(['git', 'ls-files', 'internal'], cwd=tree, check=True, capture_output=True, text=True).stdout.split('\n')
for small, sizes in ((True, (3, 8)), (False, (5, 40))):
    names = [n for n in listed if n.endswith('.go') and not n.endswith('_test.go') and 'testdata/' not in n]
    names = [n for n in names if not small or n.startswith(('internal/daemon/', 'internal/config/'))]
    names = sorted(n for n in names if (tree / n).read_bytes().count(b'\n') >= 80 and not any(w in (tree / n).read_bytes() for w in (b'Code generated', b'import "C"')))
    edited = names[len(names) * 12 // 13]
    others = [n for n in names if n != edited]
    for size in sizes:
        chosen = list(dict.fromkeys(others[k * len(others) // (size - 1)] for k in range(size - 1)))
        print('FILES', json.dumps([size, edited, chosen]))
PY
echo "RESULT done"
