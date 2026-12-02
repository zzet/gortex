#!/usr/bin/env bash
# Run from a directory with no build-time web files. Optional arguments after
# the binary are an emulator and its flags (for example qemu-aarch64).
set -euo pipefail
bin=$(realpath "${1:?usage: smoke-fork-linux.sh binary [runner...]}")
shift
scratch=$(mktemp -d /tmp/gortex-fork-smoke.XXXXXXXX)
pid=
cleanup() {
  local status=$?
  if [[ -n $pid ]]; then
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  fi
  if (( status != 0 )) && [[ -f $scratch/daemon.log ]]; then
    cat "$scratch/daemon.log" >&2
  fi
  rm -rf -- "$scratch"
}
trap cleanup EXIT

export HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/config" XDG_DATA_HOME="$scratch/data"
export XDG_CACHE_HOME="$scratch/cache" GORTEX_DAEMON_SOCKET="$scratch/daemon.sock"
unset GORTEX_DAEMON_HTTP_TOKEN
mkdir "$HOME"
cd "$scratch"
"$@" "$bin" version
mkdir fixture
printf 'package sample\n\nfunc Double(n int) int { return n * 2 }\n' > fixture/sample.go
git -C fixture init -q
git -C fixture add sample.go
git -C fixture -c user.name=CI -c user.email=ci@example.invalid commit -qm fixture

port=$(python3 - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(('127.0.0.1', 0))
    print(sock.getsockname()[1])
PY
)
base="http://127.0.0.1:$port"
"$@" "$bin" daemon start --http-addr "127.0.0.1:$port" > daemon.log 2>&1 &
pid=$!
for ((i = 0; i < 120; i++)); do
  if curl -fsS --noproxy '*' --max-time 2 "$base/" -o ui.html 2>/dev/null; then
    break
  fi
  kill -0 "$pid"
  sleep 1
done
grep -q '<title>Gortex' ui.html
curl -fsS --noproxy '*' --max-time 10 "$base/code" -o code.html
grep -q '<title>Gortex' code.html
asset=$(grep -o -m1 -E '/_next/static/[^" ]+\.js' ui.html | sed -n '1p')
curl -fsS --noproxy '*' --max-time 10 "$base$asset" -o asset.js
test -s asset.js

"$@" "$bin" track --wait --wait-timeout 90s "$scratch/fixture"
curl -fsS --noproxy '*' --max-time 10 -H "Origin: $base" "$base/v1/health" -o health.json
for view in constellation 3d; do
  curl -fsS --noproxy '*' --max-time 15 "$base/v1/graph/$view" -o "$view.json"
done
python3 - <<'PY'
import json
from pathlib import Path
for name in ('health', 'constellation', '3d'):
    assert isinstance(json.loads(Path(f'{name}.json').read_text()), dict), name
assert 'Double' in Path('constellation.json').read_text()
PY
printf 'ok: embedded pages, JavaScript and both graph previews from a clean directory\n'
