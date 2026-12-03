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
docker_local() {
  printf 'PRIVATE_KEYRING_DIR=%s\n' "${PRIVATE_KEYRING_DIR:-}" > "$root/compose-env.txt"
  printf '<%s>\n' "$@" > "$root/compose-args.txt"
}
compose_state "$root/state" "$compose_file" exec -T db sh -eu -c 'printf test' arg
[[ $(<"$root/compose-env.txt") == "PRIVATE_KEYRING_DIR=$root/state/keyring" ]]
expected_args=$(printf '%s\n' \
  '<compose>' \
  '<--env-file>' "<$root/state/.env>" \
  '<-p>' '<suanjie-private-0123456789abcdef>' \
  '<-f>' "<$compose_file>" \
  '<exec>' '<-T>' '<db>' '<sh>' '<-eu>' '<-c>' '<printf test>' '<arg>')
[[ $(<"$root/compose-args.txt") == "$expected_args" ]]

printf 'original status\n' > "$tmp/status.json"
printf 'restored status\n' > "$tmp/restored-status.json"
printf 'legacy status\n' > "$tmp/legacy-status.json"
printf 'unrelated fixture\n' > "$tmp/keep.txt"
cleanup_status_files "$tmp"
[[ ! -e $tmp/status.json && ! -e $tmp/restored-status.json && ! -e $tmp/legacy-status.json ]]
[[ $(<"$tmp/keep.txt") == 'unrelated fixture' ]]
if cleanup_status_files "$tmp/missing"; then
  echo 'cleanup accepted a missing directory' >&2
  exit 1
fi

docker_local() {
  local args="$*" kind
  case "$args" in
    *'ps -a'*'--format {{.Names}}'*) kind=containers ;;
    *'volume ls'*'--format {{.Name}}'*) kind=volumes ;;
    *'network ls'*'--format {{.Name}}'*) kind=networks ;;
    *) echo 'unexpected Docker inventory arguments' >&2; return 2 ;;
  esac
  [[ ${MOCK_FAIL_KIND:-} != "$kind" ]] || return 23
  [[ ${MOCK_RESIDUE_KIND:-} != "$kind" ]] || { printf 'suanjie-private-0123456789abcdef_edge\n'; return 0; }
}

resource_report=$(lifecycle_test_resource_inventory)
[[ $resource_report == *'TEST_CONTAINERS=PASS'* && $resource_report == *'TEST_VOLUMES=PASS'* && $resource_report == *'TEST_NETWORKS=PASS'* ]]
project=suanjie-private-0123456789abcdef
lifecycle_project_resources_absent "$project"
export MOCK_RESIDUE_KIND=containers
if lifecycle_project_resources_absent "$project" 2>"$tmp/project-residue.err"; then
  echo 'project cleanup accepted a residual container' >&2
  exit 1
fi
unset MOCK_RESIDUE_KIND
export MOCK_FAIL_KIND=networks
if lifecycle_project_resources_absent "$project" 2>"$tmp/project-inventory-error.err"; then
  echo 'project cleanup accepted a failed network listing' >&2
  exit 1
fi
unset MOCK_FAIL_KIND
export MOCK_RESIDUE_KIND=networks
if lifecycle_test_resource_inventory >"$tmp/residue.out"; then
  echo 'resource inventory accepted a leftover named network' >&2
  exit 1
fi
unset MOCK_RESIDUE_KIND
grep -Fxq 'TEST_NETWORKS=FAIL' "$tmp/residue.out"
export MOCK_FAIL_KIND=volumes
if lifecycle_test_resource_inventory >"$tmp/inventory-error.out"; then
  echo 'resource inventory accepted a failed volume listing' >&2
  exit 1
fi
unset MOCK_FAIL_KIND
grep -Fxq 'TEST_VOLUMES=UNKNOWN' "$tmp/inventory-error.out"
echo 'PERSISTENCE_RESOURCE_INVENTORY=PASS clean=residue-rejected command-failure=unknown'

report="$tmp/report.txt"
checksum="$tmp/report.sha256"
printf 'ACCEPTANCE=PASS\n' > "$report"
sha256sum "$report" > "$checksum"
verify_lifecycle_report_checksum "$report" "$checksum"
printf 'ACCEPTANCE=FAIL\n' >> "$report"
if verify_lifecycle_report_checksum "$report" "$checksum"; then
  echo 'report checksum accepted modified content' >&2
  exit 1
fi
printf 'ACCEPTANCE=PASS\n' > "$report"
rm "$checksum"
if verify_lifecycle_report_checksum "$report" "$checksum"; then
  echo 'report verification accepted missing checksum' >&2
  exit 1
fi
echo 'LIFECYCLE_REPORT_INTEGRITY=PASS valid=accepted modified=refused missing-checksum=refused'
echo 'PERSISTENCE_STATUS_CLEANUP=PASS (only named temporary files removed)'
