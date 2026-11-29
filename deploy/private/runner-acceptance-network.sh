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
  docker_local ps -a --format '{{.Names}}' | sort > "$destination/test-containers" || return 1
  docker_local network ls --format '{{.Name}}' | sort > "$destination/test-networks" || return 1
  docker_local volume ls --format '{{.Name}}' | sort > "$destination/test-volumes" || return 1

  if grep -Eq '^(deploy-01c-|suanjie-private-)' "$destination/test-containers" "$destination/test-networks" "$destination/test-volumes"; then
    record "NETWORK_TEST_RESOURCES_AT_$phase=PRESENT" || return 1
  else
    record "NETWORK_TEST_RESOURCES_AT_$phase=NONE" || return 1
  fi
  printf '%s\n' "$phase" > "$destination/.complete" || return 1
  record "NETWORK_STATE_SNAPSHOT=$phase"
}

compare_network_state() {
  local from=$1 to=$2 allow_resource_transition=${3:-0} phase family snapshot before after scope key old_value new_value changes
  local required=(iptables-v4 iptables-v6 nft sysctls services listeners test-containers test-networks test-volumes .complete)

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
        return 1
        docker_test_network_diff_allowed "$raw/$family.$from-to-$to.diff" || return 1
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
      return 1
    fi
  else
    record "NETWORK_PHASE_${from}_TO_${to}_SYSCTLS=ERROR" || return 1
    return 1
  fi

  for snapshot in services listeners test-containers test-networks test-volumes; do
    before="$raw/network-$from/$snapshot"
    after="$raw/network-$to/$snapshot"
    if compare_files "$before" "$after" "$raw/$snapshot.$from-to-$to.diff"; then
      record "NETWORK_PHASE_${from}_TO_${to}_${snapshot^^}=$diff_result" || return 1
      if [[ $diff_result == CHANGED && ( $snapshot == services || $snapshot == listeners ) ]]; then
        return 1
      fi
      if [[ $diff_result == CHANGED && ( $snapshot == test-containers || $snapshot == test-networks || $snapshot == test-volumes ) ]]; then
        sed -E 's/deploy-01c-[^[:space:]]+/<TEST_RESOURCE>/g' "$raw/$snapshot.$from-to-$to.diff" | sed '/^--- /d; /^\+\+\+ /d' | while IFS= read -r line; do record "NETWORK_TEST_RESOURCE_DIFF=$line"; done || return 1
        [[ $allow_resource_transition == 1 ]] || return 1
      fi
    else
      record "NETWORK_PHASE_${from}_TO_${to}_${snapshot^^}=ERROR" || return 1
      return 1
    fi
  done
}

docker_test_network_diff_allowed() {
  local file=$1 line expected_prefix="deploy-01c-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}"
  while IFS= read -r line; do
    [[ $line == '--- '* || $line == '+++ '* || $line == '@@ '* ]] && continue
    [[ $line == -* || $line == +* ]] || continue
    [[ $line == *"$expected_prefix"* ]] || return 1
  done < "$file"
}

docker_initialization_diff_allowed() {
  local family=$1 file=$2 line
  while IFS= read -r line; do
    [[ $line == '--- '* || $line == '+++ '* || $line == '@@ '* ]] && continue
    [[ $line == -* || $line == +* ]] || continue
    case "$family:$line" in
      iptables-v4:+\*raw|iptables-v4:+:PREROUTING\ ACCEPT\ \[COUNTERS\]|iptables-v4:+:OUTPUT\ ACCEPT\ \[COUNTERS\]|iptables-v4:+COMMIT) ;;
      iptables-v6:-:FORWARD\ ACCEPT\ \[COUNTERS\]|iptables-v6:+:FORWARD\ DROP\ \[COUNTERS\]) ;;
      *) return 1 ;;
    esac
  done < "$file"
}

review_docker_global_initialization() {
  local from=$1 to=$2 family before after changes
  for family in iptables-v4 iptables-v6 nft; do
    before="$raw/network-$from/$family"
    after="$raw/network-$to/$family"
    normalize_firewall "$family" "$before" "$raw/$family.$from.init-review" || return 1
    normalize_firewall "$family" "$after" "$raw/$family.$to.init-review" || return 1
    if compare_files "$raw/$family.$from.init-review" "$raw/$family.$to.init-review" "$raw/$family.$from-init.diff"; then
      if [[ $diff_result == CHANGED ]]; then
        docker_initialization_diff_allowed "$family" "$raw/$family.$from-init.diff" || {
          record "DOCKER_GLOBAL_INITIALIZATION_REVIEW=FAIL FAMILY=$family UNEXPECTED_POLICY_DIFF" || return 1
          return 1
        }
      fi
      record "DOCKER_GLOBAL_INITIALIZATION_${family^^}=$diff_result" || return 1
    else
      record "DOCKER_GLOBAL_INITIALIZATION_${family^^}=ERROR" || return 1
      return 1
    fi
  done

  for snapshot in services listeners; do
    if compare_files "$raw/network-$from/$snapshot" "$raw/network-$to/$snapshot" "$raw/$snapshot.$from-init.diff"; then
      record "DOCKER_GLOBAL_INITIALIZATION_${snapshot^^}=$diff_result" || return 1
      [[ $diff_result == UNCHANGED ]] || return 1
    else
      record "DOCKER_GLOBAL_INITIALIZATION_${snapshot^^}=ERROR" || return 1
      return 1
    fi
  done

  if compare_files "$raw/network-$from/sysctls" "$raw/network-$to/sysctls" "$raw/sysctls.$from-init.diff"; then
    if [[ $diff_result == CHANGED ]]; then
      changes=$(sysctl_changes "$raw/network-$from/sysctls" "$raw/network-$to/sysctls") || return 1
      [[ $changes == $'net.ipv6.conf.all.forwarding\t0\t1\nnet.ipv6.conf.default.forwarding\t0\t1' ||
         $changes == $'net.ipv6.conf.default.forwarding\t0\t1\nnet.ipv6.conf.all.forwarding\t0\t1' ]] || {
        record 'DOCKER_GLOBAL_INITIALIZATION_REVIEW=FAIL UNEXPECTED_SYSCTL_DIFF' || return 1
        return 1
      }
      record 'DOCKER_GLOBAL_INITIALIZATION_IPV6_FORWARDING=EXPECTED_0_TO_1' || return 1
    else
      record 'DOCKER_GLOBAL_INITIALIZATION_IPV6_FORWARDING=UNCHANGED' || return 1
    fi
  else
    record 'DOCKER_GLOBAL_INITIALIZATION_SYSCTLS=ERROR' || return 1
    return 1
  fi
  record 'DOCKER_GLOBAL_INITIALIZATION_REVIEW=PASS (known Docker initialization effects only; no rollback claimed)'
}

verify_business_resources_clean() {
  local snapshot_dir="$raw/network-after-cleanup" snapshot
  for snapshot in .complete test-containers test-networks test-volumes; do
    [[ -f $snapshot_dir/$snapshot && -r $snapshot_dir/$snapshot ]] || return 1
  done
  [[ $(<"$snapshot_dir/.complete") == after-cleanup ]] || return 1
  if grep -Eq '^(deploy-01c-|suanjie-private-)' "$snapshot_dir/test-containers" "$snapshot_dir/test-networks" "$snapshot_dir/test-volumes"; then
    record 'BUSINESS_TEST_RESOURCE_RESIDUE=DETECTED' || return 1
    return 1
  fi
  record 'BUSINESS_TEST_RESOURCE_RESIDUE=NONE' || return 1
}
