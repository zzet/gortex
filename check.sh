#!/usr/bin/env bash
# The daemon finds a new worktree while `git worktree add` still writes it.
# Its index is repaired once it is there, so that later looks are fast.
#   part 1  the new tests, with the change and without each piece of it, the
#           linter, and a running daemon with a real `git worktree add` in a
#           repository with 40,000 files: v0.64.14, without and with the change
#   part 2  every indexer test of a file about starting, parking or closing
#           what looks after a worktree
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
export CGO_CFLAGS="${CGO_CFLAGS:--O2 -g -fno-strict-aliasing}" CGO_CXXFLAGS="${CGO_CXXFLAGS:--O2 -g -fno-strict-aliasing}"
flags=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
dir=internal/indexer
fix=$(git rev-parse HEAD^)
base=$(git rev-parse "$fix^")
part=${PART:-1}
tmp=$(mktemp -d)
bad=0
result() { # result <ok|BAD> <text> <log>
	echo "RESULT $1 $2"
	[ "$1" = ok ] && return
	bad=1
	grep -E '^ *--- FAIL|^panic:|DATA RACE|^FAIL' "$3" | head -n 40
	grep -E -B 60 -A 3 '^--- FAIL|^panic:|DATA RACE' "$3" | grep -vE '^=== |^ *--- (PASS|SKIP)' | cut -c1-600 | head -n 400
	tail -n 15 "$3" | cut -c1-600
}
run() { # run <binary> <log> <test flags>...
	local bin=$1 log=$2
	shift 2
	(cd "$dir" && "$bin" -test.v -test.timeout 70m "$@") > "$log" 2>&1
	echo $? > "$log.code"
}
gotest() { # gotest <package> <log> <pattern>
	go test "${flags[@]}" -v -timeout 30m -run "$3" "./$1" > "$2" 2>&1
	echo $? > "$2.code"
}
passed() { # passed <text> <log> <least number of passed tests>
	local n
	n=$(grep -c '^--- PASS' "$2")
	if [ "$(cat "$2.code")" = 0 ] && [ "$n" -ge "$3" ]; then
		result ok "$1: $n passed" "$2"
	else
		result BAD "$1: exit $(cat "$2.code"), $n passed" "$2"
	fi
}
fails() { # fails <text> <log> <test> <reason in the log>
	if grep -qE "^--- FAIL: $3 \(" "$2" && grep -qF -- "$4" "$2"; then
		result ok "without $1: $3 fails with \"$4\"" "$2"
	else
		result BAD "without $1: $3 does not fail with \"$4\"" "$2"
	fi
}
names() { # names <test file>...
	cat "$@" | grep -oE '^func Test[A-Za-z0-9_]+\(t ' | sed -E 's/^func (.*)\(t $/\1/' | sort -u
}
pattern() { # pattern < names
	echo "^($(paste -sd'|' -))\$"
}
build() { # build <binary>
	go test "${flags[@]}" -c -o "$1" "./$dir" > "$tmp/build" 2>&1 || { result BAD "build of $(basename "$1")" "$tmp/build"; exit 1; }
}
without() { # without <binary> <text> <replacement>: the change with one condition switched off
	python3 - "$dir/checkout_racy_index.go" "$2" "$3" <<'PY' || exit 2
import sys

path, old, new = sys.argv[1:]
text = open(path).read()
assert text.count(old) == 1, old
open(path, 'w').write(text.replace(old, new))
PY
	build "$1"
	git checkout -q HEAD -- "$dir" || exit 2
}
finish() {
	[ $bad = 0 ] && echo 'RESULT all good' || echo 'RESULT something failed'
	exit $bad
}

git log -1 --format='this fix %H %s' "$fix"
git log -1 --format='base     %H %s' "$base"

if [ "$part" = 2 ]; then
	grep -lE 'racyHeal|RacyIndex|parkCoordinator|capBusy|parkBusy|CloseContext\(|ActivateCheckout\(|activateCheckout\(|coordinatorRegistered\(|LiveCoordinators\(|startCheckoutCoordinator|\.bubble\(t|synctest\.Test|newFamilyFixture\(|newLifecycleFixture\(' $dir/*_test.go | grep -v performance > "$tmp/found"
	xargs grep -LE '^//go:build .*acceptance' < "$tmp/found" > "$tmp/files"
	# shellcheck disable=SC2046
	names $(cat "$tmp/files") > "$tmp/names"
	echo "$(wc -l < "$tmp/names") tests in $(wc -l < "$tmp/files") files"
	build "$tmp/all"
	for half in 0 1; do
		awk -v half=$half 'NR % 2 == half' "$tmp/names" > "$tmp/names.$half"
		run "$tmp/all" "$tmp/wide.$half" -test.run "$(pattern < "$tmp/names.$half")" &
	done
	wait
	for half in 0 1; do
		log=$tmp/wide.$half
		all=$(wc -l < "$tmp/names.$half")
		pass=$(grep -c '^--- PASS' "$log")
		skip=$(grep -c '^--- SKIP' "$log")
		text="starting, parking and closing, half $((half + 1)): $pass passed, $skip skipped of $((all))"
		if [ "$(cat "$log.code")" = 0 ] && [ $((pass + skip)) = $((all)) ] && [ "$pass" -ge 300 ]; then
			result ok "$text" "$log"
			continue
		fi
		result BAD "$text, exit $(cat "$log.code")" "$log"
		# Alone and three times: does it always fail, or only under load?
		grep -E '^--- FAIL' "$log" | awk '{print $3}' | sort -u | head -n 10 | while read -r test; do
			run "$tmp/all" "$tmp/again" -test.count=3 -test.run "^$test\$"
			echo "again alone: $test passes $(grep -c "^--- PASS: $test " "$tmp/again") of 3"
		done
	done
	finish
fi

git diff --name-only "$base" "$fix" -- '*.go' | xargs gofmt -l > "$tmp/fmt"
[ -s "$tmp/fmt" ] && result BAD 'formatting' "$tmp/fmt" || result ok 'formatting' "$tmp/fmt"
go vet "${flags[@]}" ./internal/gitstate "./$dir" > "$tmp/vet" 2>&1 && result ok 'go vet' "$tmp/vet" || result BAD 'go vet' "$tmp/vet"

late=TestCheckoutCoordinatorHealsAnIndexGitWritesAfterItsStart
fresh=TestRacyIndexRetryLeavesAFreshIndexAlone
limit=TestRacyIndexRetryGivesUpAndSaysWhy
names $dir/checkout_racy_index*_test.go > "$tmp/names"
build "$tmp/all"
without "$tmp/once" 'if obstacle == "" {' 'if true {'
without "$tmp/noquiet" 'if again && time.Since(' 'if false && time.Since('
without "$tmp/noedit" 'if !c.awaitNoEdit(ctx, racyIndexEditWait) {' 'if false {'
run "$tmp/all" "$tmp/1" -test.count=20 -test.run "$(pattern < "$tmp/names")" &
run "$tmp/once" "$tmp/2" -test.run "^($late|$limit)\$" &
run "$tmp/noquiet" "$tmp/3" -test.run "^$fresh\$" &
run "$tmp/noedit" "$tmp/4" -test.run "^$late\$" &
wait
passed 'the repair, 20 times' "$tmp/1" $((20 * $(wc -l < "$tmp/names")))
fails 'other attempts' "$tmp/2" $late 'left the index racily clean'
fails 'the log line' "$tmp/2" $limit 'log lines about the index: []'
fails 'the pause after git' "$tmp/3" $fresh 'another attempt on a fresh index: 1 refreshes, want 0'
fails 'the wait for edits' "$tmp/4" $late 'the index was refreshed while an edit was admitted'
gotest internal/gitstate "$tmp/5" .
passed 'every test of the package that reads the index' "$tmp/5" 150
gotest cmd/gortex "$tmp/6" '^TestStartupCoverageDemandsActivateNoCheckoutBeforeReady$'
passed '24 worktrees without an index' "$tmp/6" 1

# The linter, in the version the CI uses.
version=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml)
name="golangci-lint-$version-linux-amd64"
if (cd "$tmp" && for f in "$name.tar.gz" "golangci-lint-$version-checksums.txt"; do
	curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/$f" || exit 1
done && grep " $name.tar.gz\$" "golangci-lint-$version-checksums.txt" | sha256sum -c - && tar xzf "$name.tar.gz") > "$tmp/lint" 2>&1; then
	"$tmp/$name/golangci-lint" run --timeout=20m ./internal/gitstate/... "./$dir/..." > "$tmp/lint" 2>&1 &&
		result ok "golangci-lint $version" "$tmp/lint" || result BAD "golangci-lint $version" "$tmp/lint"
else
	result BAD 'golangci-lint could not be installed' "$tmp/lint"
fi

cat > "$tmp/repair.py" <<'PY'
"""Three times `git worktree add` while the daemon runs: is each index repaired, when, and what does a look cost?"""
import json, os, pathlib, shutil, socket, statistics, struct, subprocess, sys, time

binary, name, want = sys.argv[1], sys.argv[2], sys.argv[3]
FILES, LIMIT = 40000, 45
root = pathlib.Path.home() / 'repair'
shutil.rmtree(root, ignore_errors=True)
for d in ('home', 'tmp', 'repo'):
    (root / d).mkdir(parents=True)
(root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')
env = {k: v for k, v in os.environ.items() if not k.startswith(('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_'))}
env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
           GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
repo = root / 'repo'


def git(cwd, *a):
    return subprocess.run(['git', *a], cwd=cwd, env=env, check=True, capture_output=True, text=True).stdout


def ready():
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(30)
    try:
        s.connect(str(root / 's'))
        f = s.makefile('rw')
        for m in ({'version': 1, 'mode': 'control', 'client': 'repair-check'}, {'kind': 'status'}):
            f.write(json.dumps(m) + '\n')
            f.flush()
            r = json.loads(f.readline() or '{}')
        return bool(r.get('result'))
    except (OSError, ValueError):
        return False
    finally:
        s.close()


def rehashed(index):
    """How many of the index's entries git hashes on every look; None without an index."""
    try:
        written, data = int(os.stat(index).st_mtime), pathlib.Path(index).read_bytes()
    except FileNotFoundError:
        return None
    n, at = 0, 12
    for _ in range(struct.unpack('>I', data[8:12])[0]):
        modified, size = struct.unpack('>I', data[at + 8:at + 12])[0], struct.unpack('>I', data[at + 36:at + 40])[0]
        n += modified >= written or size == 0
        at += (data.index(b'\0', at + 62) - at + 8) & ~7
    return n


def look(tree):
    times = []
    for _ in range(3):
        start = time.perf_counter()
        git(tree, '--no-optional-locks', 'status', '--porcelain=v2', '-z', '--untracked-files=all')
        times.append(time.perf_counter() - start)
    return statistics.median(times)


for i in range(FILES):
    f = repo / f'data/{i // 100:03d}/{i % 100:02d}.dat'
    f.parent.mkdir(parents=True, exist_ok=True)
    f.write_text(f'{i}\n' * 40)
(repo / 'go.mod').write_text('module example.invalid/repair\n\ngo 1.27\n')
(repo / 'main.go').write_text('package main\n\nfunc main() { println("repair") }\n')
git(repo, 'init', '-q', '-b', 'main')
git(repo, 'add', '-A')
git(repo, 'commit', '-q', '-m', 'files')
out = open(root / 'daemon.txt', 'w')
daemon = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(root / 'store.sqlite')], cwd=root, env=env, stdin=subprocess.DEVNULL, stdout=out, stderr=subprocess.STDOUT)
began = time.time()
while not ready():
    if daemon.poll() is not None or time.time() - began > 300:
        sys.exit(f'RESULT BAD {name}: the daemon did not answer\n' + (root / 'daemon.txt').read_text()[-3000:])
    time.sleep(.2)
subprocess.run([binary, 'track', '--loading-wait', '20m', str(repo)], cwd=repo, env=env, stdout=out, stderr=subprocess.STDOUT, check=True)
time.sleep(5)
repaired = 0
for i in range(3):
    tree = root / f'tree-{i}'
    start = time.time()
    git(repo, 'worktree', 'add', '-q', '--detach', str(tree), 'HEAD')
    done = time.time()
    index = git(tree, 'rev-parse', '--path-format=absolute', '--git-path', 'index').strip()
    first = rehashed(index)
    while rehashed(index) and time.time() - done < LIMIT:
        time.sleep(.5)
    left, after = rehashed(index), time.time() - done
    repaired += not left
    print(f'  {name}: git took {done - start:.1f} s, then {first} of {FILES + 2} entries were hashed on every look; '
          + (f'after {after:.1f} s none' if not left else f'after {after:.0f} s still {left}') + f'; a look takes {look(tree):.2f} s', flush=True)
subprocess.run([binary, 'daemon', 'stop'], cwd=root, env=env, stdout=out, stderr=subprocess.STDOUT)
try:
    daemon.wait(120)
except subprocess.TimeoutExpired:
    daemon.kill()
for log in filter(pathlib.Path.exists, (root / 'daemon.log', root / 'daemon.txt')):
    for line in log.read_text(errors='replace').split('\n'):
        if 'racily clean index' in line:
            print('  ', line[:400])
good = {'all': repaired == 3, 'not all': repaired < 3, 'any': True}[want]
print(f'RESULT {"ok" if good else "BAD"} {name}: {repaired} of 3 new worktrees repaired', flush=True)
sys.exit(not good)
PY
for v in v0.64.14 "$base" "$fix"; do
	git worktree add -q --detach "$tmp/src" "$v" && (cd "$tmp/src" && go build -o "$tmp/gortex-$v" ./cmd/gortex) > "$tmp/build" 2>&1 || { result BAD "build of $v" "$tmp/build"; finish; }
	git worktree remove --force "$tmp/src"
done
python3 "$tmp/repair.py" "$tmp/gortex-v0.64.14" v0.64.14 any || bad=1
python3 "$tmp/repair.py" "$tmp/gortex-$base" 'without the change' 'not all' || bad=1
python3 "$tmp/repair.py" "$tmp/gortex-$fix" 'with the change' all || bad=1
finish
