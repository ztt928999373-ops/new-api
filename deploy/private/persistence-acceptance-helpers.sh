#!/usr/bin/env bash

cleanup_status_files() {
  local root=$1
  [[ -d $root && ! -L $root ]] || return 1
  rm -f -- "$root/status.json" "$root/restored-status.json" || return 1
  [[ ! -e $root/status.json && ! -L $root/status.json &&
     ! -e $root/restored-status.json && ! -L $root/restored-status.json ]]
}
