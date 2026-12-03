#!/usr/bin/env bash

cleanup_status_files() {
  local target_dir=$1
  [[ -d $target_dir && ! -L $target_dir ]] || return 1
  rm -f -- "$target_dir/status.json" "$target_dir/restored-status.json" "$target_dir/legacy-status.json" || return 1
  [[ ! -e $target_dir/status.json && ! -L $target_dir/status.json &&
     ! -e $target_dir/restored-status.json && ! -L $target_dir/restored-status.json &&
     ! -e $target_dir/legacy-status.json && ! -L $target_dir/legacy-status.json ]]
}

lifecycle_project_resources_absent() {
  local project=$1 inventory kind names match_status
  [[ $project =~ ^suanjie-private-[0-9a-f]{16}$ ]] || return 1
  for kind in containers volumes networks; do
    case "$kind" in
      containers) inventory=$(docker_local ps -a --filter "label=com.docker.compose.project=$project" --format '{{.Names}}') || { printf 'LIFECYCLE_INVENTORY_%s=ERROR\n' "${kind^^}" >&2; return 1; } ;;
      volumes) inventory=$(docker_local volume ls --filter "label=com.docker.compose.project=$project" --format '{{.Name}}') || { printf 'LIFECYCLE_INVENTORY_%s=ERROR\n' "${kind^^}" >&2; return 1; } ;;
      networks) inventory=$(docker_local network ls --filter "label=com.docker.compose.project=$project" --format '{{.Name}}') || { printf 'LIFECYCLE_INVENTORY_%s=ERROR\n' "${kind^^}" >&2; return 1; } ;;
    esac
    names=$(printf '%s\n' "$inventory")
    match_status=1
    if [[ -n $names ]]; then
      match_status=0
      printf '%s\n' "$names" | grep -Eq "^${project}([_-]|$)" || match_status=$?
      (( match_status != 0 )) || { printf 'LIFECYCLE_RESIDUAL_%s=FOUND\n' "${kind^^}" >&2; return 1; }
    fi
    if (( match_status > 1 )); then
      printf 'LIFECYCLE_RESIDUAL_%s=UNKNOWN\n' "${kind^^}" >&2
      return 1
    fi
  done
  return 0
}

lifecycle_test_resource_inventory() {
  local inventory kind status match_status overall=0
  for kind in containers volumes networks; do
    status=0
    case "$kind" in
      containers) inventory=$(docker_local ps -a --format '{{.Names}}') || status=1 ;;
      volumes) inventory=$(docker_local volume ls --format '{{.Name}}') || status=1 ;;
      networks) inventory=$(docker_local network ls --format '{{.Name}}') || status=1 ;;
    esac
    if (( status != 0 )); then
      printf 'TEST_%s=UNKNOWN\n' "${kind^^}"
      overall=1
      continue
    fi
    match_status=1
    if [[ -n $inventory ]]; then
      match_status=0
      printf '%s\n' "$inventory" | grep -Eq '^suanjie-(smoke|private)-[0-9a-f]{16}([_-]|$)' || match_status=$?
      if (( match_status > 1 )); then
        printf 'TEST_%s=UNKNOWN\n' "${kind^^}"
        overall=1
        continue
      fi
    fi
    if (( match_status == 0 )); then
      printf 'TEST_%s=FAIL\nRESIDUAL_%s=FOUND\n' "${kind^^}" "${kind^^}"
      overall=1
    else
      printf 'TEST_%s=PASS\n' "${kind^^}"
    fi
  done
  return "$overall"
}

verify_lifecycle_report_checksum() {
  local report=$1 checksum=$2
  [[ -s $report && -s $checksum && ! -L $report && ! -L $checksum ]] || return 1
  (cd -- "$(dirname -- "$report")" && sha256sum --check --status "$(basename -- "$checksum")") || return 1
  [[ $(grep -Ec '^ACCEPTANCE=(PASS|FAIL)$' "$report") == 1 ]] &&
    [[ $(tail -n 1 "$report") =~ ^ACCEPTANCE=(PASS|FAIL)$ ]]
}

compose_state() {
  local state_dir=$1 compose_file=$2 project
  shift 2
  project=$(sed -n 's/^PRIVATE_PROJECT=//p' "$state_dir/.env")
  [[ $project =~ ^suanjie-private-[0-9a-f]{16}$ ]] || {
    printf '%s\n' 'Unexpected lifecycle project id.' >&2
    return 1
  }
  PRIVATE_KEYRING_DIR="$state_dir/keyring" \
    docker_local compose --env-file "$state_dir/.env" -p "$project" -f "$compose_file" "$@"
}
