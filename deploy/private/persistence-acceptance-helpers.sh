#!/usr/bin/env bash

cleanup_status_files() {
  local target_dir=$1
  [[ -d $target_dir && ! -L $target_dir ]] || return 1
  rm -f -- "$target_dir/status.json" "$target_dir/restored-status.json" || return 1
  [[ ! -e $target_dir/status.json && ! -L $target_dir/status.json &&
     ! -e $target_dir/restored-status.json && ! -L $target_dir/restored-status.json ]]
}

compose_state() {
  local state_dir=$1 compose_file=$2 project
  shift 2
  project=$(sed -n 's/^PRIVATE_PROJECT=//p' "$state_dir/.env")
  [[ $project =~ ^suanjie-private-[0-9a-f]{16}$ ]] || {
    printf '%s\n' 'Unexpected lifecycle project id.' >&2
    return 1
  }
  docker_local compose --env-file "$state_dir/.env" -p "$project" -f "$compose_file" "$@"
}
