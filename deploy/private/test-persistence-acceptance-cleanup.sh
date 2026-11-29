#!/usr/bin/env bash
set -Eeuo pipefail
here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
source "$here/persistence-acceptance-helpers.sh"
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

readonly root="$tmp/readonly-root"
mkdir -p "$root/state"
printf 'PRIVATE_PROJECT=suanjie-private-0123456789abcdef\n' > "$root/state/.env"
compose_file="$root/compose.yml"
touch "$compose_file"
docker_local() { printf '<%s>\n' "$@" > "$root/compose-args.txt"; }
compose_state "$root/state" "$compose_file" exec -T db sh -eu -c 'printf test' arg
expected_args=$(printf '%s\n' \
  '<compose>' \
  '<--env-file>' "<$root/state/.env>" \
  '<-p>' '<suanjie-private-0123456789abcdef>' \
  '<-f>' "<$compose_file>" \
  '<exec>' '<-T>' '<db>' '<sh>' '<-eu>' '<-c>' '<printf test>' '<arg>')
[[ $(<"$root/compose-args.txt") == "$expected_args" ]]

printf 'original status\n' > "$tmp/status.json"
printf 'restored status\n' > "$tmp/restored-status.json"
printf 'unrelated fixture\n' > "$tmp/keep.txt"
cleanup_status_files "$tmp"
[[ ! -e $tmp/status.json && ! -e $tmp/restored-status.json ]]
[[ $(<"$tmp/keep.txt") == 'unrelated fixture' ]]
if cleanup_status_files "$tmp/missing"; then
  echo 'cleanup accepted a missing directory' >&2
  exit 1
fi
echo 'PERSISTENCE_STATUS_CLEANUP=PASS (only named temporary files removed)'
