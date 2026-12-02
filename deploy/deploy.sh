#!/usr/bin/env bash
# Optional helper: run the same installer in an existing clone on another server.
set +x
set -Eeuo pipefail
host='' login='' repo='' key='' known_hosts='' dry_run=0
fail() { printf 'deploy: %s\n' "$*" >&2; exit 2; }
usage() { printf '%s\n' 'Usage: bash deploy/deploy.sh --host HOST -u SSH_USER --repo /absolute/server/clone [-i KEY] [--known-hosts FILE] [--dry-run]' \
  'The remote repository must already exist. This runs its interactive setup.sh; no upload, clone, git pull or fixed server.'; }
while (($#)); do
 case "$1" in
  --host|-u|--repo|-i|--known-hosts)
   [[ $# -ge 2 && -n "$2" ]] || fail "$1 requires a value"
   case "$1" in --host) host=$2;; -u) login=$2;; --repo) repo=$2;; -i) key=$2;; --known-hosts) known_hosts=$2;; esac
   shift 2;;
  --dry-run) dry_run=1; shift;;
  -h|--help) usage; exit 0;;
  *) fail "unknown argument: $1";;
 esac
done
if [[ -z "$host" && "$dry_run" != 1 ]]; then IFS= read -r -p 'SSH host: ' host || fail 'host is required'; fi
if [[ -z "$login" && "$dry_run" != 1 ]]; then IFS= read -r -p 'SSH username: ' login || fail 'username is required'; fi
if [[ -z "$repo" && "$dry_run" != 1 ]]; then IFS= read -r -p 'Absolute path of existing server clone: ' repo || fail 'clone path is required'; fi
[[ "$host" =~ ^[A-Za-z0-9][A-Za-z0-9.:-]*$ ]] || fail 'valid --host is required (host/IP only)'
[[ "$login" =~ ^[A-Za-z_][A-Za-z0-9_.-]{0,31}$ ]] || fail 'valid -u SSH username is required'
[[ "$repo" == /* && "$repo" != *$'\n'* && "$repo" != *$'\r'* ]] || fail '--repo must be an absolute single-line path'
options=(-o StrictHostKeyChecking=yes -o ConnectTimeout=10)
for path in "$key" "$known_hosts"; do
 if [[ -n "$path" ]]; then [[ -f "$path" && -r "$path" && ! -L "$path" ]] || fail 'key/known-hosts must be readable regular files'; fi
done
[[ -z "$key" ]] || options+=(-i "$key" -o IdentitiesOnly=yes)
[[ -z "$known_hosts" ]] || options+=(-o "UserKnownHostsFile=$known_hosts" -o GlobalKnownHostsFile=/dev/null)
quote() { printf "'%s'" "${1//\'/\'\\\'\'}"; }
if [[ "$dry_run" == 1 ]]; then
 printf 'dry-run: interactive server setup at %s@%s:%s; no connection or build\n' "$login" "$host" "$repo"
 exit 0
fi
command -v ssh >/dev/null || fail 'ssh is required'
ssh "${options[@]}" -tt "$login@$host" "bash $(quote "$repo/deploy/setup.sh")"
