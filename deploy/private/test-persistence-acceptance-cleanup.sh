#!/usr/bin/env bash
set -Eeuo pipefail
here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
source "$here/persistence-acceptance-helpers.sh"
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

printf 'original status\n' > "$tmp/status.json"
printf 'restored status\n' > "$tmp/restored-status.json"
printf 'unrelated fixture\n' > "$tmp/keep.txt"
cleanup_status_files "$tmp"
[[ ! -e $tmp/status.json && ! -e $tmp/restored-status.json ]]
[[ $(<"$tmp/keep.txt") == 'unrelated fixture' ]]
echo 'PERSISTENCE_STATUS_CLEANUP=PASS (only named temporary files removed)'
