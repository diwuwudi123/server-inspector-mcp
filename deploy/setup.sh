#!/usr/bin/env bash
# Run on the target server, from any cwd; the clone containing this script is the installation.
set +x
set -Eeuo pipefail
umask 077
repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
if [[ "${1:-}" == -h || "${1:-}" == --help ]]; then
  printf '%s\n' 'Usage: bash deploy/setup.sh [--binary /absolute/prebuilt/server-inspector]' \
    '       bash deploy/setup.sh add-dir  # alias + absolute directory + purpose; no project needed' \
    'Run on a Linux server. Binary, config and service logs stay in this clone.' \
    'Install requires Python 3.9+, running Supervisor, and Go (unless --binary is supplied).' \
    'add-dir (or add-log) uses existing config/binary; no Go build, and restarts the installed service.'
  exit 0
fi
[[ $(uname -s) == Linux ]] || { printf '%s\n' 'setup: run this script on the target Linux server.' >&2; exit 2; }
command -v python3 >/dev/null || { printf '%s\n' 'setup: install Python 3 first: apt-get install python3 (Debian/Ubuntu), or dnf install python3 (Fedora/RHEL).' >&2; exit 2; }
python3 -c 'import sys; sys.exit(0 if sys.version_info >= (3, 9) else 1)' || { printf '%s\n' 'setup: Python 3.9 or newer is required; install a compatible python3, then rerun setup.' >&2; exit 2; }
if [[ $(id -u) != 0 ]]; then
  command -v sudo >/dev/null || { printf '%s\n' 'setup: run as root, or install/configure sudo for this account.' >&2; exit 2; }
  exec sudo bash "$repo_root/deploy/setup.sh" "$@"
fi
# Apply after sudo as well: inherited ASCII locales/PYTHONIOENCODING must not corrupt descriptions.
exec env PYTHONUTF8=1 PYTHONIOENCODING=utf-8 python3 "$repo_root/deploy/setup.py" "$@"
