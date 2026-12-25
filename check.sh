#!/bin/bash
# Go field uses that name a receiver type which the repository doesn't declare: they must stay open instead of going to another type's
# field or method. Compiles the change, runs its tests with the race detector (5 times), runs them again without the change, go vet and the
# linter. All tests of the resolver passed with the same internal/resolver/resolver.go in the run before this one (field-uses-2), whose
# test of the move asked for a link that the parser doesn't make (`x := b.Size`); only that test file differs.
# Rule, written before the run: every "RESULT" line has to say ok. Without the change the tests of the move and of the undeclared type
#   must fail, and the test of the types from other packages must pass, because those links are right today.
# For information only: the same tests with the rule one step earlier (before "field of a type of that name in any folder").
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1; F=internal/resolver/resolver.go
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
clock() { printf '%dm%02ds' $((SECONDS / 60)) $((SECONDS % 60)); }
[ "$(git rev-parse HEAD^^)" = $BASE ] || { say "BAD the change is not one commit on $BASE"; exit 1; }
grep -q 'func (r \*Resolver) goReceiverInReach' $F || { say "BAD the change is not in there"; exit 1; }
show() {
  echo "--- which"; grep -E '^ *--- (FAIL|PASS|SKIP)' "$OUT/last.txt" | sed -E 's/ \([0-9.]+s\)//' | sort | uniq -c | head -n 120
  echo "--- what"; grep -nE '^FAIL|^panic|^fatal error|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:|_test\.go:[0-9]+:|Error Trace:|Error:|Messages:|expected|actual|^ *[+-] ?\(string\)|^ *[+-] |no edge|no link|want' "$OUT/last.txt" | cut -c1-330 | head -n "${1:-160}"
}
passes() {
  local what=$1; shift
  if "$@" >"$OUT/last.txt" 2>&1; then say "ok   $what ($(clock)): $(grep -c '^ *--- PASS' "$OUT/last.txt") passed, $(tail -n 1 "$OUT/last.txt" | cut -c1-120)"
  else say "BAD  $what ($(clock))"; failed=1; show 260; echo "--- end of the output"; tail -n 40 "$OUT/last.txt" | cut -c1-600; fi
}
MOVE='^(TestFieldUsesFollowATypeToAnotherFile|TestWorktreeFieldUsesFollowATypeToAnotherFile|TestFieldReferenceNeedsItsReceiverTypeDeclared)$'
OTHER='^TestFieldUsesOfTypesFromOtherPackages$'
echo "change under test: $CHANGE on $BASE"
mapfile -t files < <(git diff --name-only --diff-filter=d $BASE "$CHANGE" -- '*.go'); printf 'changed: %s\n' "${files[@]}"
passes "it compiles" go build -trimpath -o "$OUT/gortex" ./cmd/gortex/
unformatted=$(gofmt -s -l "${files[@]}")
if [ -z "$unformatted" ]; then say "ok   gofmt"; else say "BAD  gofmt $unformatted"; gofmt -s -d $unformatted; failed=1; fi
passes "the tests of the move and of the undeclared type, 5 times" go test "${RACE[@]}" -v -count=5 -timeout=20m -run "$MOVE" ./internal/resolver/ ./internal/indexer/
passes "the test of the types from other packages, 5 times" go test "${RACE[@]}" -v -count=5 -timeout=20m -run "$OTHER" ./internal/indexer/

cp $F "$OUT/resolver.go"; git show $BASE:$F > $F
go test "${RACE[@]}" -v -count=1 -timeout=20m -run "$MOVE" ./internal/resolver/ ./internal/indexer/ > "$OUT/last.txt" 2>&1; rc=$?
n=$(grep -cE '^--- FAIL: (TestFieldUsesFollow|TestWorktreeFieldUsesFollow|TestFieldReferenceNeeds)' "$OUT/last.txt")
if [ $rc != 0 ] && [ "$n" = 3 ]; then say "ok   without the change all 3 tests fail ($(clock))"; else say "BAD  without the change $n of 3 tests fail, exit code $rc ($(clock))"; failed=1; fi
show 60
passes "without the change, the test of the types from other packages" go test -v -count=1 -timeout=20m -run "$OTHER" ./internal/indexer/

# the rule one step earlier
python3 -I - "$OUT/resolver.go" $F <<'END_OF_PATCH' || { say "BAD the second version can't be made"; exit 1; }
import sys
s = open(sys.argv[1]).read()
a, b = s.index("	// The passes below don't look at the receiver type. When a Go file names one\n"), s.index('	// Pass 3: caller is a method on type T, prefer a same-T field.\n')
block, s = s[a:b], s[:a] + s[b:]
at = '		// Pass 2: exact-receiver-type field, any directory.\n'
assert s.count(at) == 1
open(sys.argv[2], 'w').write(s.replace(at, '	}\n' + block + '	if receiverType != "" {\n' + at))
END_OF_PATCH
gofmt -l $F; go vet ./internal/resolver/ || say "BAD the second version doesn't compile"
go test -v -count=1 -timeout=20m -run "${MOVE%)\$}|TestFieldUsesOfTypesFromOtherPackages)\$" ./internal/resolver/ ./internal/indexer/ > "$OUT/last.txt" 2>&1
echo "INFORMATION with the rule one step earlier: $(grep -c '^ *--- FAIL' "$OUT/last.txt") FAIL lines ($(clock))"; show 60
cp "$OUT/resolver.go" $F; [ -z "$(git status --porcelain -- internal)" ] || { say "BAD the files are not as in the commit again"; exit 1; }

[ "$(git rev-parse HEAD:$F)" = bd7f04d805af877cb90ea9be85dec4c1684810f8 ] || say "BAD the resolver is not the one of the run before"
passes "go vet" go vet ./internal/resolver/ ./internal/indexer/
url=https://github.com/golangci/golangci-lint/releases/download/v2.14.0 tar=golangci-lint-2.14.0-linux-amd64.tar.gz
(mkdir -p "$OUT/lint" && cd "$OUT/lint" && curl -sSfLO $url/$tar && curl -sSfLO $url/golangci-lint-2.14.0-checksums.txt &&
  grep " $tar\$" golangci-lint-2.14.0-checksums.txt | sha256sum -c - && tar xzf $tar --strip-components=1)
passes "golangci-lint" "$OUT/lint/golangci-lint" run --timeout=20m ./internal/resolver/ ./internal/indexer/
U=$RUNNER_TEMP/up; mkdir -p $U/bin; fail() { say "BAD $1"; failed=1; }
mkdir -p $U/truth
cat > $U/truth/main.go <<'END_OF_TRUTH'
// Command truth prints what every selected field and method of a project is, according to the Go type checker.
package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

func main() {
	root, err := filepath.EvalSymlinks(os.Args[1])
	if err != nil {
		panic(err)
	}
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadSyntax, Dir: root, Tests: true}, "./...")
	if err != nil {
		panic(err)
	}
	inside := func(file string) string {
		if rel, err := filepath.Rel(root, file); err == nil && !strings.HasPrefix(rel, "..") {
			return rel
		}
		return "-"
	}
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	bad, files := 0, map[string]bool{}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			if bad++; bad <= 5 {
				fmt.Fprintln(os.Stderr, "package with errors:", p.ID, p.Errors[0])
			}
		}
		for _, f := range p.Syntax {
			file := inside(p.Fset.Position(f.Package).Filename)
			if file == "-" {
				continue
			}
			files[file] = true
			imports, dots := map[string]bool{}, map[string]bool{}
			for _, i := range f.Imports {
				path, _ := strconv.Unquote(i.Path.Value)
				if i.Name != nil && i.Name.Name == "." {
					dots[path] = true
				} else {
					imports[path] = true
				}
			}
			emit := func(from ast.Node, name *ast.Ident, of types.Type, embedded bool) {
				obj := p.TypesInfo.Uses[name]
				if obj == nil {
					return
				}
				kind := "other"
				if v, ok := obj.(*types.Var); ok && v.IsField() {
					kind = "field"
				} else if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
					kind = "method"
				}
				where := "type without a name"
				if of != nil {
					if ptr, ok := types.Unalias(of).(*types.Pointer); ok {
						of = ptr.Elem()
					}
					if named, ok := types.Unalias(of).(*types.Named); ok && named.Obj().Pkg() != nil {
						switch path := named.Obj().Pkg().Path(); {
						case path == p.PkgPath || strings.TrimSuffix(p.PkgPath, "_test") == path && !strings.HasSuffix(f.Name.Name, "_test"):
							where = "own package"
						case dots[path]:
							where = "dot import"
						case imports[path]:
							where = "imported package"
						default:
							where = "package that isn't imported"
						}
					}
				}
				if embedded {
					where += ", embedded"
				}
				if strings.HasSuffix(f.Name.Name, "_test") {
					where += ", external test"
				}
				at := p.Fset.Position(obj.Pos())
				fmt.Fprintf(out, "%s\t%d\t%d\t%s\t%s\t%s\t%d\t%s\n", file, p.Fset.Position(from.Pos()).Line, p.Fset.Position(name.Pos()).Line, name.Name, kind, inside(at.Filename), at.Line, where)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if s := p.TypesInfo.Selections[n]; s != nil {
						emit(n, n.Sel, s.Recv(), len(s.Index()) > 1)
					}
				case *ast.CompositeLit:
					for _, e := range n.Elts {
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							if key, ok := kv.Key.(*ast.Ident); ok {
								if v, ok := p.TypesInfo.Uses[key].(*types.Var); ok && v.IsField() {
									emit(key, key, p.TypesInfo.TypeOf(n), false)
								}
							}
						}
					}
				}
				return true
			})
		}
	}
	fmt.Fprintf(os.Stderr, "type check of %s: %d packages, %d with errors, %d files\n", filepath.Base(root), len(pkgs), bad, len(files))
}
END_OF_TRUTH
printf 'module truth\n\ngo 1.26\n\nrequire golang.org/x/tools v0.54.0\n' > $U/truth/go.mod
gofmt -l $U/truth; (cd $U/truth && go mod tidy 2>&1 | tail -2 && go build -o $U/bin/truth .) || fail "the type check program can't be built"
git init -q $U/zap && git -C $U/zap fetch -q --depth 1 https://github.com/uber-go/zap fcf8ee58669e358bbd6460bef5c2ee7a53c0803a && git -C $U/zap checkout -q FETCH_HEAD && $U/bin/truth $U/zap > $U/zap.tsv
echo "INFORMATION type check program on zap: $(wc -l < $U/zap.tsv) lines"; cut -f5,8 $U/zap.tsv | sort | uniq -c | sort -rn | head -20; head -5 $U/zap.tsv
say "VERDICT $([ $failed = 0 ] && echo GREEN || echo RED)"; exit $failed
