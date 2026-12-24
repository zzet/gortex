# Runs the step "Add swap for the linter" exactly as it stands in the workflow and checks the workflow's layout.
set -u
echo "tested $(git rev-parse HEAD^)"; df -h / /mnt | cat; free -m
before=$(free -m | awk 'NR==3{print $2}')
python3 - > /tmp/step.sh <<'PY'
import re
s=open('.github/workflows/ci.yml').read()
i=s.index('- name: Add swap for the linter'); b=s[i:].split('run: |\n',1)[1]
out=[]
for l in b.split('\n'):
    if l.strip() and not l.startswith(' '*10): break
    out.append(l[10:])
print('\n'.join(out))
PY
cat /tmp/step.sh
bash -e /tmp/step.sh; code=$?
after=$(free -m | awk 'NR==3{print $2}')
if [ $code = 0 ] && [ $((after-before)) -ge 10000 ]; then echo "RESULT PASS the step adds $((after-before)) MB of swap"; else echo "RESULT FAIL code $code, swap $before -> $after MB"; fi
swapon --show | cat; df -h / /mnt | cat
if go run ./scripts/ci-test --check-workflow .github/workflows/ci.yml; then echo "RESULT PASS workflow layout"; else echo "RESULT FAIL workflow layout"; fi
