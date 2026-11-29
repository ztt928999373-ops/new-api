#!/usr/bin/env bash

record_sysctl_changes() {
  local before=$1 after=$2 changes key old_value new_value scope
  changes=$(sysctl_changes "$before" "$after") || return 1
  while IFS=$'\t' read -r key old_value new_value; do
    [[ -n $key ]] || continue
    scope=HOST_POLICY_OR_UNKNOWN
    if [[ $key == net.ipv4.ip_forward || $key == net.ipv6.conf.*.forwarding || $key == net.bridge.bridge-nf-call-* ]]; then
      scope=DOCKER_GLOBAL_OR_TEST_NETWORK_EFFECT
    fi
    record "SYSCTL_CHANGE=$key SCOPE=$scope BEFORE=${old_value:-MISSING} AFTER=${new_value:-MISSING}"
  done <<< "$changes"
}

snapshot_sysctls() {
  local destination=$1 key value error_file
  error_file="$destination.error"
  : > "$destination" || return 1
  for key in net.ipv4.ip_forward net.ipv6.conf.all.forwarding net.ipv6.conf.default.forwarding net.ipv6.conf.all.disable_ipv6 net.bridge.bridge-nf-call-iptables net.bridge.bridge-nf-call-ip6tables; do
    if value=$(sysctl -n "$key" 2>"$error_file"); then
      :
    elif [[ $key == net.bridge.* ]] && grep -Eqi 'cannot stat|no such file' "$error_file"; then
      value=UNAVAILABLE
    else
      rm -f -- "$error_file"
      return 1
    fi
    printf '%s=%s\n' "$key" "$value" >> "$destination" || { rm -f -- "$error_file"; return 1; }
  done
  rm -f -- "$error_file" || return 1
}

snapshot_services() {
  local destination=$1 unit details load_state active_state
  : > "$destination" || return 1
  for unit in docker containerd ufw ssh aliyun cloudmonitor; do
    details=$(systemctl show --property=LoadState --property=ActiveState "$unit") || return 1
    load_state=$(sed -n 's/^LoadState=//p' <<< "$details") || return 1
    active_state=$(sed -n 's/^ActiveState=//p' <<< "$details") || return 1
    if [[ $load_state == not-found ]]; then
      active_state=NOT_INSTALLED
    elif [[ -z $load_state || -z $active_state ]]; then
      return 1
    fi
    printf '%s=%s\n' "$unit" "$active_state" >> "$destination" || return 1
  done
}

snapshot_listeners() {
  ss -H -lntu | sort > "$1" || return 1
}

snapshot_network_state() {
  local phase=$1
  local destination="$raw/network-$phase"

  mkdir -m 700 -p -- "$destination" || return 1
  rm -f -- "$destination/.complete" || return 1
  sudo iptables-save -c > "$destination/iptables-v4" || return 1
  sudo ip6tables-save -c > "$destination/iptables-v6" || return 1
  sudo nft list ruleset > "$destination/nft" || return 1
  snapshot_sysctls "$destination/sysctls" || return 1
  snapshot_services "$destination/services" || return 1
  snapshot_listeners "$destination/listeners" || return 1
  docker_local ps -a --filter "name=deploy-01c-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT" --format '{{.Names}}' | sort > "$destination/test-containers" || return 1
  docker_local network ls --filter "name=deploy-01c-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT" --format '{{.Name}}' | sort > "$destination/test-networks" || return 1

  if [[ -s $destination/test-containers || -s $destination/test-networks ]]; then
    record "NETWORK_TEST_RESOURCE_RESIDUE_AT_$phase=DETECTED" || return 1
  else
    record "NETWORK_TEST_RESOURCE_RESIDUE_AT_$phase=NONE" || return 1
  fi
  printf '%s\n' "$phase" > "$destination/.complete" || return 1
  record "NETWORK_STATE_SNAPSHOT=$phase"
}

compare_network_state() {
  local from=$1 to=$2 phase family snapshot before after scope key old_value new_value changes
  local required=(iptables-v4 iptables-v6 nft sysctls services listeners test-containers test-networks .complete)

  for phase in "$from" "$to"; do
    before="$raw/network-$phase"
    for snapshot in "${required[@]}"; do
      [[ -f $before/$snapshot && -r $before/$snapshot ]] || return 1
    done
    [[ $(<"$before/.complete") == "$phase" ]] || return 1
  done

  for family in iptables-v4 iptables-v6 nft; do
    before="$raw/network-$from/$family"
    after="$raw/network-$to/$family"
    normalize_firewall "$family" "$before" "$raw/$family.$from.normalized" || return 1
    normalize_firewall "$family" "$after" "$raw/$family.$to.normalized" || return 1
    if compare_files "$raw/$family.$from.normalized" "$raw/$family.$to.normalized" "$raw/$family.$from-to-$to.diff"; then
      record "NETWORK_PHASE_${from}_TO_${to}_${family^^}=$diff_result" || return 1
      if [[ $diff_result == CHANGED ]]; then
        record_sanitized_rule_diff "${from}_TO_${to}_${family}" "$raw/$family.$from-to-$to.diff" || return 1
      fi
    else
      record "NETWORK_PHASE_${from}_TO_${to}_${family^^}=ERROR" || return 1
      return 1
    fi
  done

  if compare_files "$raw/network-$from/sysctls" "$raw/network-$to/sysctls" "$raw/sysctls.$from-to-$to.diff"; then
    if [[ $diff_result == UNCHANGED ]]; then
      record "NETWORK_PHASE_${from}_TO_${to}_SYSCTLS=UNCHANGED" || return 1
    else
      record "NETWORK_PHASE_${from}_TO_${to}_SYSCTLS=CHANGED" || return 1
      changes=$(sysctl_changes "$raw/network-$from/sysctls" "$raw/network-$to/sysctls") || return 1
      while IFS=$'\t' read -r key old_value new_value; do
        [[ -n $key ]] || continue
        scope=HOST_POLICY_OR_UNKNOWN
        if [[ $key == net.ipv4.ip_forward || $key == net.ipv6.conf.*.forwarding || $key == net.bridge.bridge-nf-call-* ]]; then
          scope=DOCKER_OR_TEST_NETWORK_EFFECT_UNATTRIBUTED
        fi
        record "NETWORK_PHASE_SYSCTL_CHANGE=$from->$to KEY=$key SCOPE=$scope BEFORE=${old_value:-MISSING} AFTER=${new_value:-MISSING}" || return 1
      done <<< "$changes"
    fi
  else
    record "NETWORK_PHASE_${from}_TO_${to}_SYSCTLS=ERROR" || return 1
    return 1
  fi

  for snapshot in services listeners test-containers test-networks; do
    before="$raw/network-$from/$snapshot"
    after="$raw/network-$to/$snapshot"
    if compare_files "$before" "$after" "$raw/$snapshot.$from-to-$to.diff"; then
      record "NETWORK_PHASE_${from}_TO_${to}_${snapshot^^}=$diff_result" || return 1
      if [[ $diff_result == CHANGED && ( $snapshot == test-containers || $snapshot == test-networks ) ]]; then
        sed -E 's/deploy-01c-[^[:space:]]+/<TEST_RESOURCE>/g' "$raw/$snapshot.$from-to-$to.diff" | sed '/^--- /d; /^\+\+\+ /d' | while IFS= read -r line; do record "NETWORK_TEST_RESOURCE_DIFF=$line"; done || return 1
      fi
    else
      record "NETWORK_PHASE_${from}_TO_${to}_${snapshot^^}=ERROR" || return 1
      return 1
    fi
  done
}
