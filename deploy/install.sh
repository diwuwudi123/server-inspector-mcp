#!/usr/bin/env bash
# Compatibility entry point; installation now runs inside an existing server-side clone.
set +x
set -Eeuo pipefail
exec bash "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)/setup.sh" "$@"
