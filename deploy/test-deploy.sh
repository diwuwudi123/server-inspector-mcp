#!/usr/bin/env bash
# Isolated local checks only; no server/package/Supervisor changes.
set -Eeuo pipefail
repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s "$repo_root/deploy" -p test_setup.py -v
work=$(mktemp -d /tmp/server-inspector-deploy-test.XXXXXX)
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/tools"
cat > "$work/tools/ssh" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$TEST_CAPTURE"
[[ "${TEST_SSH_FAIL:-0}" == 0 ]]
SH
chmod +x "$work/tools/ssh"
export PATH="$work/tools:$PATH" TEST_CAPTURE="$work/capture"
args=(--host example.test -u deployer --repo "/srv/clone with spaces and 'quotes'")
bash "$repo_root/deploy/deploy.sh" "${args[@]}" --dry-run > "$work/dry-run"
[[ ! -e "$TEST_CAPTURE" ]]
if bash "$repo_root/deploy/deploy.sh" --host='bad;command' -u deployer --repo /srv/clone --dry-run > /dev/null 2>&1; then exit 1; fi
if bash "$repo_root/deploy/deploy.sh" --host example.test -u 'bad@user' --repo /srv/clone --dry-run > /dev/null 2>&1; then exit 1; fi
bash "$repo_root/deploy/deploy.sh" "${args[@]}"
python3 - "$TEST_CAPTURE" <<'PY'
from pathlib import Path
import shlex
import sys
args=Path(sys.argv[1]).read_text().splitlines()
assert 'StrictHostKeyChecking=yes' in args
assert args[-2]=='deployer@example.test'
assert shlex.split(args[-1]) == ['bash', "/srv/clone with spaces and 'quotes'/deploy/setup.sh"]
PY
TEST_SSH_FAIL=1 bash "$repo_root/deploy/deploy.sh" "${args[@]}" > "$work/failure" 2>&1 && exit 1
printf '%s\n' 'PASS: interactive clone installation, pre-validation, config preservation, secret-safe failures, shell quoting, dry-run and SSH failure propagation.'
