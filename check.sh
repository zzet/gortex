#!/bin/bash
# What do three versions make of the calls in the new test, after a save that adds a declaration of the same name? v0.64.14, the release branch before the change and the commit under test.
# Only rows are printed (lines "ROW <version> <case>/<entry> <the calls of Use afterwards>"); they are read, not judged.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); D=internal/indexer; T=$D/added_declaration_confirmed_test.go; OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"
git show "$CHANGE:$T" > "$OUT/test.go" || { echo "RESULT BAD no test"; exit 1; }
python3 - "$OUT/test.go" <<'PY' || { echo "RESULT BAD the test isn't as expected"; exit 1; }
import sys
f=sys.argv[1]; s=open(f).read()
i=s.find('\n// Other languages have ways to mean')
if i>0: s=s[:i]
a='\t\t\t\t\trequire.Equal(t, tc.after, calls())\n'
assert s.count(a)==1
s=s.replace(a,'\t\t\t\t\tt.Logf("ROW %s/%s | before %s | expected %q | got %q", tc.name, entry, tc.before, tc.after, calls())\n')
open(f,'w').write(s)
PY
for v in 85e60290d5f1f037658b09d5a66ab7f14fa072eb "$CHANGE" 9c9e5c224a63a3d6104ede376fc38ddbf76a17e2; do
  git cat-file -e "$v^{commit}" 2>/dev/null || git fetch -q origin "$v" || { echo "RESULT BAD $v isn't there"; continue; }
  git checkout -q -f "$v" && git clean -fdq $D && cp "$OUT/test.go" $T || { echo "RESULT BAD no files of $v"; continue; }
  go test -v -count=1 -timeout=20m -run '^TestAddedDeclarationKeepsConfirmedCalls$' ./$D/ > "$OUT/last.txt" 2>&1; echo "== ${v:0:9} exit $?"
  grep -oE 'ROW .*' "$OUT/last.txt" | sed "s/^ROW/ROW ${v:0:9}/"
  grep -q 'ROW ' "$OUT/last.txt" || tail -n 40 "$OUT/last.txt" | cut -c1-300
  grep -E '^ *--- FAIL|Error:' "$OUT/last.txt" | head -20
done
echo "RESULT the end is reached; the ROW lines are the answer"
