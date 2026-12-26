#!/usr/bin/env bash
# The steps of init-smoke.yml, taken from the file itself. First as they are in
# this commit, then with only HOME changed, as before.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
echo "XDG_CONFIG_HOME of this machine: ${XDG_CONFIG_HOME:-not set}"
go build -o /tmp/gortex ./cmd/gortex || exit 2
cat > /tmp/steps.py <<'PY'
import subprocess, sys, os, tempfile, yaml
steps = [s for s in yaml.safe_load(open(".github/workflows/init-smoke.yml"))["jobs"]["dry-run"]["steps"] if "run" in s][-4:]
bad = 0
for title, both in (("as in this commit", True), ("only HOME", False)):
    env = dict(os.environ, RUNNER_TEMP=tempfile.mkdtemp())
    for s in steps:
        text = s["run"]
        if not both:
            text = text.replace(' XDG_CONFIG_HOME="$RUNNER_TEMP/home/.config"', "")
        r = subprocess.run(["bash", "-e", "-c", text], env=env, capture_output=True, text=True)
        print(f"RESULT {title}: exit {r.returncode}: {s['name']}")
        if r.returncode:
            print(r.stdout[-1500:], r.stderr[-1500:])
            bad += both
            break
sys.exit(1 if bad else 0)
PY
python3 /tmp/steps.py
